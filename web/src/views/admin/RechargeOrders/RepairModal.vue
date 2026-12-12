<script setup lang="ts">
/**
 * 补单弹窗：左侧本地订单，右侧向支付渠道实时查单的结果；两边一致才能「确认补单」，补单按渠道流水号幂等。
 * 渠道确认收到这笔钱后可以「原路退回」= 系统调渠道退款（开发环境模拟成功），结果回写；渠道失败转「退回失败」可重试，
 * 渠道没接退款或一直失败时，在商户后台退回后点「已在商户后台退回」登记。说明给常用选项，选完自动填。
 * 查不清的点「转人工」——用同一个说明框登记交人工跟进，不改订单状态，进财务待办「充值单转人工」；
 * 之后补单入账或原路退回时系统自动关掉这条转人工。单管理员模式下改称「标记跟进」，不进待办。
 */
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import { handoffRechargeOrder, repairRechargeOrder, type AdminRechargeOrder, type ChannelQueryResult } from '@/api/admin/recharge'
import { formatTime } from '@/utils/format'
import { errMsg, fourEyesText, PAY_CHANNEL, toastErr, up } from '../admin2/helpers'
import { repairActions } from './repair-actions'

const props = defineProps<{ visible: boolean; order: AdminRechargeOrder | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; done: [AdminRechargeOrder] }>()

const querying = ref(false)
const queryError = ref('')
const result = ref<ChannelQueryResult | null>(null)
const local = ref<AdminRechargeOrder | null>(null)
const note = ref('')
const noteError = ref('')
const submitting = ref<'' | 'credit' | 'return' | 'return_manual' | 'handoff'>('')
const channelRefundNo = ref('')
/** 常用说明：按异常原因给，选完自动填 */
const NOTE_PRESETS: { label: string; text: string; for: 'credit' | 'return' }[] = [
  { label: '关单后到账补单', text: '订单关闭后才收到付款，渠道查单金额与订单一致，按渠道实收补单入账。', for: 'credit' },
  { label: '金额不符原路退', text: '渠道实收与订单金额不一致，不补单，按渠道实收原路全额退回付款账户。', for: 'return' },
  { label: '超限原路退', text: '入账复核超过充值限额（首充 / 未实名 / 余额上限），不入账，按渠道实收原路全额退回。', for: 'return' },
]

/** 转人工：说明必填，不改订单状态 */
async function handoff() {
  if (!local.value) return
  if (!note.value.trim()) {
    noteError.value = fourEyesText('请写明查到了什么、卡在哪里，再转人工', '请写明查到了什么、卡在哪里，再标记跟进')
    return
  }
  submitting.value = 'handoff'
  try {
    const o = await handoffRechargeOrder(local.value.order_no, { note: note.value.trim() }, { silent: true })
    Message.success(fourEyesText('已转人工，进入财务待办「充值单转人工」；订单状态不变', '已标记跟进中；订单状态不变'))
    local.value = o
    emit('done', o)
    emit('update:visible', false)
  } catch (e) {
    toastErr(e)
  } finally {
    submitting.value = ''
  }
}
const latestReturn = computed(() => (local.value?.returns ?? []).find((r) => r.kind === 'abnormal') ?? null)
const returnBusy = computed(() => latestReturn.value?.status === 'processing')
const returnFailed = computed(() => latestReturn.value?.status === 'failed')

const localPaid = computed(() => local.value?.paid_amount_micros ?? local.value?.amount_micros ?? 0)
const consistent = computed(() => {
  const r = result.value
  if (!r || !local.value) return false
  return r.paid && r.amount_micros === localPaid.value
})
const isAbnormal = computed(() => local.value?.status === 'abnormal')
/** 渠道确认收到了这笔钱（关单后到账、金额不符、超限三类都是）：才能原路退回 */
const channelPaid = computed(() => !!result.value?.paid)
/** 按异常原因给的建议：关单后到账建议补单，金额不符、超限建议原路退回 */
const suggestReturn = computed(() => local.value?.abnormal_reason !== 'paid_after_close')
/** 已发起过原路退回（退回中、退回失败）：不能再补入账，否则可能既入账又退回 */
const returnStarted = computed(() => returnBusy.value || returnFailed.value)
const acts = computed(() =>
  repairActions({
    querying: querying.value,
    channelPaid: channelPaid.value,
    consistent: consistent.value,
    returnStatus: latestReturn.value?.status ?? null,
    offline: local.value?.channel === 'offline',
  }),
)

watch(
  () => props.visible,
  (v) => {
    if (!v || !props.order) return
    local.value = props.order
    result.value = null
    note.value = ''
    noteError.value = ''
    channelRefundNo.value = ''
    const reason = props.order.abnormal_reason
    if (reason === 'paid_after_close') note.value = NOTE_PRESETS[0].text
    else if (reason === 'amount_mismatch') note.value = NOTE_PRESETS[1].text
    else if (reason && reason.endsWith('_exceeded')) note.value = NOTE_PRESETS[2].text
    if (props.order.channel !== 'offline') query()
  },
)

