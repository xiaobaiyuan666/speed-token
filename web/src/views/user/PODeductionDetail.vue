<script setup lang="ts">
/**
 * 卖家中心「平台采购扣款」详情。
 * 站内信 po_deduction 的落地页 /sell/po-deductions/:id。
 * 看规则、认定时段、计算依据、平台证据、金额与分摊（从预付扣 / 冲抵平台应付 / 待你支付），追偿收回记录；
 * 申辩期内可「申辩」（理由 + 附件）或「确认」（立即生效），期满未申辩自动生效。
 * 接口：GET /api/console/sell/po-deductions/{id}；POST …/appeal、…/accept。
 */
import { computed, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import Money from '@/components/Money.vue'
import EmptyState from '@/components/EmptyState.vue'
import EvidenceUpload from './Disputes/EvidenceUpload.vue'
import { isApiError } from '@/api/errors'
import type { UploadedFile } from '@/api/console/files'
import {
  acceptSellerDeduction,
  appealSellerDeduction,
  getSellerDeduction,
  type SellerPODeduction,
} from '@/api/console/sell-purchase-orders'
import { formatMoney, formatNumber, formatPpm, formatTime } from '@/utils/format'
import { errMsg } from './Statements/helpers'
import { DEDUCTION_RULE_LABEL, DEDUCTION_STATUS, fileName, fileUrl, leftText, RECOVERY_KIND_LABEL } from './PurchaseOrders/labels'

const route = useRoute()
const router = useRouter()
const id = computed(() => String(route.params.id ?? ''))

const loading = ref(true)
const notFound = ref(false)
const loadError = ref('')
const d = ref<SellerPODeduction | null>(null)

async function load() {
  if (!id.value) return
  loading.value = true
  loadError.value = ''
  notFound.value = false
  try {
    d.value = await getSellerDeduction(id.value, { silent: true })
  } catch (e) {
    if (isApiError(e) && (e.status === 404 || e.code === 'not_found')) notFound.value = true
    else loadError.value = errMsg(e, '扣款单加载失败')
  } finally {
    loading.value = false
  }
}
watch(id, () => void load(), { immediate: true })

const status = computed(() => (d.value ? DEDUCTION_STATUS[d.value.status] : null))
/** 申辩期内且未过期限：可申辩、可确认 */
const canAct = computed(() => {
  const x = d.value
  if (!x || x.status !== 'notified') return false
  return !x.appeal_deadline || new Date(x.appeal_deadline).getTime() > Date.now()
})
/** 对账单负净额转成的追偿；未用预付逾期没退转成的追偿（都不是新的扣款，没有计算依据和申辩） */
const isRefund = computed(() => d.value?.rule === 'refund_overdue')
const isStmt = computed(() => d.value?.rule === 'statement' || isRefund.value)
/** 已逾期、还没收回完 */
const overdue = computed(() => !!d.value?.overdue_at && (d.value?.outstanding_micros ?? 0) > 0)
const basis = computed(() => (isStmt.value ? null : d.value?.basis ?? null))
const evidenceFiles = computed(() => d.value?.evidence?.files ?? [])
const breached = computed(() => {
  const m: Record<string, string> = { respond: '响应超时', plan: '给出方案超时', fix: '修复超时' }
  return (basis.value?.response_breached ?? []).map((k) => m[k] ?? k)
})

/* ---------------- 申辩 ---------------- */
const appeal = reactive({ visible: false, reason: '', files: [] as UploadedFile[], tried: false, saving: false })
function openAppeal() {
  appeal.reason = ''
  appeal.files = []
  appeal.tried = false
  appeal.visible = true
}
const appealError = computed(() => {
  const r = appeal.reason.trim()
  if (!r) return '请写申辩理由'
  if ([...r].length > 2000) return '申辩理由最多 2000 字'
  return ''
})
async function submitAppeal() {
  appeal.tried = true
  if (appealError.value || !d.value) return
  appeal.saving = true
  try {
    d.value = await appealSellerDeduction(d.value.id, { reason: appeal.reason.trim(), files: appeal.files.map((f) => f.key) }, { silent: true })
    Message.success('已提交申辩，平台财务会裁定并通知你')
    appeal.visible = false
    void load()
  } catch (e) {
    Message.error(errMsg(e, '申辩提交失败，请稍后再试'))
    if (isApiError(e) && e.status === 409) void load()
  } finally {
    appeal.saving = false
  }
}

/* ---------------- 确认 ---------------- */
function openAccept() {
  const x = d.value
  if (!x) return
  Modal.confirm({
    title: '确认这笔扣款？',
    content: `确认后扣款 ${formatMoney(x.amount_micros)} 立即生效，不能再申辩。`,
    okText: '确认扣款',
    onBeforeOk: async () => {
      try {
        d.value = await acceptSellerDeduction(x.id, { silent: true })
        Message.success('已确认，扣款已生效')
        void load()
        return true
      } catch (e) {
        Message.error(errMsg(e, '操作失败，请稍后再试'))
        if (isApiError(e) && e.status === 409) void load()
        return false
      }
    },
  })
}
</script>

<template>
  <div class="st-page">
    <template v-if="loading && !d">
      <PageHeader title="平台采购扣款" />
      <div class="st-card"><a-skeleton animation><a-skeleton-line :rows="6" /></a-skeleton></div>
    </template>
    <template v-else-if="notFound">
      <PageHeader title="平台采购扣款" />
      <div class="st-card">
        <EmptyState title="扣款单不存在" description="可能已被平台撤回，或不是发给你的扣款单">
          <a-button @click="router.push('/sell/po-deductions')">返回列表</a-button>
        </EmptyState>
      </div>
    </template>
    <template v-else-if="loadError || !d">
      <PageHeader title="平台采购扣款" />
      <a-alert type="error">{{ loadError || '加载失败' }} <a-link @click="load">重试</a-link></a-alert>
    </template>
    <template v-else>
      <PageHeader :title="`扣款单 ${d.deduction_no}`" :breadcrumb="['卖家中心', '平台采购扣款', d.deduction_no]">
        <template #extra>
          <a-tag size="large" :class="['st-tag', `st-tag--${status?.tone ?? 'gray'}`]">{{ status?.label ?? d.status }}</a-tag>
          <a-button @click="router.push(`/sell/purchase-orders/${d.purchase_order_id}`)">查看采购单</a-button>
          <template v-if="canAct">
            <a-button @click="openAppeal">申辩</a-button>
            <a-button type="primary" @click="openAccept">确认扣款</a-button>
          </template>
        </template>
      </PageHeader>

      <a-alert v-if="canAct" type="warning" :show-icon="true">
        平台认定采购单 <span class="st-num">{{ d.po_no }}</span> 有一笔质量扣款。如有异议，请在 <b>{{ formatTime(d.appeal_deadline) }}</b>（{{ leftText(d.appeal_deadline) }}）前申辩；
        逾期没申辩自动生效。申辩后由平台财务裁定（维持、改金额或撤销）。
      </a-alert>
      <a-alert v-else-if="d.status === 'notified'" type="info">已过申辩期限，扣款将自动生效。</a-alert>
      <a-alert v-else-if="d.status === 'appealed'" type="info">你已于 {{ formatTime(d.appealed_at) }} 申辩，等待平台财务裁定。</a-alert>
      <a-alert v-else-if="d.status === 'withdrawn' || d.status === 'rejected'" type="success">这笔扣款已撤销，不扣你的钱。</a-alert>
      <a-alert v-if="isRefund" type="info">
        这不是一笔新的扣款：采购单
        <a-link class="st-num" @click="router.push(`/sell/purchase-orders/${d.purchase_order_id}`)">{{ d.po_no }}</a-link>
        结清后有未用预付要退还平台，过了到账期限还没到账，这笔未用预付按协议转为追偿，需要你支付。
      </a-alert>
      <a-alert v-else-if="isStmt" type="info">
        这不是一笔新的扣款：采购对账单
        <a-link v-if="d.statement_id" class="st-num" @click="router.push(`/sell/po-statements/${d.statement_id}`)">{{ d.statement_no ?? d.statement_id }}</a-link>
        本期为负（之前生效的扣款多于成本），采购单已终止或结清、没有下一期可结转，确认后负数部分转为追偿应收，需要你支付。
        对账单重出时会按新金额重算：没收回的撤回，已收回的抵入新对账单。
      </a-alert>
      <a-alert v-if="isStmt && d.withdrawn_micros" type="success">
        对应的对账单已作废重出，这笔追偿里没收回的 <Money :value="d.withdrawn_micros" :tooltip="false" /> 已撤回、不再向你追偿；
        你已付的 <Money :value="d.recovered_micros - d.withdrawn_micros" :tooltip="false" /> 抵入了重出的新对账单。
      </a-alert>

      <!-- 金额与分摊 -->
      <div class="dd-cards">
        <div class="st-stat-card">
          <div class="st-stat-card__label">{{ isStmt ? '转为追偿' : '扣款金额' }}</div>
          <div class="st-stat-card__value"><Money :value="d.amount_micros" /></div>
          <div v-if="isRefund" class="st-stat-card__foot">逾期没退的未用预付</div>
          <div v-else-if="isStmt" class="st-stat-card__foot">对账单负数四舍五入到分</div>
          <div v-else class="st-stat-card__foot">
            按规则计算 <Money :value="d.calc_amount_micros" :tooltip="false" /><template v-if="d.amount_micros < d.calc_amount_micros">（平台按较低金额扣）</template>
          </div>
        </div>
        <template v-if="d.status === 'effective'">
          <div v-if="!isStmt" class="st-stat-card">
            <div class="st-stat-card__label">从预付余额扣</div>
            <div class="st-stat-card__value"><Money :value="d.from_prepay_micros" /></div>
            <div class="st-stat-card__foot">这部分要你多履约，或结清时多退还平台</div>
          </div>
          <div v-if="!isStmt" class="st-stat-card">
            <div class="st-stat-card__label">冲抵平台应付</div>
            <div class="st-stat-card__value"><Money :value="d.from_payable_micros" /></div>
            <div class="st-stat-card__foot">平台欠你的采购款相应减少</div>
          </div>
          <div class="st-stat-card">
            <div class="st-stat-card__label">待你支付（追偿应收）</div>
            <div class="st-stat-card__value"><Money :value="d.outstanding_micros" /></div>
            <div class="st-stat-card__foot">
              共记 <Money :value="d.to_receivable_micros" :tooltip="false" />，已收回 <Money :value="d.recovered_micros - (d.withdrawn_micros ?? 0)" :tooltip="false" /><template v-if="d.withdrawn_micros">，对账单重出撤回 <Money :value="d.withdrawn_micros" :tooltip="false" />（不再追偿）</template>
            </div>
          </div>
        </template>
      </div>
      <a-alert v-if="overdue" type="error" :show-icon="true">
        已过付款期限 {{ formatTime(d.pay_due_at) }}，还欠 <Money :value="d.outstanding_micros" :tooltip="false" />。
        平台每天从你的开放市场待结算收入（已暂挂的部分）和已结束采购单的保证金里自动抵扣一次，抵扣记录见下方「追偿记录」；
        结清前不能发起结算申请、不能把卖出收入转入余额。你也可以直接对公转账，平台财务登记后同样结清。
      </a-alert>
      <a-alert v-else-if="d.status === 'effective' && d.outstanding_micros > 0" type="warning" :show-icon="true">
        还有 <Money :value="d.outstanding_micros" :tooltip="false" /> 没收回<template v-if="d.pay_due_at">，请在 {{ formatTime(d.pay_due_at) }} 前付清</template>。
        没收回之前，你在开放市场的应结收入会按这个金额暂挂（在「卖出收入」里显示「平台采购追偿暂挂」），收回后自动解除；
        平台也可以用暂挂的收入或你的履约保证金直接抵扣。逾期未付的，平台会自动抵扣，并暂停你的结算申请和转入余额。
      </a-alert>

      <!-- 认定与计算 -->
      <div class="st-card">
        <div class="st-section-title">认定与计算</div>
        <a-descriptions :column="{ xs: 1, md: 2 }" size="medium" :label-style="{ width: '120px' }">
          <a-descriptions-item label="采购单"><a-link class="st-num" @click="router.push(`/sell/purchase-orders/${d.purchase_order_id}`)">{{ d.po_no }}</a-link></a-descriptions-item>
          <a-descriptions-item label="规则">
            {{ DEDUCTION_RULE_LABEL[d.rule] ?? d.rule }}
            <a-tag v-if="d.auto" size="small" class="st-tag st-tag--gray dd-tag">验真 / 抽检自动生成</a-tag>
          </a-descriptions-item>
          <a-descriptions-item label="认定时段"><span class="st-num">{{ formatTime(d.period_from) }} ~ {{ formatTime(d.period_to) }}</span></a-descriptions-item>
          <a-descriptions-item label="通知时间">{{ formatTime(d.created_at) }}</a-descriptions-item>
          <template v-if="basis">
            <a-descriptions-item label="计算基数">
              <Money :value="basis.base_cost_micros" />（时段内采购成本，{{ formatNumber(basis.base_records) }} 条用量）
            </a-descriptions-item>
            <a-descriptions-item label="扣款比例">{{ formatPpm(basis.ratio_ppm) }}</a-descriptions-item>
            <a-descriptions-item v-if="basis.inputs?.measured_availability_ppm !== undefined" label="实测可用率">
              {{ formatPpm(basis.inputs.measured_availability_ppm) }}<template v-if="basis.availability_steps !== undefined">（低于目标 {{ basis.availability_steps }} 档）</template>
            </a-descriptions-item>
            <template v-if="d.rule === 'response' && basis.inputs">
              <a-descriptions-item label="故障时刻">{{ formatTime(basis.inputs.incident_at) }}</a-descriptions-item>
              <a-descriptions-item label="响应时刻">{{ basis.inputs.responded_at ? formatTime(basis.inputs.responded_at) : '未响应' }}</a-descriptions-item>
              <a-descriptions-item label="给出方案">{{ basis.inputs.plan_at ? formatTime(basis.inputs.plan_at) : '未给出' }}</a-descriptions-item>
              <a-descriptions-item label="修复时刻">{{ basis.inputs.fixed_at ? formatTime(basis.inputs.fixed_at) : '未修复' }}</a-descriptions-item>
              <a-descriptions-item v-if="breached.length" label="超时项">{{ breached.join('、') }}</a-descriptions-item>
            </template>
          </template>
        </a-descriptions>
        <div v-if="basis?.explain" class="dd-block">
          <div class="dd-block__k">计算说明</div>
          <div class="dd-block__v">{{ basis.explain }}</div>
        </div>
        <div class="dd-block">
          <div class="dd-block__k">扣款原因</div>
          <div class="dd-block__v">{{ d.reason }}</div>
        </div>
        <div v-if="d.evidence?.text || evidenceFiles.length" class="dd-block">
          <div class="dd-block__k">平台证据</div>
          <div class="dd-block__v">
            <div v-if="d.evidence?.text">{{ d.evidence.text }}</div>
            <div v-if="evidenceFiles.length" class="dd-files">
              附件 {{ evidenceFiles.length }} 个：<span v-for="k in evidenceFiles" :key="k" class="dd-file st-num">{{ fileName(k) }}</span>
              <div class="dd-muted">附件原件请向平台运营索取。</div>
            </div>
          </div>
        </div>
      </div>

      <!-- 申辩与裁定 -->
      <div v-if="d.appeal_reason || d.decision_note || d.effective_at" class="st-card">
        <div class="st-section-title">申辩与裁定</div>
        <div v-if="d.appeal_reason" class="dd-block">
          <div class="dd-block__k">你的申辩</div>
          <div class="dd-block__v">
            <div class="dd-muted">{{ formatTime(d.appealed_at) }}</div>
            <div>{{ d.appeal_reason }}</div>
            <div v-if="d.appeal_files.length" class="dd-files">
              <template v-for="k in d.appeal_files" :key="k">
                <a v-if="fileUrl(k)" :href="fileUrl(k)!" target="_blank" rel="noopener" class="dd-file">{{ fileName(k) }}</a>
                <span v-else class="dd-file">{{ fileName(k) }}</span>
              </template>
            </div>
          </div>
        </div>
        <div v-if="d.decision_note" class="dd-block">
          <div class="dd-block__k">平台裁定</div>
          <div class="dd-block__v">
            <div class="dd-muted">{{ formatTime(d.decided_at) }}</div>
            <div>{{ d.decision_note }}</div>
          </div>
        </div>
        <div v-if="d.effective_at" class="dd-block">
          <div class="dd-block__k">生效</div>
          <div class="dd-block__v">{{ formatTime(d.effective_at) }}<span v-if="d.accepted" class="dd-muted">（你已确认）</span></div>
        </div>
      </div>

      <!-- 追偿记录 -->
      <div v-if="d.recovery?.length" class="st-card">
        <div class="st-section-title">追偿记录</div>
        <a-table :data="d.recovery" :pagination="false" row-key="created_at" size="small">
          <template #columns>
            <a-table-column title="时间" :width="180"><template #cell="{ record }">{{ formatTime(record.created_at) }}</template></a-table-column>
            <a-table-column title="类型" :width="220"><template #cell="{ record }">{{ RECOVERY_KIND_LABEL[record.kind as keyof typeof RECOVERY_KIND_LABEL] ?? record.kind }}</template></a-table-column>
            <a-table-column title="金额" align="right" :width="140">
              <template #cell="{ record }"><Money :value="record.kind === 'receivable' ? record.amount_micros : -Math.abs(record.amount_micros)" signed /></template>
            </a-table-column>
            <a-table-column title="说明"><template #cell="{ record }">{{ record.note ?? '' }}</template></a-table-column>
          </template>
        </a-table>
        <div class="dd-note">正数是记给你的追偿应收，负数是已经收回的部分。</div>
      </div>
    </template>

    <!-- 申辩弹窗 -->
    <a-modal
      v-model:visible="appeal.visible"
      title="申辩"
      :width="560"
      :mask-closable="false"
      :ok-loading="appeal.saving"
      ok-text="提交申辩"
      unmount-on-close
      @before-ok="(done: (v: boolean) => void) => { submitAppeal().finally(() => done(false)) }"
    >
      <p class="dd-p">写清楚你不认同的地方（时段、计量、故障原因等），可以附截图、工单、监控记录。提交后只能等平台裁定，不能再改。</p>
      <a-form :model="appeal" layout="vertical">
        <a-form-item label="申辩理由" required :validate-status="appeal.tried && appealError ? 'error' : undefined" :help="appeal.tried && appealError ? appealError : undefined">
          <a-textarea v-model="appeal.reason" :max-length="2000" show-word-limit :auto-size="{ minRows: 4, maxRows: 10 }" />
        </a-form-item>
        <a-form-item label="附件（选填）">
          <EvidenceUpload v-model="appeal.files" :max="10" :disabled="appeal.saving" />
        </a-form-item>
      </a-form>
    </a-modal>
  </div>
</template>

<style scoped>
.dd-cards { display: grid; grid-template-columns: repeat(auto-fit, minmax(200px, 1fr)); gap: 16px; }
.dd-cards .st-stat-card { height: auto; min-height: 104px; }
.dd-tag { margin-left: 6px; }
.dd-muted { color: var(--st-text-3); font-size: 12px; }
.dd-note { margin-top: 10px; font-size: 12px; color: var(--st-text-3); }
.dd-block { margin-top: 12px; display: flex; gap: 12px; font-size: 13px; line-height: 22px; }
.dd-block__k { flex: none; width: 120px; color: var(--st-text-3); }
.dd-block__v { color: var(--st-text-1); white-space: pre-wrap; min-width: 0; }
.dd-files { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 4px; align-items: center; }
.dd-file { font-size: 12px; background: var(--st-info-light); padding: 0 6px; border-radius: 3px; }
.dd-p { margin: 0 0 12px; color: var(--st-text-2); font-size: 13px; line-height: 22px; }
@media (max-width: 640px) {
  .dd-block { flex-direction: column; gap: 2px; }
  .dd-block__k { width: auto; }
}
</style>
