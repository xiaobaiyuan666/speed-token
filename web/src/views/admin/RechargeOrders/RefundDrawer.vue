<script setup lang="ts">
/**
 * 退款详情抽屉：申请时刻与重算时刻余额、扣回赠送、近 30 天退款次数、未结争议与欠费（有则不能通过）。
 * 通过后原路退回；渠道退款失败的回到「待审核」并标红，用「重试」。
 * 打开时读详情接口，显示过程时间线（充值到账、申请、重算、审核、渠道结果、到账）与等待期间落账的消费；
 * 近 30 天退款次数超过系统设置 refund_frequent_30d（默认 3）标橙。
 */
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import CopyText from '@/components/CopyText.vue'
import {
  approveRechargeRefund,
  getAdminRechargeRefund,
  rejectRechargeRefund,
  retryRechargeRefund,
  type AdminRechargeRefund,
  type AdminRechargeRefundDetail,
} from '@/api/admin/recharge'
import { formatMoney, formatTime } from '@/utils/format'
import { PAY_CHANNEL, REFUND_STATUS, toastErr } from '../admin2/helpers'
import LabelTag from '../admin2/LabelTag.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import { eventTone, frequentRefund, waitWindowLabel } from './refund-detail'

const props = defineProps<{ visible: boolean; refund: AdminRechargeRefund | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; changed: [AdminRechargeRefund] }>()

const busy = ref<'' | 'approve' | 'retry'>('')
const rejectVisible = ref(false)

// ---- 详情（时间线、等待期消费）：打开或单据变化时读一次；读失败不挡审核，只在时间线处提示 ----
const detail = ref<AdminRechargeRefundDetail | null>(null)
const detailLoading = ref(false)
const detailError = ref(false)
async function loadDetail() {
  const f = props.refund
  if (!f) return
  detailLoading.value = true
  detailError.value = false
  try {
    const d = await getAdminRechargeRefund(f.id, { silent: true })
    if (props.refund?.id === d.id) detail.value = d
  } catch {
    detailError.value = true
  } finally {
    detailLoading.value = false
  }
}
watch(
  () => [props.visible, props.refund?.id, props.refund?.status] as const,
  ([v]) => {
    if (!v) return
    if (detail.value && detail.value.id !== props.refund?.id) detail.value = null
    loadDetail()
  },
  { immediate: true },
)
const DOT: Record<string, string> = { blue: 'var(--st-primary)', green: 'var(--st-success)', red: 'var(--st-danger)', orange: 'var(--st-warning)', gray: 'var(--st-text-3)' }
const frequent = computed(() => frequentRefund(props.refund?.refunds_30d, props.refund?.refunds_30d_threshold))

const blockers = computed(() => {
  const f = props.refund
  if (!f) return []
  const out: string[] = []
  // 有未结争议不再一律不能通过；重算时已先扣掉争议中金额，后端通过前再核一次退款后余额留不留得出
  if ((f.debt_micros ?? 0) > 0) out.push('该用户有欠费')
  // 只有重算之后新增的争议留不出时才拦（后端同一个核对，提前写明，免得点了才报错）
  if (f.approve_blocked) out.push(f.approve_blocked.replace(/，等争议结束再处理$/, ''))
  return out
})
const canApprove = computed(() => props.refund?.status === 'reviewing' && !props.refund.channel_failed && blockers.value.length === 0)
const canRetry = computed(() => !!props.refund && (props.refund.status === 'processing' || (props.refund.status === 'reviewing' && props.refund.channel_failed)))

async function approve() {
  if (!props.refund) return
  busy.value = 'approve'
  try {
    const f = await approveRechargeRefund(props.refund.id, { silent: true })
    Message.success('已通过，正在原路退回')
    emit('changed', f)
  } catch (e) {
    toastErr(e)
  } finally {
    busy.value = ''
  }
}
async function retry() {
  if (!props.refund) return
  busy.value = 'retry'
  try {
    const f = await retryRechargeRefund(props.refund.id, { silent: true })
    Message.success('已重新发起渠道退款')
    emit('changed', f)
  } catch (e) {
    toastErr(e)
  } finally {
    busy.value = ''
  }
}
async function reject(reason: string) {
  if (!props.refund) return
  try {
    const f = await rejectRechargeRefund(props.refund.id, { reason }, { silent: true })
    Message.success('已驳回退款申请')
    emit('changed', f)
  } catch (e) {
    toastErr(e)
    throw e
  }
}
</script>