async function query() {
  if (!local.value) return
  querying.value = true
  queryError.value = ''
  try {
    const r = await repairRechargeOrder(local.value.order_no, { action: 'query' }, { silent: true })
    result.value = r.channel_query
    local.value = r.order
  } catch (e) {
    queryError.value = errMsg(e)
  } finally {
    querying.value = false
  }
}

async function submit(action: 'credit' | 'return' | 'return_manual') {
  if (!local.value) return
  if (!note.value.trim()) {
    noteError.value = action === 'credit' ? '请填写补单说明' : '请填写原路退回的说明（可点上面的常用说明）'
    return
  }
  submitting.value = action
  try {
    const body: { action: typeof action; note: string; channel_refund_no?: string } = { action, note: note.value.trim() }
    if (action === 'return_manual' && channelRefundNo.value.trim()) body.channel_refund_no = channelRefundNo.value.trim()
    const r = await repairRechargeOrder(local.value.order_no, body, { silent: true, idempotencyKey: true })
    const rt = (r.order.returns ?? []).find((x) => x.kind === 'abnormal')
    if (action === 'credit') Message.success('已补单入账')
    else if (action === 'return_manual') Message.success('已登记：在商户后台退回')
    else if (rt?.status === 'done') Message.success('已原路退回，渠道已受理')
    else if (rt?.status === 'processing') Message.info('已提交渠道退款，结果稍后回写')
    else Message.warning(`渠道退款失败（${rt?.channel_error ?? '原因未知'}），可以重试，或在商户后台退回后登记`)
    emit('done', r.order)
    if (action !== 'return' || rt?.status !== 'failed') emit('update:visible', false)
    else local.value = r.order
  } catch (e) {
    toastErr(e)
  } finally {
    submitting.value = ''
  }
}
</script>

