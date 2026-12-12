<script setup lang="ts">
/**
 * 订单详情抽屉：本地订单全部字段、对公入账待复核参数与复核操作、额度同步状态。
 * 「转人工」（任何状态都可登记，说明必填，不改订单状态）与「转人工已处理」（处理结果必填）。
 * 单管理员模式下没有「交给别人」，改称「标记跟进 / 跟进完成」，只作订单上的「跟进中」标记，不进待办。
 */
import { computed, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import CopyText from '@/components/CopyText.vue'
import { closeRechargeHandoff, handoffRechargeOrder, reviewConfirmOffline, type AdminRechargeOrder } from '@/api/admin/recharge'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import { fourEyesText, PAY_CHANNEL, REFUND_STATUS, toastErr, up } from '../admin2/helpers'
import FileLink from '../admin2/FileLink.vue'
import LabelTag from '../admin2/LabelTag.vue'
import ReasonModal from '@/components/ReasonModal.vue'

const props = defineProps<{ visible: boolean; order: AdminRechargeOrder | null }>()
const emit = defineEmits<{
  'update:visible': [boolean]
  changed: [AdminRechargeOrder]
  repair: [AdminRechargeOrder]
  confirm: [AdminRechargeOrder]
  reject: [AdminRechargeOrder]
}>()

const session = useAdminSessionStore()
/** 经办人是我、且四眼规则生效（单管理员模式下可以自己复核） */
const isSelfSubmitted = computed(() => session.blockedBySelf(props.order?.confirmed_by))
const canReview = computed(() => session.hasRole(['finance']))
const approving = ref(false)
const rejectVisible = ref(false)
const handoffVisible = ref(false)
const handoffCloseVisible = ref(false)

async function doHandoff(note: string) {
  if (!props.order) return
  try {
    const o = await handoffRechargeOrder(props.order.order_no, { note }, { silent: true })
    Message.success(fourEyesText('已转人工，进入财务待办「充值单转人工」；订单状态不变', '已标记跟进中；订单状态不变'))
    emit('changed', o)
  } catch (e) {
    toastErr(e)
    throw e
  }
}
async function doCloseHandoff(note: string) {
  if (!props.order) return
  try {
    const o = await closeRechargeHandoff(props.order.order_no, { note }, { silent: true })
    Message.success(fourEyesText('已记录处理结果，待办已关闭', '已记录处理结果，跟进完成'))
    emit('changed', o)
  } catch (e) {
    toastErr(e)
    throw e
  }
}

async function approve() {
  if (!props.order) return
  approving.value = true
  try {
    const o = await reviewConfirmOffline(props.order.order_no, { decision: 'approve' }, { silent: true })
    Message.success('复核通过，已按实际到账金额入账')
    emit('changed', o)
  } catch (e) {
    toastErr(e)
  } finally {
    approving.value = false
  }
}

async function rejectReview(note: string) {
  if (!props.order) return
  try {
    const o = await reviewConfirmOffline(props.order.order_no, { decision: 'reject', note }, { silent: true })
    Message.success('已驳回复核，订单回到「对公待入账」')
    emit('changed', o)
  } catch (e) {
    toastErr(e)
    throw e
  }
}
</script>

<template>
  <a-drawer :visible="visible" width="min(560px, 100vw)" :footer="false" unmount-on-close @cancel="emit('update:visible', false)">
    <template #title>
      订单详情 <span v-if="order" class="st-num od-no">{{ order.order_no }}</span>
    </template>
    <template v-if="order">
      <div class="od-status">
        <StatusTag kind="rechargeAdmin" :value="up(order.status)" />
        <a-tag v-if="order.confirm_pending" size="small" class="st-tag st-tag--orange">对公入账待复核</a-tag>
        <a-tag v-if="order.handoff" size="small" class="st-tag st-tag--orange">{{ fourEyesText('转人工', '跟进中') }}</a-tag>
        <a-tag v-if="order.status === 'paid' || order.status === 'part_refunded'" size="small" class="st-tag" :class="order.engine_budget_synced ? 'st-tag--green' : 'st-tag--orange'">
          {{ order.engine_budget_synced ? '额度已生效' : '额度生效中' }}
        </a-tag>
      </div>

      <a-alert v-if="order.handoff" type="warning" class="od-alert">
        {{ order.handoff.created_by }} 于 {{ formatTime(order.handoff.created_at) }} {{ fourEyesText('转人工', '标记跟进') }}：{{ order.handoff.note }}
        <div class="od-sub">{{ fourEyesText('已转人工处理，订单状态未变更。', '跟进中，订单状态未变更。') }}</div>
      </a-alert>
      <div class="st-section-title">订单</div>
      <a-descriptions :column="2" size="small" bordered>
        <a-descriptions-item label="用户">
          <div>{{ order.enterprise_name || order.user_phone_masked }}</div>
          <CopyText :text="order.user_id" />
        </a-descriptions-item>
        <a-descriptions-item label="手机号">{{ order.user_phone_masked }}</a-descriptions-item>
        <a-descriptions-item label="申报金额"><Money :value="order.amount_micros" /></a-descriptions-item>
        <a-descriptions-item label="渠道实收"><Money :value="order.paid_amount_micros" /></a-descriptions-item>
        <a-descriptions-item label="赠送"><Money :value="order.gift_amount_micros" /></a-descriptions-item>
        <a-descriptions-item label="已退款"><Money :value="order.refunded_micros" /></a-descriptions-item>
        <a-descriptions-item label="支付方式">{{ PAY_CHANNEL[order.channel] ?? order.channel }}</a-descriptions-item>
        <a-descriptions-item label="入口">{{ order.entry === 'quick_buy' ? '模型页接入面板' : '钱包' }}</a-descriptions-item>
        <a-descriptions-item label="渠道流水号" :span="2"><span class="st-num">{{ order.channel_trade_no || '—' }}</span></a-descriptions-item>
        <a-descriptions-item label="创建时间">{{ formatTime(order.created_at) }}</a-descriptions-item>
        <a-descriptions-item label="支付时间">{{ formatTime(order.paid_at) }}</a-descriptions-item>
        <a-descriptions-item v-if="order.close_reason" label="关闭原因" :span="2">{{ order.close_reason }}</a-descriptions-item>
        <a-descriptions-item v-if="order.abnormal_reason" label="异常原因" :span="2">{{ order.abnormal_reason }}</a-descriptions-item>
        <a-descriptions-item v-if="order.repair_note" label="补单说明" :span="2">{{ order.repair_note }}</a-descriptions-item>
        <a-descriptions-item label="查单次数">{{ order.query_count }}（最近 {{ formatTime(order.last_query_at) }}）</a-descriptions-item>
      </a-descriptions>

      <template v-if="order.channel === 'offline'">
        <div class="st-section-title">对公转账</div>
        <a-descriptions :column="2" size="small" bordered>
          <a-descriptions-item label="备注码"><span class="st-num">{{ order.transfer_remark || '—' }}</span></a-descriptions-item>
          <a-descriptions-item label="转账凭证"><FileLink :file-key="order.voucher_key" :file-keys="order.voucher_keys" text="查看凭证" /></a-descriptions-item>
          <a-descriptions-item label="凭证提交">{{ formatTime(order.voucher_submitted_at) }}</a-descriptions-item>
          <a-descriptions-item v-if="session.singleAdmin || (order.confirm_reviewed_by && order.confirm_reviewed_by === order.confirmed_by)" label="处理人">{{ order.confirm_reviewed_by || order.confirmed_by || '—' }}</a-descriptions-item>
          <a-descriptions-item v-else label="经办 / 复核">{{ order.confirmed_by || '—' }} / {{ order.confirm_reviewed_by || '—' }}</a-descriptions-item>
        </a-descriptions>
        <template v-if="order.confirm_payload">
          <div class="st-section-title">待复核的入账参数</div>
          <a-descriptions :column="2" size="small" bordered>
            <a-descriptions-item label="银行流水号"><span class="st-num">{{ order.confirm_payload.bank_trade_no }}</span></a-descriptions-item>
            <a-descriptions-item label="实际到账">
              <Money :value="order.confirm_payload.amount_micros" />
              <span v-if="order.confirm_payload.amount_micros !== order.amount_micros" class="od-diff">与申报不一致</span>
            </a-descriptions-item>
            <a-descriptions-item label="付款户名">{{ order.confirm_payload.payer_name }}</a-descriptions-item>
            <a-descriptions-item label="到账日期">{{ order.confirm_payload.arrived_on }}</a-descriptions-item>
            <a-descriptions-item v-if="order.confirm_payload.note" label="说明" :span="2">{{ order.confirm_payload.note }}</a-descriptions-item>
          </a-descriptions>
        </template>
      </template>

      <template v-if="order.active_refund">
        <div class="st-section-title">进行中的退款</div>
        <a-descriptions :column="2" size="small" bordered>
          <a-descriptions-item label="退款单号"><span class="st-num">{{ order.active_refund.refund_no }}</span></a-descriptions-item>
          <a-descriptions-item label="状态"><LabelTag :map="REFUND_STATUS" :value="order.active_refund.status" /></a-descriptions-item>
          <a-descriptions-item label="申请金额"><Money :value="order.active_refund.requested_micros" /></a-descriptions-item>
          <a-descriptions-item label="可退金额"><Money :value="order.active_refund.refundable_micros" /></a-descriptions-item>
        </a-descriptions>
      </template>

      <div class="od-actions">
        <a-button v-if="order.handoff" @click="handoffCloseVisible = true">{{ fourEyesText('转人工已处理', '跟进完成') }}</a-button>
        <a-button v-else @click="handoffVisible = true">{{ fourEyesText('转人工', '标记跟进') }}</a-button>
        <template v-if="order.confirm_pending && canReview">
          <a-tooltip v-if="isSelfSubmitted" :content="fourEyesText('发起人不能复核自己的单，请另一名财务或超管复核', '复核通过后入账')">
            <a-button disabled>复核通过并入账</a-button>
          </a-tooltip>
          <template v-else>
            <a-button @click="rejectVisible = true">驳回复核</a-button>
            <a-popconfirm content="确认按实际到账金额入账？用户将收到入账通知。" @ok="approve">
              <a-button type="primary" :loading="approving">复核通过并入账</a-button>
            </a-popconfirm>
          </template>
        </template>
        <template v-else-if="order.channel === 'offline' && order.status === 'pending'">
          <a-button status="danger" @click="emit('reject', order)">驳回</a-button>
          <a-button type="primary" @click="emit('confirm', order)">确认入账</a-button>
        </template>
        <a-tooltip
          v-else-if="order.channel === 'offline' && order.status === 'closed' && order.close_reason === 'offline_expired' && !order.channel_trade_no && !order.paid_at"
          content="订单关闭后到账，核对网银到账后可补单（须填写说明）"
        >
          <a-button type="primary" @click="emit('confirm', order)">关单后到账补单</a-button>
        </a-tooltip>
        <a-button v-if="order.status === 'abnormal'" type="primary" @click="emit('repair', order)">补单</a-button>
        <a-button v-else-if="order.channel !== 'offline' && (order.status === 'pending' || order.status === 'closed')" @click="emit('repair', order)">渠道查单</a-button>
      </div>
    </template>
    <ReasonModal
      v-model:visible="handoffVisible"
      :title="fourEyesText('转人工', '标记跟进')"
      label="说明"
      placeholder="处理说明"
      :tip="fourEyesText('登记说明后进入待办，订单状态不变。', '登记说明后订单标为「跟进中」，订单状态不变。')"
      :submit="doHandoff"
      :ok-text="fourEyesText('转人工', '标记跟进')"
    />
    <ReasonModal
      v-model:visible="handoffCloseVisible"
      :title="fourEyesText('转人工已处理', '跟进完成')"
      label="处理结果"
      placeholder="如：已联系渠道确认未收款，告知用户重新支付"
      :tip="fourEyesText('填写处理结论，关闭后从待办移除。', '填写处理结论，关闭后去掉「跟进中」标记。')"
      :submit="doCloseHandoff"
      ok-text="已处理"
    />
    <ReasonModal v-model:visible="rejectVisible" title="驳回复核" label="驳回意见" tip="驳回后清空本次入账参数，订单回到「对公待入账」，由经办重新核对。" :submit="rejectReview" danger ok-text="驳回" />
  </a-drawer>
</template>

<style scoped>
.od-no { margin-left: 8px; font-size: 13px; color: var(--st-text-2); }
.od-status { display: flex; gap: 8px; margin-bottom: 12px; flex-wrap: wrap; }
.od-alert { margin-bottom: 12px; }
.od-sub { font-size: 12px; color: var(--st-text-3); margin-top: 4px; }
.od-diff { margin-left: 6px; color: var(--st-danger); font-size: 12px; }
.od-actions { display: flex; justify-content: flex-end; gap: 8px; margin-top: 20px; flex-wrap: wrap; }
:deep(.st-section-title) { margin-top: 16px; }
</style>