<template>
  <a-drawer :visible="visible" width="min(760px, 100vw)" :footer="false" unmount-on-close @cancel="emit('update:visible', false)">
    <template #title>退款详情 <span v-if="refund" class="st-num rd-no">{{ refund.refund_no }}</span></template>
    <template v-if="refund">
      <div class="rd-status">
        <LabelTag :map="REFUND_STATUS" :value="refund.status" />
        <a-tag v-if="refund.channel_failed" size="small" class="st-tag st-tag--red">渠道退款失败</a-tag>
        <a-tag v-if="refund.focus_review" size="small" class="st-tag st-tag--orange">重点审核</a-tag>
      </div>
      <a-alert v-if="blockers.length" type="error" class="rd-alert">{{ blockers.join('；') }}，不能通过。</a-alert>
      <a-alert v-if="refund.focus_reason" type="warning" class="rd-alert">{{ refund.focus_reason }}</a-alert>
      <a-alert v-if="refund.auto_rule" type="info" class="rd-alert">{{ refund.auto_rule_label || '系统自动处理' }}</a-alert>
      <a-alert v-if="refund.status === 'reviewing' && refund.manual_reason && !refund.channel_failed" type="normal" class="rd-alert">转人工审核原因：{{ refund.manual_reason }}</a-alert>
      <a-alert v-if="refund.channel_failed" :type="refund.retryable === false ? 'error' : 'warning'" class="rd-alert">
        渠道退款失败（{{ refund.channel_error }}）<template v-if="refund.next_retry_at">：系统将在 {{ formatTime(refund.next_retry_at) }} 自动重试（已自动重试 {{ refund.retry_count ?? 0 }} 次，最多 3 次）。</template>
        <div v-if="refund.suggestion">建议：{{ refund.suggestion }}</div>
      </a-alert>
      <a-alert v-if="refund.status === 'settling'" type="info" class="rd-alert">
        等待在途结算，约 {{ formatTime(refund.settle_wait_until, 'MM-DD HH:mm') }} 后系统重算可退金额，届时可审。
      </a-alert>

      <a-descriptions :column="2" size="small" bordered>
        <a-descriptions-item label="原订单号"><CopyText :text="refund.order_no" /></a-descriptions-item>
        <a-descriptions-item label="用户">
          <div v-if="refund.enterprise_name || refund.user_phone_masked">{{ refund.enterprise_name || refund.user_phone_masked }}</div>
          <CopyText :text="refund.user_id" />
        </a-descriptions-item>
        <a-descriptions-item label="订单金额"><Money :value="refund.order_amount_micros" /></a-descriptions-item>
        <a-descriptions-item label="支付方式">{{ refund.order_channel ? PAY_CHANNEL[refund.order_channel] : '—' }}</a-descriptions-item>
        <a-descriptions-item label="申请金额"><Money :value="refund.requested_micros" /></a-descriptions-item>
        <a-descriptions-item label="可退金额（重算）"><Money :value="refund.refundable_micros" /></a-descriptions-item>
        <a-descriptions-item label="扣回赠送"><Money :value="refund.gift_clawback_micros" /></a-descriptions-item>
        <a-descriptions-item label="已扣回赠送"><Money :value="refund.gift_clawed_micros" /></a-descriptions-item>
        <a-descriptions-item label="申请时刻余额"><Money :value="refund.cash_at_request_micros" /></a-descriptions-item>
        <a-descriptions-item label="重算时刻余额"><Money :value="refund.cash_at_settle_micros" /></a-descriptions-item>
        <a-descriptions-item label="近 30 天退款">
          <span :class="frequent ? 'rd-orange' : ''">{{ refund.refunds_30d ?? '—' }} 次</span>
          <span v-if="frequent" class="rd-sub">（超过 {{ refund.refunds_30d_threshold ?? 3 }} 次）</span>
        </a-descriptions-item>
        <a-descriptions-item label="未结争议 / 欠费">
          <template v-if="refund.has_open_dispute">
            争议中 <Money :value="refund.disputed_micros ?? null" />（重算时已扣除 <Money :value="refund.disputed_at_settle_micros ?? 0" />）
          </template><template v-else>无</template>
          / <Money :value="refund.debt_micros" />
        </a-descriptions-item>
        <a-descriptions-item v-if="refund.batch_no" label="退回全部批次"><span class="st-num">{{ refund.batch_no }}</span></a-descriptions-item>
        <a-descriptions-item label="等待结算期间">
          <template v-if="refund.keys_paused === false">
            <a-tag size="small" color="arcoblue">系统自动</a-tag>
            API Key 保持可用（已冻结 {{ formatMoney(refund.held_micros ?? 0) }}）
          </template>
          <template v-else>暂停全部 Key</template>
        </a-descriptions-item>
        <a-descriptions-item label="申请时间">{{ formatTime(refund.created_at) }}</a-descriptions-item>
        <a-descriptions-item label="重算时间">{{ formatTime(refund.settled_at) }}</a-descriptions-item>
        <a-descriptions-item label="渠道退款单号"><span class="st-num">{{ refund.channel_refund_no || '—' }}</span></a-descriptions-item>
        <a-descriptions-item label="处理时间">{{ formatTime(refund.decided_at) }}</a-descriptions-item>
        <a-descriptions-item v-if="refund.reject_reason" label="驳回 / 取消原因" :span="2">{{ refund.reject_reason }}</a-descriptions-item>
      </a-descriptions>
      <p class="rd-note">可退金额只算充值所得，不含由卖出收入转入的余额。</p>

      <div class="st-section-title rd-sec">等待期间落账的消费</div>
      <div v-if="detail" class="rd-consumed">
        <Money :value="detail.consumed_during_wait_micros" /> · {{ detail.consumed_during_wait_count }} 笔
        <span class="rd-sub">（{{ waitWindowLabel(detail.status, detail.settled_at) }}，截至 {{ formatTime(detail.consumed_window_end) }}）</span>
      </div>
      <div v-else class="rd-sub">{{ detailLoading ? '加载中…' : detailError ? '加载失败' : '—' }}</div>

      <div class="st-section-title rd-sec">
        处理过程
        <a-button v-if="detailError" size="mini" @click="loadDetail">重试</a-button>
      </div>
      <a-spin :loading="detailLoading && !detail" class="rd-spin">
        <a-timeline v-if="detail && detail.events.length" class="rd-timeline">
          <a-timeline-item v-for="(e, i) in detail.events" :key="i" :dot-color="DOT[eventTone(e.kind)]">
            <div class="rd-ev">
              <span>{{ e.label }}</span>
              <a-tag v-if="e.auto" size="small" color="arcoblue">系统自动</a-tag>
            </div>
            <div class="rd-sub">{{ formatTime(e.at) }} · {{ e.actor }}<template v-if="e.detail"> · {{ e.detail }}</template></div>
          </a-timeline-item>
        </a-timeline>
        <div v-else-if="detail" class="rd-sub">暂无记录</div>
        <div v-else-if="detailError" class="rd-sub">时间线加载失败，不影响审核操作</div>
      </a-spin>

      <div class="rd-actions">
        <a-button v-if="refund.status === 'reviewing' && !refund.channel_failed" status="danger" @click="rejectVisible = true">驳回</a-button>
        <a-popconfirm v-if="canRetry" content="确认重新发起退款？不会重复退款。" @ok="retry">
          <a-button type="primary" :loading="busy === 'retry'">重试</a-button>
        </a-popconfirm>
        <a-popconfirm v-if="refund.status === 'reviewing' && !refund.channel_failed" content="确认通过？将按可退金额原路退回，并扣回对应赠送余额。" @ok="approve">
          <a-button type="primary" :disabled="!canApprove" :loading="busy === 'approve'">通过</a-button>
        </a-popconfirm>
      </div>
    </template>
    <ReasonModal v-model:visible="rejectVisible" title="驳回退款" label="驳回原因" tip="驳回后用户会收到站内信，余额不变。" :submit="reject" danger ok-text="驳回" />
  </a-drawer>
</template>

<style scoped>
.rd-no { margin-left: 8px; font-size: 13px; color: var(--st-text-2); }
.rd-status { display: flex; gap: 8px; margin-bottom: 12px; }
.rd-alert { margin-bottom: 12px; }
.rd-note { font-size: 12px; color: var(--st-text-3); margin: 8px 0 0; }
.rd-sec { display: flex; align-items: center; gap: 8px; margin: 16px 0 8px; }
.rd-sub { font-size: 12px; color: var(--st-text-3); }
.rd-orange { color: var(--st-warning); font-weight: 600; }
.rd-consumed { font-size: 13px; }
.rd-spin { display: block; }
.rd-ev { display: flex; align-items: center; gap: 6px; font-size: 13px; }
.rd-timeline { margin-top: 4px; }
.rd-actions { display: flex; justify-content: flex-end; gap: 8px; margin-top: 20px; }
</style>
