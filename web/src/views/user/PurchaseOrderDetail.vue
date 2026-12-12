<script setup lang="ts">
/**
 * 卖家中心「平台采购单」详情。
 * 待确认：逐行看采购价、预留容量与条款，阅读当前生效的《平台采购协议》后签署（可选同意在买家端展示「供货：XX · 类型」），或填原因拒绝。
 * 执行中及以后：已收预付 / 已履约 / 剩余 / 平台应付未付，逐日消耗，付款记录，预留容量，状态时间线；下载已签署的协议。
 * 供应商视角不含平台售价、毛利和审批人（后端已去掉）。
 * 接口：GET /api/console/sell/purchase-orders/{id}；POST …/confirm、…/reject。
 * 第二步：履约保证金状态、质量扣款规则、扣款与追偿汇总（未收回时说明开放市场收入暂挂）、本单扣款单与采购对账单列表；
 * 扣款单、对账单各自在 /sell/po-deductions/:id、/sell/po-statements/:id 处理（GET /api/console/sell/po-deductions?po_id=、po-statements?po_id=）。
 */
import { computed, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import VChart from 'vue-echarts'
import PageHeader from '@/components/PageHeader.vue'
import Money from '@/components/Money.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import CopyText from '@/components/CopyText.vue'
import EmptyState from '@/components/EmptyState.vue'
import type { DataRegion, DataRetention } from '@/api/types'
import { REGION_LABEL, RETENTION_LABEL } from '@/utils/datapolicy'
import { isApiError } from '@/api/errors'
import {
  agreementContentUrl,
  confirmSellerPO,
  getSellerPO,
  listSellerDeductions,
  listSellerStatements,
  rejectSellerPO,
  type SellerPODeduction,
  type SellerPODetail,
  type SellerPOStatement,
} from '@/api/console/sell-purchase-orders'
import { formatDate, formatMoney, formatNumber, formatPpm, formatTime, microToUnitPrice } from '@/utils/format'
import { errMsg } from './Statements/helpers'
import AgreementSummary from '@/components/AgreementSummary.vue'
import { AGREEMENT_SUMMARY_VERSION } from '@/utils/legal'
import { chartColors, microToChart } from './Overview/charts'
import {
  eventText,
  PAY_KIND_LABEL,
  PAY_STATUS,
  PO_STATUS,
  ppmPercent,
  SUPPLIER_TYPE_LABEL,
  TERMS_LABEL,
  UNUSED_LABEL,
  visibleEvent,
  DEDUCTION_RULE_LABEL,
  DEDUCTION_STATUS,
  STATEMENT_STATUS,
  leftText,
} from './PurchaseOrders/labels'

const route = useRoute()
const router = useRouter()
const id = computed(() => String(route.params.id ?? ''))

const loading = ref(true)
const notFound = ref(false)
const loadError = ref('')
const po = ref<SellerPODetail | null>(null)

async function load() {
  if (!id.value) return
  loading.value = true
  loadError.value = ''
  notFound.value = false
  try {
    po.value = await getSellerPO(id.value, { silent: true })
    void loadExtras()
  } catch (e) {
    if (isApiError(e) && (e.status === 404 || e.code === 'not_found')) notFound.value = true
    else loadError.value = errMsg(e, '采购单加载失败')
  } finally {
    loading.value = false
  }
}
watch(id, () => void load(), { immediate: true })

/* ---------------- 第二步：本单扣款单与采购对账单 ---------------- */
const deductions = ref<SellerPODeduction[]>([])
const statements = ref<SellerPOStatement[]>([])
const extrasError = ref('')
async function loadExtras() {
  const p = po.value
  if (!p?.supplier_confirmed_at) {
    deductions.value = []
    statements.value = []
    return
  }
  extrasError.value = ''
  try {
    const [d, st] = await Promise.all([
      listSellerDeductions({ po_id: p.id, page_size: 50 }, { silent: true }),
      listSellerStatements({ po_id: p.id, page_size: 24 }, { silent: true }),
    ])
    deductions.value = d.items ?? []
    statements.value = st.items ?? []
  } catch (e) {
    extrasError.value = errMsg(e, '扣款单或对账单加载失败')
  }
}
const deposit = computed(() => (po.value?.deposit && po.value.deposit.required_micros > 0 ? po.value.deposit : null))
const quality = computed(() => po.value?.quality ?? null)
/** 有对账单的情形：后付月结、允许超出预付，或已经出过单 */
const showStatements = computed(() => !!po.value && (po.value.payment_terms === 'postpay_monthly' || po.value.overage_allowed || statements.value.length > 0))
const rules = computed(() => po.value?.quality_rules ?? null)
const ruleLines = computed(() => {
  const r = rules.value
  if (!r) return []
  const out: { k: string; v: string }[] = []
  if (r.availability) {
    const a = r.availability
    out.push({
      k: '可用性不达标',
      v: `目标可用率 ${formatPpm(a.target_ppm)}；每低 ${formatPpm(a.step_ppm)} 扣该时段采购成本的 ${formatPpm(a.deduct_ppm_per_step)}，最多扣 ${formatPpm(a.cap_ppm)}`,
    })
  }
  if (r.response) {
    const x = r.response
    out.push({
      k: '故障响应超时',
      v: `故障通知后 ${x.respond_hours} 小时内响应、${x.plan_hours} 小时内给出方案、${x.fix_hours} 小时内修复；每超一项分别扣 ${formatPpm(x.respond_ppm)}、${formatPpm(x.plan_ppm)}、${formatPpm(x.fix_ppm)}（可叠加），基数为故障前 ${x.window_days} 天的采购成本`,
    })
  }
  if (r.substitution) {
    const x = r.substitution
    out.push({
      k: '模型替换 / 降级',
      v: `${x.clawback ? '认定时段的采购成本全额扣回' : '按约定扣款'}${x.penalty_ppm ? `，另加罚 ${formatPpm(x.penalty_ppm)}` : ''}；情节严重平台可发起终止`,
    })
  }
  return out
})

const status = computed(() => (po.value ? PO_STATUS[po.value.status] : null))
const pending = computed(() => po.value?.status === 'supplier_confirming')
const prepay = computed(() => po.value?.payment_terms !== 'postpay_monthly')
/** 签署前（待确认、确认前取消）不显示履约数字 */
const started = computed(() => !!po.value?.supplier_confirmed_at)
const expired = computed(() => !!po.value?.confirm_deadline && new Date(po.value.confirm_deadline).getTime() <= Date.now())
const fulfilled = computed(() => (po.value ? po.value.consumed_micros + po.value.payable_total_micros : 0))
const typeLabel = computed(() => (po.value ? SUPPLIER_TYPE_LABEL[po.value.supplier_type] ?? po.value.supplier_type : ''))
const events = computed(() => (po.value?.events ?? []).filter(visibleEvent).slice().reverse())
/** 数据条款：只展示已知字段，键与枚举值都换成正式名称，不直接输出原始键名或 JSON */
const DATA_TERM_LABEL: Record<string, string> = {
  retention: '留存方式',
  retention_days: '留存天数',
  training: '用于训练',
  region: '存储地域',
  policy_url: '政策链接',
  note: '补充说明',
}
const dataTerms = computed<[string, string][]>(() =>
  Object.entries(po.value?.data_terms ?? {})
    .filter(([k, v]) => v !== null && v !== '' && v !== undefined && k in DATA_TERM_LABEL)
    .map(([k, v]) => [DATA_TERM_LABEL[k], termValue(k, v)]),
)

function deadlineText(d: string | null): string {
  if (!d) return ''
  const ms = new Date(d).getTime() - Date.now()
  if (ms <= 0) return '已超过确认期限'
  const h = Math.floor(ms / 3_600_000)
  return h >= 24 ? `还剩 ${Math.floor(h / 24)} 天 ${h % 24} 小时` : `还剩 ${h} 小时`
}

function termValue(k: string, v: unknown): string {
  if (k === 'retention') return RETENTION_LABEL[v as DataRetention] ?? '—'
  if (k === 'region') return REGION_LABEL[v as DataRegion] ?? '—'
  if (k === 'retention_days') return typeof v === 'number' ? `${v} 天` : '—'
  if (typeof v === 'boolean') return v ? '是' : '否'
  return typeof v === 'string' ? v : '—'
}

/* ---------------- 逐日消耗 ---------------- */
const dailyOption = computed(() => {
  const c = chartColors()
  const rows = po.value?.daily ?? []
  return {
    textStyle: { fontFamily: c.font },
    color: [c.primary, c.warning],
    grid: { left: 56, right: 16, top: 32, bottom: 28 },
    legend: { top: 0, right: 0, textStyle: { color: c.text3 } },
    tooltip: {
      trigger: 'axis' as const,
      formatter: (ps: { dataIndex: number }[]) => {
        const r = rows[ps[0]?.dataIndex ?? 0]
        if (!r) return ''
        return [
          `<b>${r.day}</b>`,
          `预付抵扣：${formatMoney(r.consumed_micros)}`,
          r.payable_micros ? `记平台应付：${formatMoney(r.payable_micros)}` : '',
          `调用：${formatNumber(r.records)} 次`,
        ]
          .filter(Boolean)
          .join('<br/>')
      },
    },
    xAxis: { type: 'category' as const, data: rows.map((r) => r.day.slice(5)), axisLabel: { color: c.text3 } },
    yAxis: { type: 'value' as const, axisLabel: { color: c.text3, formatter: (v: number) => `¥${v}` }, splitLine: { lineStyle: { color: c.line } } },
    series: [
      { name: '预付抵扣', type: 'bar' as const, stack: 'cost', barMaxWidth: 24, data: rows.map((r) => microToChart(r.consumed_micros)) },
      { name: '记平台应付', type: 'bar' as const, stack: 'cost', barMaxWidth: 24, data: rows.map((r) => microToChart(r.payable_micros)) },
    ],
  }
})

/* ---------------- 签署 ---------------- */
const confirm = reactive({ visible: false, read: false, consent: false, name: '', tried: false, saving: false })
function openConfirm() {
  if (!po.value) return
  confirm.read = false
  confirm.consent = false
  confirm.name = po.value.supplier.display_name
  confirm.tried = false
  confirm.visible = true
}
const confirmError = computed(() => {
  if (!po.value?.current_agreement) return '《平台采购协议》尚未发布，请联系平台'
  if (!confirm.read) return '请先阅读并同意《平台采购协议》'
  if (confirm.consent && [...confirm.name.trim()].length > 40) return '展示名最多 40 个字'
  return ''
})
async function submitConfirm() {
  confirm.tried = true
  const p = po.value
  if (confirmError.value || !p?.current_agreement) return
  confirm.saving = true
  try {
    po.value = await confirmSellerPO(
      p.id,
      {
        agreement_id: p.current_agreement.id,
        display_consent: confirm.consent,
        display_name: confirm.consent ? confirm.name.trim() || null : null,
        summary_version: AGREEMENT_SUMMARY_VERSION, // 签署记录存展示的摘要版本
      },
      { silent: true },
    )
    Message.success(p.payment_terms === 'postpay_monthly' ? '已签署，平台采购挂牌将验真上线' : '已签署，等待平台付预付款')
    confirm.visible = false
  } catch (e) {
    Message.error(errMsg(e, '签署失败，请稍后再试'))
    // 协议版本已更新等冲突：刷新拿最新协议
    if (isApiError(e) && e.status === 409) void load()
  } finally {
    confirm.saving = false
  }
}

/* ---------------- 拒绝 ---------------- */
const reject = reactive({ visible: false, reason: '', tried: false, saving: false })
function openReject() {
  reject.reason = ''
  reject.tried = false
  reject.visible = true
}
const rejectError = computed(() => (reject.reason.trim() ? '' : '请填写拒绝原因'))
async function submitReject() {
  reject.tried = true
  if (rejectError.value || !po.value) return
  reject.saving = true
  try {
    po.value = await rejectSellerPO(po.value.id, reject.reason.trim(), { silent: true })
    Message.success('已拒绝，平台会收到你的原因')
    reject.visible = false
  } catch (e) {
    Message.error(errMsg(e, '操作失败，请稍后再试'))
  } finally {
    reject.saving = false
  }
}
</script>

<template>
  <div class="st-page">
    <template v-if="loading && !po">
      <PageHeader title="平台采购单" />
      <div class="st-card"><a-skeleton animation><a-skeleton-line :rows="6" /></a-skeleton></div>
    </template>
    <template v-else-if="notFound">
      <PageHeader title="平台采购单" />
      <div class="st-card">
        <EmptyState title="采购单不存在" description="可能已被平台撤回，或不是发给你的采购单">
          <a-button @click="router.push('/sell/purchase-orders')">返回列表</a-button>
        </EmptyState>
      </div>
    </template>
    <template v-else-if="loadError || !po">
      <PageHeader title="平台采购单" />
      <a-alert type="error">{{ loadError || '加载失败' }} <a-link @click="load">重试</a-link></a-alert>
    </template>
    <template v-else>
      <PageHeader :title="`平台采购单 ${po.po_no}`" :breadcrumb="['卖家中心', '平台采购单', po.po_no]">
        <template #extra>
          <a-tag size="large" :class="['st-tag', `st-tag--${status?.tone ?? 'gray'}`]">{{ status?.label ?? po.status }}</a-tag>
          <a-button v-if="po.agreement" :href="agreementContentUrl(po.agreement.id)" target="_blank">下载协议（{{ po.agreement.version }}）</a-button>
          <template v-if="pending && !expired">
            <a-button status="danger" @click="openReject">拒绝</a-button>
            <a-button type="primary" @click="openConfirm">签署并确认</a-button>
          </template>
        </template>
      </PageHeader>

      <a-alert v-if="pending" :type="expired ? 'error' : 'warning'" :show-icon="true">
        <template v-if="expired">已超过确认期限，采购单会被自动取消。</template>
        <template v-else>
          平台向你发起采购，请逐行核对采购价、预留容量和条款，在 <b>{{ formatTime(po.confirm_deadline) }}</b>（{{ deadlineText(po.confirm_deadline) }}）前签署或拒绝，逾期自动取消。
          签署后{{ prepay ? '平台按约定付预付款，到账后' : '' }}平台采购挂牌验真上线。
        </template>
      </a-alert>
      <a-alert v-else-if="po.status === 'exhausted'" type="warning" :show-icon="true">
        预付已用完，平台采购挂牌已暂停；平台续付到账后自动恢复。用完前正在进行的调用超出部分记平台应付。
      </a-alert>
      <a-alert v-else-if="po.status === 'canceled' && po.supplier_reject_reason" type="info">你已拒绝：{{ po.supplier_reject_reason }}</a-alert>
      <a-alert v-else-if="po.status === 'canceled' && po.cancel_reason" type="info">已取消：{{ po.cancel_reason }}</a-alert>
      <a-alert v-else-if="po.status === 'terminated'" type="error">已终止{{ po.terminate_reason ? `：${po.terminate_reason}` : '' }}</a-alert>
      <a-alert v-if="started && deposit?.pending" type="warning" :show-icon="true">
        本单要求履约保证金 <Money :value="deposit.required_micros" :tooltip="false" />，已到账 <Money :value="deposit.received_micros" :tooltip="false" />。
        保证金到账前平台不能登记预付，平台采购挂牌也不会上线；请按付款记录里「你缴纳履约保证金」一批对公转账，备注采购单号。
      </a-alert>
      <a-alert v-if="(quality?.open_deductions ?? 0) > 0" type="warning" :show-icon="true">
        本单有 {{ quality?.open_deductions }} 笔质量扣款未生效（申辩期内或待平台裁定），请在下方「质量扣款与追偿」查看并在期限内处理。
      </a-alert>
      <a-alert v-if="(quality?.recovery_outstanding_micros ?? 0) > 0" type="error" :show-icon="true">
        本单追偿应收还有 <Money :value="quality!.recovery_outstanding_micros" :tooltip="false" /> 未收回。未收回前，你在开放市场的应结收入按这个金额暂挂（「卖出收入」里显示「平台采购追偿暂挂」），收回后自动解除；
        平台也可以用暂挂的收入或你的履约保证金直接抵扣。
      </a-alert>

      <!-- 履约汇总 -->
      <div v-if="started" class="pd-cards">
        <div class="st-stat-card">
          <div class="st-stat-card__label">已收预付</div>
          <div class="st-stat-card__value"><Money :value="po.prepay_paid_micros" /></div>
          <div class="st-stat-card__foot">
            <template v-if="prepay">约定预付 <Money :value="po.prepay_total_micros" :tooltip="false" /></template>
            <template v-else>后付月结，无预付</template>
          </div>
        </div>
        <div class="st-stat-card">
          <div class="st-stat-card__label">已履约</div>
          <div class="st-stat-card__value"><Money :value="fulfilled" /></div>
          <div class="st-stat-card__foot">预付抵扣 <Money :value="po.consumed_micros" :tooltip="false" /> + 记应付 <Money :value="po.payable_total_micros" :tooltip="false" /></div>
        </div>
        <div class="st-stat-card">
          <div class="st-stat-card__label">剩余预付</div>
          <div class="st-stat-card__value"><Money :value="po.prepay_balance_micros" /></div>
          <div class="st-stat-card__foot">
            <template v-if="po.daily_avg_7d_micros">近 7 天日均 <Money :value="po.daily_avg_7d_micros" :tooltip="false" /><template v-if="po.days_left !== null"> · 约可用 {{ po.days_left }} 天</template></template>
            <template v-else>近 7 天没有消耗</template>
          </div>
        </div>
        <div class="st-stat-card">
          <div class="st-stat-card__label">平台应付未付</div>
          <div class="st-stat-card__value"><Money :value="po.payable_balance_micros" /></div>
          <div class="st-stat-card__foot">
            已结清 <Money :value="po.payable_settled_micros" :tooltip="false" /><template v-if="po.payable_offset_micros"> · 预付冲抵 <Money :value="po.payable_offset_micros" :tooltip="false" /></template>
          </div>
        </div>
        <div v-if="po.refunded_micros || po.forfeited_micros" class="st-stat-card">
          <div class="st-stat-card__label">{{ po.forfeited_micros ? '已作废预付' : '已退还平台' }}</div>
          <div class="st-stat-card__value"><Money :value="po.forfeited_micros || po.refunded_micros" /></div>
          <div class="st-stat-card__foot">到期未用完的预付</div>
        </div>
      </div>

      <!-- 采购明细 -->
      <div class="st-card">
        <div class="st-section-title">采购明细与预留容量</div>
        <a-table :data="po.items" row-key="id" :pagination="false" :scroll="{ x: 1000 }">
          <template #columns>
            <a-table-column title="模型 / 资产" :width="220">
              <template #cell="{ record }">
                <div class="st-num">{{ record.model_code }}</div>
                <div class="pd-sub">
                  <router-link :to="`/sell/assets/${record.asset_id}`">{{ record.asset_name || record.asset_id }}</router-link>
                  <template v-if="record.source_short_code"> · 开放挂牌 <CopyText :text="record.source_short_code" /></template>
                </div>
              </template>
            </a-table-column>
            <a-table-column title="采购价 输入 / 输出" :width="170" align="right">
              <template #cell="{ record }">
                <UnitPrice :value="record.cost.in_micros_per_m" bare /> / <UnitPrice :value="record.cost.out_micros_per_m" bare />
                <div v-if="record.price_mode === 'ref_discount'" class="pd-sub">
                  参考价 × {{ formatPpm(record.discount_ppm ?? 0) }}<template v-if="record.ref_locked_at">，{{ formatDate(record.ref_locked_at) }} 锁定</template>
                  <a-tooltip v-if="record.ref_snapshot" :content="`锁定时官方参考价：输入 ¥${microToUnitPrice(record.ref_snapshot.in_micros_per_m)} / 输出 ¥${microToUnitPrice(record.ref_snapshot.out_micros_per_m)}（每百万 tokens）；之后参考价变动不影响本单`">
                    <span class="pd-help">?</span>
                  </a-tooltip>
                </div>
              </template>
            </a-table-column>
            <a-table-column title="缓存读取 / 写入" :width="140" align="right">
              <template #cell="{ record }"><UnitPrice :value="record.cost.cache_read_micros_per_m" bare /> / <UnitPrice :value="record.cost.cache_write_micros_per_m" bare /></template>
            </a-table-column>
            <a-table-column title="预留每分钟请求（RPM）" :width="130" align="right">
              <template #cell="{ record }"><span class="st-num">{{ formatNumber(record.reserved_rpm) }}</span></template>
            </a-table-column>
            <a-table-column title="预留每分钟 token（TPM）" :width="150" align="right">
              <template #cell="{ record }"><span class="st-num">{{ formatNumber(record.reserved_tpm) }}</span></template>
            </a-table-column>
            <a-table-column title="独家" :width="220">
              <template #cell="{ record }">
                <template v-if="record.exclusive">
                  <a-tag size="small" class="st-tag st-tag--orange">独家</a-tag>
                  <div class="pd-sub">采购期间你同资产同模型的开放挂牌暂停，结束后自动恢复</div>
                </template>
                <span v-else class="pd-muted">非独家（开放挂牌照常）</span>
              </template>
            </a-table-column>
          </template>
        </a-table>
        <div class="pd-note">单价单位：¥ / 百万 tokens。按平台计量的 token × 采购价结算（与买家扣费同一口径），不收平台服务费。</div>
      </div>

      <!-- 条款 -->
      <div class="st-card">
        <div class="st-section-title">条款</div>
        <a-descriptions :column="{ xs: 1, md: 2, lg: 3 }" size="medium" :label-style="{ width: '120px' }">
          <a-descriptions-item label="付款方式">{{ TERMS_LABEL[po.payment_terms] ?? po.payment_terms }}</a-descriptions-item>
          <a-descriptions-item v-if="prepay" label="预付总额"><Money :value="po.prepay_total_micros" /></a-descriptions-item>
          <a-descriptions-item v-if="po.payment_terms === 'prepay_tranche'" label="分批">
            每批 <Money :value="po.tranche_amount_micros" />，已付预付用到 {{ ppmPercent(po.tranche_trigger_ppm) }} 时下一批到期
          </a-descriptions-item>
          <a-descriptions-item label="有效期"><span class="st-num">{{ formatDate(po.valid_from) }} ~ {{ formatDate(po.valid_to) }}</span></a-descriptions-item>
          <a-descriptions-item v-if="prepay" label="到期没用完">
            {{ UNUSED_LABEL[po.unused_policy] ?? po.unused_policy }}<template v-if="po.unused_policy === 'extend_then_refund'">（顺延 {{ po.extend_days }} 天）</template>
            <span v-if="po.extended_at" class="pd-muted">，已于 {{ formatDate(po.extended_at) }} 顺延</span>
          </a-descriptions-item>
          <a-descriptions-item v-if="prepay" label="超出预付">
            {{ po.overage_allowed ? '允许：用完后继续服务，超出部分记平台应付' : '不允许：用完即暂停，续付后恢复' }}
          </a-descriptions-item>
          <a-descriptions-item label="供应商类型">{{ typeLabel }}</a-descriptions-item>
          <a-descriptions-item label="买家端展示">
            <template v-if="started">{{ po.display_consent ? `供货：${po.display_name ?? po.supplier.display_name} · ${typeLabel}` : '不展示供货方' }}</template>
            <template v-else>签署时选择</template>
          </a-descriptions-item>
          <a-descriptions-item label="收款账户">
            <template v-if="po.payout_account?.bank_name">{{ po.payout_account.holder_name }} · {{ po.payout_account.bank_name }} 尾号 {{ po.payout_account.account_no_tail }}</template>
            <span v-else class="pd-muted">—</span>
          </a-descriptions-item>
          <a-descriptions-item label="协议">
            <template v-if="po.agreement">
              《平台采购协议》{{ po.agreement.version }}<span v-if="po.supplier_confirmed_at" class="pd-muted">，{{ formatTime(po.supplier_confirmed_at) }} 签署</span>
            </template>
            <template v-else-if="po.current_agreement">签署当前版本 {{ po.current_agreement.version }}</template>
            <span v-else class="pd-muted">未发布</span>
          </a-descriptions-item>
        </a-descriptions>
        <div v-if="po.quality_terms" class="pd-block">
          <div class="pd-block__k">质量条款</div>
          <div class="pd-block__v">{{ po.quality_terms }}</div>
        </div>
        <div v-if="ruleLines.length" class="pd-block">
          <div class="pd-block__k">质量扣款规则</div>
          <div class="pd-block__v">
            <div v-for="l in ruleLines" :key="l.k"><b>{{ l.k }}</b>：{{ l.v }}</div>
            <div class="pd-muted pd-small">扣款先从剩余预付扣，其次冲抵平台应付，仍不够的记追偿应收。每笔扣款通知后有申辩期，逾期未申辩自动生效。</div>
          </div>
        </div>
        <div v-if="dataTerms.length" class="pd-block">
          <div class="pd-block__k">数据条款</div>
          <div class="pd-block__v">
            <div v-for="[k, v] in dataTerms" :key="k">{{ k }}：{{ v }}</div>
          </div>
        </div>
      </div>

      <!-- 履约保证金 -->
      <div v-if="started && deposit" class="st-card">
        <div class="st-section-title">
          履约保证金
          <a-tag size="small" :class="['st-tag', deposit.pending ? 'st-tag--orange' : 'st-tag--green', 'pd-title-tag']">{{ deposit.pending ? '未收齐' : '已收齐' }}</a-tag>
        </div>
        <a-descriptions :column="{ xs: 2, md: 5 }" size="medium" layout="vertical">
          <a-descriptions-item label="要求"><Money :value="deposit.required_micros" /></a-descriptions-item>
          <a-descriptions-item label="已收"><Money :value="deposit.received_micros" /></a-descriptions-item>
          <a-descriptions-item label="已抵扣追偿"><Money :value="deposit.used_micros" /></a-descriptions-item>
          <a-descriptions-item label="已退还"><Money :value="deposit.refunded_micros" /></a-descriptions-item>
          <a-descriptions-item label="平台在手"><Money :value="deposit.held_micros" /></a-descriptions-item>
        </a-descriptions>
        <div class="pd-note">
          保证金记在你卖家账户的「保证金」科目，与开放市场共用；可用于抵扣本单的追偿应收。采购单关闭且没有欠款后，平台按科目实际余额退还（走付款记录「退还履约保证金」）。
        </div>
      </div>

      <!-- 质量扣款与追偿 -->
      <div v-if="started" class="st-card">
        <div class="st-section-title">
          质量扣款与追偿
          <a-link class="pd-title-link" @click="router.push({ path: '/sell/po-deductions', query: { po_id: po.id, po_no: po.po_no, tab: 'all' } })">全部扣款单</a-link>
        </div>
        <div v-if="quality && quality.deduction_total_micros > 0" class="pd-qsum">
          <span>已生效扣款 <Money :value="quality.deduction_total_micros" :tooltip="false" /></span>
          <span class="pd-muted">从预付扣 <Money :value="quality.from_prepay_micros" :tooltip="false" /></span>
          <span class="pd-muted">冲抵应付 <Money :value="quality.from_payable_micros" :tooltip="false" /></span>
          <span class="pd-muted">记追偿应收 <Money :value="quality.to_receivable_micros" :tooltip="false" /></span>
          <span :class="quality.recovery_outstanding_micros ? 'pd-danger' : 'pd-muted'">未收回 <Money :value="quality.recovery_outstanding_micros" :tooltip="false" /></span>
        </div>
        <a-alert v-if="extrasError" type="error" class="pd-modal-alert">{{ extrasError }} <a-link @click="loadExtras">重试</a-link></a-alert>
        <a-table :data="deductions" row-key="id" :pagination="deductions.length > 10 ? { pageSize: 10 } : false" size="small" :scroll="{ x: 760 }">
          <template #empty><EmptyState compact title="没有扣款" description="按约定履约就不会有扣款" /></template>
          <template #columns>
            <a-table-column title="扣款单号" :width="180">
              <template #cell="{ record }"><a-link class="st-num" @click="router.push(`/sell/po-deductions/${record.id}`)">{{ record.deduction_no }}</a-link></template>
            </a-table-column>
            <a-table-column title="规则" :width="120">
              <template #cell="{ record }">{{ DEDUCTION_RULE_LABEL[record.rule as keyof typeof DEDUCTION_RULE_LABEL] ?? record.rule }}</template>
            </a-table-column>
            <a-table-column title="金额" align="right" :width="120"><template #cell="{ record }"><Money :value="record.amount_micros" /></template></a-table-column>
            <a-table-column title="待你支付" align="right" :width="120">
              <template #cell="{ record }"><Money v-if="record.outstanding_micros" :value="record.outstanding_micros" /><span v-else class="pd-muted">—</span></template>
            </a-table-column>
            <a-table-column title="状态" :width="200">
              <template #cell="{ record }">
                <a-tag size="small" :class="['st-tag', `st-tag--${DEDUCTION_STATUS[record.status as keyof typeof DEDUCTION_STATUS]?.tone ?? 'gray'}`]">
                  {{ DEDUCTION_STATUS[record.status as keyof typeof DEDUCTION_STATUS]?.label ?? record.status }}
                </a-tag>
                <span v-if="record.status === 'notified' && leftText(record.appeal_deadline)" class="pd-warn">申辩{{ leftText(record.appeal_deadline) }}</span>
              </template>
            </a-table-column>
          </template>
        </a-table>
      </div>

      <!-- 采购对账单 -->
      <div v-if="started && showStatements" class="st-card">
        <div class="st-section-title">
          采购对账单
          <a-link class="pd-title-link" @click="router.push({ path: '/sell/po-statements', query: { po_id: po.id, po_no: po.po_no, tab: 'all' } })">全部对账单</a-link>
        </div>
        <a-table :data="statements" row-key="id" :pagination="false" size="small" :scroll="{ x: 760 }">
          <template #empty><EmptyState compact title="还没有对账单" description="每月 3 日出上一个月（北京时间）的对账单；没有应付变动的月份不出单" /></template>
          <template #columns>
            <a-table-column title="月份" :width="90"><template #cell="{ record }"><span class="st-num">{{ record.period }}</span></template></a-table-column>
            <a-table-column title="对账单号" :width="180">
              <template #cell="{ record }"><a-link class="st-num" @click="router.push(`/sell/po-statements/${record.id}`)">{{ record.statement_no }}</a-link></template>
            </a-table-column>
            <a-table-column title="采购成本" align="right" :width="120"><template #cell="{ record }"><Money :value="record.cost_micros" /></template></a-table-column>
            <a-table-column title="应付净额" align="right" :width="120"><template #cell="{ record }"><Money :value="record.net_payable_micros" /></template></a-table-column>
            <a-table-column title="状态" :width="200">
              <template #cell="{ record }">
                <a-tag size="small" :class="['st-tag', `st-tag--${STATEMENT_STATUS[record.status as keyof typeof STATEMENT_STATUS]?.tone ?? 'gray'}`]">
                  {{ STATEMENT_STATUS[record.status as keyof typeof STATEMENT_STATUS]?.label ?? record.status }}
                </a-tag>
                <span v-if="record.status === 'pending_confirm' && leftText(record.confirm_deadline)" class="pd-warn">{{ leftText(record.confirm_deadline) }}</span>
              </template>
            </a-table-column>
          </template>
        </a-table>
        <div class="pd-note">确认期 7 天，逾期视为确认。确认后你开增值税专票（价税合计等于应付净额），平台登记后付款。</div>
      </div>

      <!-- 逐日消耗 -->
      <div v-if="started" class="st-card">
        <div class="st-section-title">逐日消耗（近 30 天，北京时间）</div>
        <EmptyState v-if="!po.daily.length" compact title="还没有消耗" description="平台采购挂牌上线后，买家每次调用按采购价从预付抵扣" />
        <template v-else>
          <v-chart class="pd-chart" :option="dailyOption" autoresize />
          <a-table :data="po.daily.slice().reverse()" row-key="day" size="small" :pagination="po.daily.length > 10 ? { pageSize: 10 } : false">
            <template #columns>
              <a-table-column title="日期" data-index="day" :width="120" />
              <a-table-column title="预付抵扣" align="right"><template #cell="{ record }"><Money :value="record.consumed_micros" detail /></template></a-table-column>
              <a-table-column title="记平台应付" align="right"><template #cell="{ record }"><Money :value="record.payable_micros" detail /></template></a-table-column>
              <a-table-column title="调用次数" align="right"><template #cell="{ record }"><span class="st-num">{{ formatNumber(record.records) }}</span></template></a-table-column>
            </template>
          </a-table>
        </template>
      </div>

      <!-- 付款记录 -->
      <div v-if="started" class="st-card">
        <div class="st-section-title">付款记录</div>
        <a-table :data="po.payments" row-key="id" :pagination="false" :scroll="{ x: 860 }">
          <template #empty><EmptyState compact title="还没有付款记录" /></template>
          <template #columns>
            <a-table-column title="批次" :width="70"><template #cell="{ record }">第 {{ record.batch_no }} 批</template></a-table-column>
            <a-table-column title="类型" :width="140">
              <template #cell="{ record }">{{ PAY_KIND_LABEL[record.kind as keyof typeof PAY_KIND_LABEL] ?? record.kind }}<span v-if="record.top_up" class="pd-muted">（追加）</span></template>
            </a-table-column>
            <a-table-column title="金额" align="right" :width="130"><template #cell="{ record }"><Money :value="record.amount_micros" /></template></a-table-column>
            <a-table-column title="状态" :width="120">
              <template #cell="{ record }">
                <a-tag size="small" :class="['st-tag', `st-tag--${PAY_STATUS[record.status as keyof typeof PAY_STATUS]?.tone ?? 'gray'}`]">
                  {{ PAY_STATUS[record.status as keyof typeof PAY_STATUS]?.label ?? record.status }}
                </a-tag>
              </template>
            </a-table-column>
            <a-table-column title="到期 / 付款日" :width="130">
              <template #cell="{ record }">
                <span class="st-num">{{ record.paid_on ?? (record.due_at ? formatDate(record.due_at) : '—') }}</span>
                <div v-if="record.deadline_at && !record.paid_on && ['due', 'failed'].includes(record.status)" class="pd-muted">请在 {{ formatTime(record.deadline_at) }} 前到账</div>
                <a-link v-if="record.overdue_deduction_id" @click="router.push(`/sell/po-deductions/${record.overdue_deduction_id}`)">逾期已转追偿</a-link>
              </template>
            </a-table-column>
            <a-table-column title="银行流水号" :width="170"><template #cell="{ record }"><span class="st-num">{{ record.bank_ref ?? '—' }}</span></template></a-table-column>
            <a-table-column title="备注"><template #cell="{ record }">{{ record.note ?? '' }}</template></a-table-column>
          </template>
        </a-table>
        <div class="pd-note">
          「退还未用预付」是你退还给平台的款项，请在「到期 / 付款日」列写明的到账期限前付到平台对公账户；平台登记到账后采购单关闭。
          逾期未到账的转为追偿，平台从你的开放市场待结算收入和已结束采购单的保证金里自动抵扣，结清前不能发起结算申请、不能转入余额。
        </div>
      </div>

      <!-- 时间线 -->
      <div class="st-card">
        <div class="st-section-title">进度</div>
        <a-timeline v-if="events.length" class="pd-timeline">
          <a-timeline-item v-for="(e, i) in events" :key="i" :label="formatTime(e.created_at)">
            {{ eventText(e) }}<span v-if="e.note" class="pd-muted">：{{ e.note }}</span>
          </a-timeline-item>
        </a-timeline>
        <span v-else class="pd-muted">暂无记录</span>
      </div>
    </template>

    <!-- 签署弹窗 -->
    <a-modal
      v-model:visible="confirm.visible"
      title="签署《平台采购协议》"
      :width="560"
      :mask-closable="false"
      :ok-loading="confirm.saving"
      ok-text="签署并确认"
      unmount-on-close
      @before-ok="(done: (v: boolean) => void) => { submitConfirm().finally(() => done(false)) }"
    >
      <template v-if="po">
        <p class="pd-p">
          采购单 <span class="st-num">{{ po.po_no }}</span>：{{ po.items.length }} 个模型，{{ TERMS_LABEL[po.payment_terms] }}<template v-if="prepay">，预付 <Money :value="po.prepay_total_micros" /></template>，
          有效期 {{ formatDate(po.valid_from) }} ~ {{ formatDate(po.valid_to) }}。签署即同意按本采购单的采购价、预留容量和条款履约。
        </p>
        <a-alert v-if="!po.current_agreement" type="error" class="pd-modal-alert">《平台采购协议》尚未发布，暂不能签署，请联系平台。</a-alert>
        <a-alert v-else type="warning" class="pd-modal-alert">《平台采购协议》正文以签署时的版本为准；协议更新时会另行请你确认新版本。</a-alert>
        <a-form :model="confirm" layout="vertical">
          <a-form-item v-if="po.current_agreement" :validate-status="confirm.tried && !confirm.read ? 'error' : undefined" :help="confirm.tried && !confirm.read ? '请先阅读并同意协议' : undefined">
            <a-checkbox v-model="confirm.read">
              我已阅读并同意
              <a :href="agreementContentUrl(po.current_agreement.id)" target="_blank" rel="noopener" @click.stop>《平台采购协议》{{ po.current_agreement.version }}</a>
            </a-checkbox>
            <AgreementSummary kind="procurement" style="margin-top: 6px" />
          </a-form-item>
          <a-form-item label="买家端展示供货方">
            <div class="pd-consent">
              <a-switch v-model="confirm.consent" size="small" />
              <span>{{ confirm.consent ? '同意展示' : '不展示' }}</span>
            </div>
            <template #extra>同意后，平台采购挂牌在报价表里「SpeedToken 自营」下方加一行灰色小字；不同意则只显示「SpeedToken 自营」。签署后不能在这里修改。</template>
          </a-form-item>
          <a-form-item
            v-if="confirm.consent"
            label="展示名"
            :validate-status="confirm.tried && confirmError.includes('展示名') ? 'error' : undefined"
            :help="confirm.tried && confirmError.includes('展示名') ? confirmError : undefined"
          >
            <a-input v-model="confirm.name" :max-length="40" show-word-limit :placeholder="po.supplier.display_name" />
            <template #extra>
              预览：<span class="pd-preview">供货：{{ confirm.name.trim() || po.supplier.display_name }} · {{ typeLabel }}</span>
            </template>
          </a-form-item>
        </a-form>
      </template>
    </a-modal>

    <!-- 拒绝弹窗 -->
    <a-modal
      v-model:visible="reject.visible"
      title="拒绝采购单"
      :width="520"
      :mask-closable="false"
      :ok-loading="reject.saving"
      ok-text="确认拒绝"
      :ok-button-props="{ status: 'danger' }"
      unmount-on-close
      @before-ok="(done: (v: boolean) => void) => { submitReject().finally(() => done(false)) }"
    >
      <p class="pd-p">拒绝后采购单取消，平台会看到你的原因，可以调整后重新发起。</p>
      <a-form :model="reject" layout="vertical">
        <a-form-item label="拒绝原因" required :validate-status="reject.tried && rejectError ? 'error' : undefined" :help="reject.tried && rejectError ? rejectError : undefined">
          <a-textarea v-model="reject.reason" :max-length="500" show-word-limit :auto-size="{ minRows: 3, maxRows: 6 }" placeholder="例如：采购价低于成本、预留容量超出上游配额、有效期太长" />
        </a-form-item>
      </a-form>
    </a-modal>
  </div>
</template>

<style scoped>
.pd-cards { display: grid; grid-template-columns: repeat(auto-fit, minmax(200px, 1fr)); gap: 16px; }
.pd-cards .st-stat-card { height: auto; min-height: 104px; }
.pd-sub { font-size: 12px; color: var(--st-text-3); margin-top: 2px; line-height: 20px; }
.pd-muted { color: var(--st-text-3); }
.pd-note { margin-top: 10px; font-size: 12px; color: var(--st-text-3); }
.pd-block { margin-top: 12px; display: flex; gap: 12px; font-size: 13px; line-height: 22px; }
.pd-block__k { flex: none; width: 120px; color: var(--st-text-3); }
.pd-block__v { color: var(--st-text-1); white-space: pre-wrap; }
.pd-chart { height: 240px; margin-bottom: 12px; }
.pd-timeline { padding-left: 4px; }
.pd-p { margin: 0 0 12px; color: var(--st-text-2); font-size: 13px; line-height: 22px; }
.pd-modal-alert { margin-bottom: 12px; }
.pd-consent { display: flex; align-items: center; gap: 8px; }
.pd-small { font-size: 12px; margin-top: 4px; }
.pd-help { display: inline-block; width: 14px; height: 14px; line-height: 14px; text-align: center; border-radius: 50%; background: var(--st-info-light); color: var(--st-text-3); font-size: 10px; margin-left: 4px; cursor: help; }
.pd-title-tag { margin-left: 8px; vertical-align: middle; }
.pd-title-link { margin-left: 12px; font-size: 13px; font-weight: normal; }
.pd-qsum { display: flex; flex-wrap: wrap; gap: 8px 20px; font-size: 13px; margin-bottom: 12px; }
.pd-danger { color: var(--st-danger); }
.pd-warn { margin-left: 6px; font-size: 12px; color: var(--st-warning); }
.pd-preview { font-size: 12px; color: var(--st-text-3); background: var(--st-info-light); padding: 1px 6px; border-radius: 3px; }
.pd-lawyer { margin-left: 6px; }
</style>