<template>
  <a-modal :mask-closable="false" :visible="visible" title="补单" :width="760" :footer="false" unmount-on-close @cancel="emit('update:visible', false)">
    <div v-if="local" class="rp-grid">
      <div class="rp-col">
        <div class="st-section-title">平台订单</div>
        <a-descriptions :column="1" size="small" bordered>
          <a-descriptions-item label="订单号"><span class="st-num">{{ local.order_no }}</span></a-descriptions-item>
          <a-descriptions-item label="状态"><StatusTag kind="rechargeAdmin" :value="up(local.status)" /></a-descriptions-item>
          <a-descriptions-item label="支付方式">{{ PAY_CHANNEL[local.channel] ?? local.channel }}</a-descriptions-item>
          <a-descriptions-item label="申报金额"><Money :value="local.amount_micros" /></a-descriptions-item>
          <a-descriptions-item label="渠道实收"><Money :value="local.paid_amount_micros" /></a-descriptions-item>
          <a-descriptions-item label="渠道流水号"><span class="st-num">{{ local.channel_trade_no || '—' }}</span></a-descriptions-item>
          <a-descriptions-item label="支付时间">{{ formatTime(local.paid_at) }}</a-descriptions-item>
          <a-descriptions-item label="异常原因">{{ local.abnormal_reason || '—' }}</a-descriptions-item>
        </a-descriptions>
      </div>
      <div class="rp-col">
        <div class="st-section-title rp-head">
          渠道实时查单
          <a-button size="mini" :loading="querying" :disabled="local.channel === 'offline'" @click="query">重新查单</a-button>
        </div>
        <a-spin :loading="querying" class="rp-spin">
          <a-alert v-if="local.channel === 'offline'" type="info">对公转账订单不能向渠道查单，请到「对公待入账」核对银行流水。</a-alert>
          <a-alert v-else-if="queryError" type="error">{{ queryError }}</a-alert>
          <a-descriptions v-else-if="result" :column="1" size="small" bordered>
            <a-descriptions-item label="支付状态">
              <a-tag size="small" class="st-tag" :class="result.paid ? 'st-tag--green' : 'st-tag--gray'">{{ result.paid ? '已支付' : '未支付' }}</a-tag>
            </a-descriptions-item>
            <a-descriptions-item label="金额">
              <Money :value="result.amount_micros" />
              <span v-if="result.amount_micros !== localPaid" class="rp-diff">与平台记录不一致</span>
            </a-descriptions-item>
            <a-descriptions-item label="渠道流水号"><span class="st-num">{{ result.channel_trade_no || '—' }}</span></a-descriptions-item>
            <a-descriptions-item label="支付时间">{{ formatTime(result.paid_at) }}</a-descriptions-item>
            <a-descriptions-item label="已查单次数">{{ local.query_count }}</a-descriptions-item>
          </a-descriptions>
          <div v-else class="rp-empty">正在查单…</div>
        </a-spin>
      </div>
    </div>

    <template v-if="local && isAbnormal">
      <template v-if="!returnStarted">
        <a-alert v-if="result && consistent && suggestReturn" type="warning" class="rp-verdict">
          渠道确认收到 ¥{{ (localPaid / 1_000_000).toFixed(2) }}。这张单是金额不符或超过充值限额，建议点「原路退回」由系统调渠道全额退回；渠道没接退款时，在商户后台退回后点「已在商户后台退回」登记。
        </a-alert>
        <a-alert v-else-if="result && consistent" type="success" class="rp-verdict">查单结果一致，可补单入账或原路退回。</a-alert>
        <a-alert v-else-if="result || queryError" type="warning" class="rp-verdict">
          {{ queryError ? '查单失败' : '查单结果与平台订单不一致' }}，暂不能补单，请重新查单核实。
        </a-alert>
      </template>
      <a-alert v-if="local.handoff" type="warning" class="rp-verdict">
        {{ fourEyesText('已转人工', '跟进中') }}（{{ local.handoff.created_by }}，{{ formatTime(local.handoff.created_at) }}）：{{ local.handoff.note }}。补单入账或原路退回后自动关闭。
      </a-alert>
      <a-alert v-if="latestReturn" :type="returnFailed ? 'error' : 'info'" class="rp-verdict">
        原路退回 {{ latestReturn.return_no }}：{{ latestReturn.status_text }}
        <template v-if="latestReturn.channel_error">（渠道返回：{{ latestReturn.channel_error }}）</template>
        <template v-if="returnFailed">。可重试，或在商户后台退款后登记。</template>
        <template v-else-if="returnBusy">。退款处理中，请勿重复操作。</template>
      </a-alert>
      <div class="rp-presets">
        <span class="rp-presets__label">常用说明</span>
        <a-tag v-for="p in NOTE_PRESETS" :key="p.label" checkable :checked="note === p.text" @check="note = p.text; noteError = ''">{{ p.label }}</a-tag>
      </div>
      <a-form layout="vertical" :model="{}" class="rp-form">
        <a-form-item label="处理说明" required :validate-status="noteError ? 'error' : undefined" :help="noteError || undefined">
          <a-textarea v-model="note" :max-length="500" show-word-limit :auto-size="{ minRows: 2, maxRows: 4 }" placeholder="写明核对过程与结论，写入审计日志" @input="noteError = ''" />
        </a-form-item>
        <a-form-item label="商户后台退款单号（登记「已在商户后台退回」时选填）">
          <a-input v-model="channelRefundNo" :max-length="64" allow-clear placeholder="选填" />
        </a-form-item>
      </a-form>
    </template>
    <a-alert v-else-if="local" type="info" class="rp-verdict">该订单不是「异常待处理」状态，只能查单；查到已支付会按回调流程自动入账。</a-alert>

    <div class="rp-footer">
      <a-button @click="emit('update:visible', false)">关闭</a-button>
      <template v-if="isAbnormal">
        <a-tooltip :content="local?.handoff ? fourEyesText('已转人工处理，尚未完成', '已在跟进中，尚未完成') : fourEyesText('转人工处理，订单状态不变', '标记为跟进中，订单状态不变')">
          <a-button :disabled="!!local?.handoff || querying" :loading="submitting === 'handoff'" @click="handoff">{{ fourEyesText('转人工', '标记跟进') }}</a-button>
        </a-tooltip>
        <a-popconfirm content="确认已在商户后台退款？订单将变为「已退款」。" type="warning" @ok="submit('return_manual')">
          <a-button :disabled="!acts.manualEnabled" :loading="submitting === 'return_manual'">已在商户后台退回</a-button>
        </a-popconfirm>
        <a-popconfirm :content="`确认将实收 ¥${(localPaid / 1_000_000).toFixed(2)} 原路退回？订单不入账。`" type="warning" @ok="submit('return')">
          <a-button status="warning" :disabled="!acts.returnEnabled" :loading="submitting === 'return'">
            {{ returnFailed ? '重试原路退回' : '原路退回' }}
          </a-button>
        </a-popconfirm>
        <a-button type="primary" :disabled="!acts.creditEnabled" :loading="submitting === 'credit'" @click="submit('credit')">确认补单</a-button>
      </template>
    </div>
  </a-modal>
</template>

<style scoped>
.rp-grid { display: grid; grid-template-columns: 1fr 1fr; gap: 16px; }
.rp-head { display: flex; justify-content: space-between; align-items: center; }
.rp-spin { display: block; min-height: 120px; }
.rp-empty { color: var(--st-text-3); padding: 24px 0; text-align: center; }
.rp-diff { margin-left: 8px; color: var(--st-danger); font-size: 12px; }
.rp-verdict { margin-top: 16px; }
.rp-form { margin-top: 12px; }
.rp-presets { display: flex; align-items: center; gap: 8px; margin-top: 12px; flex-wrap: wrap; }
.rp-presets__label { font-size: 12px; color: var(--st-text-3); }
.rp-footer { display: flex; justify-content: flex-end; gap: 8px; margin-top: 16px; }
</style>
