<script setup lang="ts">
/**
 * 对账单详情抽屉（宽 720px）：金额构成、按挂牌汇总、下载逐笔明细；底部确认 / 提异议 / 整单转入 / 发起结算申请。
 * 操作本身由 StatementsTab 执行，这里只发事件。
 */
import { useOperator } from '@/composables/operator'
import { computed, ref, watch } from 'vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import { useRouter } from 'vue-router'
import { getStatement, type ProgressStep, type StatementDetail } from '@/api/console/sell-statements'
import { getQuality, type QualityItem } from '@/api/console/sell-reports'
import { formatTime } from '@/utils/format'
import IncomeEntriesDrawer from './IncomeEntriesDrawer.vue'
import { errMsg, PAID_VIA_LABEL, upper } from './helpers'

const props = defineProps<{ visible: boolean; statementId: string | null; individual: boolean; version: number }>()
const emit = defineEmits<{
  (e: 'update:visible', v: boolean): void
  (e: 'confirm', s: StatementDetail): void
  (e: 'dispute', s: StatementDetail): void
  (e: 'transfer', s: StatementDetail): void
  (e: 'request', s: StatementDetail): void
  (e: 'download', s: StatementDetail): void
}>()

const entriesVisible = ref(false)
const loading = ref(false)
let seq = 0
const error = ref('')
const detail = ref<StatementDetail | null>(null)
const listingMap = ref<Record<string, QualityItem>>({})
let listingLoaded = false

async function load() {
  if (!props.statementId) return
  const run = ++seq
  detail.value = null
  loading.value = true
  error.value = ''
  try {
    const result = await getStatement(props.statementId, false, { silent: true })
    if (run !== seq) return
    detail.value = result
  } catch (e) {
    if (run === seq) error.value = errMsg(e, '对账单加载失败')
  } finally {
    if (run === seq) loading.value = false
  }
  // 后端子表已带短码与资产名；只有缺的时候（旧版本接口）才读质量报告补名称
  const missing = (detail.value?.listings ?? []).some((l) => l.listing_id && !l.short_code)
  if (missing && !listingLoaded) {
    listingLoaded = true
    getQuality({ silent: true })
      .then((q) => {
        const m: Record<string, QualityItem> = {}
        for (const it of q.items) m[it.listing_id] = it
        listingMap.value = m
      })
      .catch(() => undefined)
  }
}

watch(
  () => [props.visible, props.statementId, props.version] as const,
  ([v]) => {
    entriesVisible.value = false
    if (v) void load()
    else ++seq
  },
  { immediate: true },
)

const rows = computed(() => {
  const d = detail.value
  if (!d) return []
  const r: { label: string; note?: string; value: number; signed?: boolean; muted?: boolean }[] = [
    { label: '成交额合计', value: d.gross_total_micros },
    { label: '平台服务费合计', note: '逐笔之和 − 冲正退回的服务费', value: -d.platform_fee_total_micros },
    { label: '验真补偿', note: '2026 年 11 月 24 日之前的验真与抽检调用，按挂牌价结给卖家，不是买家成交；此后不再产生', value: d.probe_total_micros },
    { label: '冲正扣减', note: '争议退款、关联交易确认等冲正，按原成交额列示；退回的服务费已在上一行扣减', value: -d.reversal_total_micros },
  ]
  if (d.adjustment_total_micros) r.push({ label: '返还、赔付与调整', value: d.adjustment_total_micros })
  if (d.reversal_external_total_micros) r.push({ label: '冲正中由保证金或欠款承担的部分（加回）', value: d.reversal_external_total_micros })
  r.push({ label: '已转入余额', note: '本期收入中已随时转入余额的部分', value: -d.transferred_amount_micros })
  r.push({ label: '上期尾差结转', value: d.carry_in_micros })
  if (d.debt_offset_micros) r.push({ label: '欠款抵扣', value: -d.debt_offset_micros })
  return r
})

const listingRows = computed(() =>
  (detail.value?.listings ?? []).map((l, i) => {
    const q = l.listing_id ? listingMap.value[l.listing_id] : undefined
    const asset = l.asset_name ?? q?.asset_name
    return { ...l, _key: l.listing_id ?? `row-${i}`, name: asset ? `${asset} / ${l.model_code ?? q?.model_code ?? ''}` : l.model_code || '—', short: l.short_code ?? q?.short_code ?? '' }
  }),
)

const canConfirm = computed(() => detail.value?.status === 'pending_confirm')

