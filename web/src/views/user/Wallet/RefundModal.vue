<script setup lang="ts">
/**
 * 申请退款弹窗（「申请退款弹窗」，宽 520px）。提交后进入等待在途结算。
 * 申请后余额仍高于低余额阈值的不停 Key（申请额当场冻结），否则 Key 暂停约 15 分钟；弹窗按预览先写明是哪一种。
 * 有争议的写明「争议中 ¥x 暂不可退」。
 */
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import {
  getRefundAllPreview,
  refundKeepsKeys,
  requestRechargeRefund,
  type RechargeOrder,
  type RechargeRefund,
  type RefundAllPreview,
} from '@/api/console/wallet'
import { formatMoney } from '@/utils/format'
import { CHANNEL_LABEL, errText, floorFen, microToInput, parseYuanFen } from './helpers'

const props = defineProps<{ visible: boolean; order: RechargeOrder | null }>()
const emit = defineEmits<{
  (e: 'update:visible', v: boolean): void
  (e: 'done', r: RechargeRefund): void
}>()

const input = ref('')
const submitting = ref(false)
const errorMsg = ref('')
const max = computed(() => props.order?.refundable_micros ?? 0)
const preview = ref<RefundAllPreview | null>(null)

watch(
  () => props.visible,
  (v) => {
    if (!v) return
    input.value = max.value > 0 ? microToInput(max.value) : ''
    errorMsg.value = ''
    preview.value = null
    getRefundAllPreview({ silent: true })
      .then((p) => {
        if (!preview.value) preview.value = p
        // 有争议、或可退现金少于这笔未退部分时，预填此刻真正能退的
        if (p.available_micros > 0 && p.available_micros < max.value) input.value = microToInput(p.available_micros)
      })
      .catch(() => {
        /* 预览失败不影响申请，按原文案提示 */
      })
  },
  { immediate: true },
)

const amount = computed(() => (input.value === '' ? null : parseYuanFen(input.value)))
const amountError = computed(() => {
  if (input.value === '') return ''
  const a = amount.value
  if (a === null || a <= 0) return '请输入大于 0 的金额，最多 2 位小数'
  if (a > max.value) return `不能超过该笔充值的未退部分 ${formatMoney(max.value)}`
  return ''
})
const canSubmit = computed(() => !!props.order && amount.value !== null && !amountError.value && !submitting.value)
// 会不会停 Key 由后端按这一笔、这个金额算（含结算时扣回的赠送、已有暂停 Key 的单子），金额改了 300ms 后重取
let keepTimer: ReturnType<typeof setTimeout> | undefined
let keepSeq = 0
watch(
  amount,
  (a) => {
    clearTimeout(keepTimer)
    if (preview.value) preview.value = { ...preview.value, apply_keep_keys: undefined }
    if (!props.visible || !props.order || a === null || a <= 0 || amountError.value) return
    const orderNo = props.order.order_no
    const seq = ++keepSeq
    keepTimer = setTimeout(() => {
      getRefundAllPreview({ silent: true }, { order_no: orderNo, amount_micros: a })
        .then((p) => {
          if (seq === keepSeq) preview.value = p
        })
        .catch(() => {
          /* 取不到按暂停 Key 提示 */
        })
    }, 300)
  },
  { immediate: true },
)
const keepKeys = computed(() => refundKeepsKeys(preview.value, amount.value ?? 0))
const waitMin = computed(() => preview.value?.settle_wait_minutes ?? 15)

function close() {
  emit('update:visible', false)
}

async function submit() {
  if (!props.order || amount.value === null) return
  submitting.value = true
  errorMsg.value = ''
  try {
    const r = await requestRechargeRefund(props.order.order_no, { amount_micros: amount.value }, { silent: true })
    Message.success(r.keys_paused === false ? '退款申请已提交，申请额已冻结，Key 照常调用' : '退款申请已提交，Key 暂停调用，等待在途请求结算')
    emit('done', r)
    close()
  } catch (e) {
    errorMsg.value = errText(e)
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <a-modal :visible="visible" title="申请退款" :width="520" :footer="false" :mask-closable="false" unmount-on-close @cancel="close">
    <div v-if="order" class="rf">
      <a-descriptions :column="1" :label-style="{ width: '96px', color: 'var(--st-text-3)' }">
        <a-descriptions-item label="原订单"><span class="st-num">{{ order.order_no }}</span></a-descriptions-item>
        <a-descriptions-item label="支付方式">{{ CHANNEL_LABEL[order.channel] ?? order.channel }}</a-descriptions-item>
        <a-descriptions-item label="充值金额"><Money :value="order.paid_amount_micros ?? order.amount_micros" /></a-descriptions-item>
        <a-descriptions-item v-if="order.refunded_micros > 0" label="已退金额"><Money :value="order.refunded_micros" /></a-descriptions-item>
        <a-descriptions-item label="可申请上限"><Money :value="max" /></a-descriptions-item>
        <a-descriptions-item v-if="preview" label="此刻可退余额">
          <Money :value="floorFen(preview.available_micros)" :tooltip="false" />
          <span v-if="preview.disputed_micros > 0" class="rf__dispute">争议中 <Money :value="preview.disputed_micros" /> 暂不可退</span>
        </a-descriptions-item>
      </a-descriptions>
      <div class="rf__row">
        <span class="rf__label">申请金额</span>
        <a-input v-model="input" :error="!!amountError" allow-clear style="width: 220px">
          <template #prefix>¥</template>
        </a-input>
      </div>
      <div v-if="amountError" class="rf__err">{{ amountError }}</div>
      <a-alert v-if="keepKeys" type="info" class="rf__tip">
        申请金额将先冻结，约 {{ waitMin }} 分钟后按实际可退金额提交财务审核，原路退回；Key 不暂停调用。
      </a-alert>
      <a-alert type="warning" class="rf__tip">
        <template v-if="!keepKeys">提交后所有 Key 将暂停调用约 {{ waitMin }} 分钟，之后按实际可退金额提交财务审核，原路退回。</template>卖出收入转入的余额不可退款，附带的赠送余额将按规则扣回。可退金额口径见<a-link href="/agreements/recharge" target="_blank">《充值协议》</a-link>。
      </a-alert>
      <a-alert v-if="errorMsg" type="error">{{ errorMsg }}</a-alert>
      <div class="rf__foot">
        <a-button @click="close">取消</a-button>
        <a-button type="primary" status="danger" :loading="submitting" :disabled="!canSubmit" @click="submit">确认申请</a-button>
      </div>
    </div>
  </a-modal>
</template>

<style scoped>
.rf { display: flex; flex-direction: column; gap: 10px; }
.rf__row { display: flex; align-items: center; gap: 12px; }
.rf__label { width: 96px; color: var(--st-text-3); font-size: 13px; }
.rf__err { font-size: 12px; color: var(--st-danger); padding-left: 108px; }
.rf__tip { font-size: 12px; line-height: 20px; }
.rf__dispute { margin-left: 8px; font-size: 12px; color: var(--st-warning); }
.rf__foot { display: flex; justify-content: flex-end; gap: 8px; }
</style>