// 进度条确认 → 锁定 → 开票 → 审核 → 付款，当前步写清在等谁
const router = useRouter()
const currentStep = computed(() => detail.value?.progress?.find((p) => p.state === 'current') ?? null)
const progressCurrent = computed(() => {
  const ps = detail.value?.progress ?? []
  const i = ps.findIndex((p) => p.state === 'current')
  return i >= 0 ? i + 1 : ps.length + 1
})
const progressStatus = computed(() => (currentStep.value?.waiting?.includes('失败') || currentStep.value?.waiting?.includes('没通过') ? 'error' : 'process'))
function stepDesc(p: ProgressStep) {
  if (p.state === 'skipped') return '不需要'
  if (p.state === 'done') return `${p.at ? formatTime(p.at, 'MM-DD') : ''}${p.by ? ` ${p.by}` : ''}`
  return ''
}
function goInvoice(id: string) {
  emit('update:visible', false)
  void router.replace({ query: { tab: 'requests', invoice: id } })
}
/** 对账单 / 账单抬头、开票方都是运营主体（系统设置 operator_entity） */
const { operator } = useOperator()
</script>

<template>
  <a-drawer :visible="visible" width="min(720px, 100vw)" unmount-on-close @cancel="emit('update:visible', false)">
    <template #title>
      <span>对账单 {{ detail?.statement_no ?? '' }}</span>
    </template>
    <a-spin :loading="loading" class="sd-body">
      <a-alert v-if="error" type="error">
        {{ error }} <a-link @click="load">重试</a-link>
      </a-alert>
      <template v-else-if="detail">
        <div class="sd-issuer">出单方：{{ operator.name }}<template v-if="operator.uscc">（统一社会信用代码 {{ operator.uscc }}）</template></div>
        <div class="sd-meta">
          <StatusTag kind="statement" :value="upper(detail.status)" />
          <span>对账周期 {{ detail.period_start }} ~ {{ detail.period_end }}</span>
          <a-link v-if="detail.entry_count" @click="entriesVisible = true">查看 {{ detail.entry_count }} 笔分录</a-link>
          <span v-else>无结算分录</span>
          <IncomeEntriesDrawer v-if="entriesVisible" :statement="detail" @close="entriesVisible = false" />
          <span v-if="detail.paid_via">结清方式：{{ PAID_VIA_LABEL[detail.paid_via] }}</span>
        </div>
        <div v-if="detail.progress?.length" class="sd-progress">
          <a-steps :current="progressCurrent" size="small" label-placement="vertical" :status="progressStatus">
            <a-step v-for="p in detail.progress" :key="p.key" :description="stepDesc(p)">{{ p.label }}</a-step>
          </a-steps>
          <div v-if="currentStep?.waiting" class="sd-waiting">
            <icon-clock-circle /> {{ currentStep.waiting }}
            <a-link v-if="currentStep.key === 'invoice' && detail.settlement_request_id" @click="goInvoice(detail.settlement_request_id)">去上传发票</a-link>
          </div>
        </div>
        <a-alert v-if="detail.status === 'pending_confirm'" type="info" class="sd-alert">
          请核对后确认或提异议。未确认的对账单不能发起结算申请；确认后由财务复核锁定，锁定后金额不再变化。
        </a-alert>
        <a-alert v-else-if="detail.status === 'disputed'" type="warning" class="sd-alert">
          你已提异议：{{ detail.seller_dispute_note || '—' }}。财务处理后对账单回到「待确认」。
        </a-alert>
        <a-alert v-else-if="detail.status === 'confirmed'" type="info" class="sd-alert">已确认，等系统检查后锁定（被拦下的由财务复核）。</a-alert>
        <a-alert v-if="detail.after_lock_note" type="normal" class="sd-alert">锁定后：{{ detail.after_lock_note }}</a-alert>
        <a-alert v-if="detail.finance_note" type="normal" class="sd-alert">财务说明：{{ detail.finance_note }}</a-alert>

        <table class="sd-table">
          <tbody>
            <tr v-for="r in rows" :key="r.label">
              <td>
                {{ r.label }}
                <div v-if="r.note" class="sd-note">{{ r.note }}</div>
              </td>
              <td class="sd-amt"><Money :value="r.value" detail /></td>
            </tr>
            <tr class="sd-sub">
              <td>小计</td>
              <td class="sd-amt"><Money :value="detail.subtotal_micros" detail /></td>
            </tr>
            <tr class="sd-pay">
              <td>本期应结（结算到分）</td>
              <td class="sd-amt"><Money :value="detail.payable_amount_micros" :tooltip="false" /></td>
            </tr>
            <tr>
              <td>尾差，滚入下期</td>
              <td class="sd-amt"><Money :value="detail.rounding_carry_micros" detail /></td>
            </tr>
            <tr v-if="detail.deficit_to_debt_micros">
              <td>小计为负，差额记为欠款</td>
              <td class="sd-amt"><Money :value="detail.deficit_to_debt_micros" detail /></td>
            </tr>
          </tbody>
        </table>

        <div class="sd-section">
          <div class="st-section-title">按挂牌汇总</div>
          <a-button size="small" @click="emit('download', detail)">
            <template #icon><icon-download /></template>下载逐笔明细
          </a-button>
        </div>
        <a-table :data="listingRows" :pagination="false" size="small" row-key="_key">
          <template #columns>
            <a-table-column title="资产 / 模型">
              <template #cell="{ record }">
                {{ record.name }} <span v-if="record.short" class="st-num sd-short">@{{ record.short }}</span>
              </template>
            </a-table-column>
            <a-table-column title="请求数" align="right">
              <template #cell="{ record }"><span class="st-num">{{ record.requests.toLocaleString() }}</span></template>
            </a-table-column>
            <a-table-column title="成交额" align="right">
              <template #cell="{ record }"><Money :value="record.gross_micros" detail /></template>
            </a-table-column>
            <a-table-column title="平台服务费" align="right">
              <template #cell="{ record }"><Money :value="record.platform_fee_micros" detail /></template>
            </a-table-column>
            <a-table-column title="应结" align="right">
              <template #cell="{ record }"><Money :value="record.seller_income_micros" detail /></template>
            </a-table-column>
            <a-table-column title="冲正笔数" align="right" data-index="reversal_count" />
          </template>
        </a-table>
        <div class="sd-times">
          出单 {{ formatTime(detail.created_at) }}
          <template v-if="detail.confirmed_at"> · 确认 {{ formatTime(detail.confirmed_at) }}</template>
          <template v-if="detail.locked_at"> · 锁定 {{ formatTime(detail.locked_at) }}</template>
        </div>
      </template>
    </a-spin>
    <template #footer>
      <div class="sd-footer">
        <a-button @click="emit('update:visible', false)">关闭</a-button>
        <template v-if="detail">
          <a-button v-if="canConfirm" status="warning" @click="emit('dispute', detail)">提异议</a-button>
          <a-button v-if="canConfirm" type="primary" @click="emit('confirm', detail)">{{ individual ? '确认无误' : '确认并结算' }}</a-button>
          <a-button v-if="detail.can_transfer" :type="individual ? 'primary' : 'secondary'" @click="emit('transfer', detail)">整单转入余额</a-button>
          <a-button v-if="detail.can_request && !individual" type="primary" @click="emit('request', detail)">发起结算申请</a-button>
        </template>
      </div>
    </template>
  </a-drawer>
</template>

<style scoped>
.sd-body { display: block; min-height: 200px; }
.sd-meta { display: flex; gap: 16px; align-items: center; flex-wrap: wrap; color: var(--st-text-2); font-size: 13px; margin-bottom: 12px; }
.sd-alert { margin-bottom: 12px; }
.sd-progress { margin-bottom: 14px; padding: 12px; border: 1px solid var(--st-table-line); border-radius: 6px; }
.sd-waiting { margin-top: 10px; font-size: 13px; color: var(--st-text-2); display: flex; gap: 6px; align-items: center; flex-wrap: wrap; }
.sd-table { width: 100%; border-collapse: collapse; margin-bottom: 20px; }
.sd-table td { padding: 9px 12px; border-bottom: 1px solid var(--st-table-line); vertical-align: top; }
.sd-amt { text-align: right; white-space: nowrap; }
.sd-note { font-size: 12px; color: var(--st-text-3); margin-top: 2px; }
.sd-sub td { font-weight: 600; }
.sd-pay td { font-weight: 600; font-size: 16px; background: var(--st-primary-light); }
.sd-section { display: flex; align-items: center; justify-content: space-between; margin-bottom: 10px; }
.sd-section .st-section-title { margin-bottom: 0; }
.sd-short { color: var(--st-text-3); font-size: 12px; }
.sd-times { margin-top: 12px; font-size: 12px; color: var(--st-text-3); }
.sd-footer { display: flex; justify-content: flex-end; gap: 8px; }
.sd-issuer { font-size: 12px; color: var(--st-text-3); margin-bottom: 8px; }
</style>
