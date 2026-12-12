<script setup lang="ts">
/**
 * 登记付款 / 到账（财务）：预付、结清应付、退还保证金是平台付给供应商；退还未用预付、收取保证金、追偿收款是供应商付回平台（第二步加后三类）。
 * 银行流水号、日期必填，凭证上传到 POST /api/admin/files（purpose=payout_voucher）后提交对象键。
 * 单管理员模式下登记即生效（不再有核对确认那一步）；多人模式单笔超过 5 万元（po_payment_review_threshold）的登记进「待复核」。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import dayjs from 'dayjs'
import Money from '@/components/Money.vue'
import { registerPOPayment, type POPayment, type PayoutSnapshot } from '@/api/admin/procurement'
import { useAdminSessionStore } from '@/stores/admin-session'
import type { AdminUploadedFile } from '@/api/admin/files'
import { fourEyesText, toastErr } from '../admin2/helpers'
import AdminUpload from '../admin2/AdminUpload.vue'
import { PAY_INCOMING, PAY_KIND2, PO_PAYMENT_REVIEW_THRESHOLD } from './labels'

const props = defineProps<{ visible: boolean; payment: POPayment | null; payout?: PayoutSnapshot | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; done: [POPayment] }>()

const form = reactive({ bank_ref: '', paid_on: '', note: '' })
const voucher = ref<AdminUploadedFile[]>([])
const errors = reactive<Record<string, string>>({})
const loading = ref(false)
const session = useAdminSessionStore()
const isRefund = computed(() => PAY_INCOMING.has(props.payment?.kind ?? ''))
const needsReview = computed(() => !session.singleAdmin && (props.payment?.amount_micros ?? 0) > PO_PAYMENT_REVIEW_THRESHOLD)

watch(
  () => props.visible,
  (v) => {
    if (!v) return
    Object.assign(form, { bank_ref: '', paid_on: dayjs().format('YYYY-MM-DD'), note: '' })
    voucher.value = []
    Object.keys(errors).forEach((k) => delete errors[k])
  },
)

async function onOk() {
  if (!props.payment) return false
  Object.keys(errors).forEach((k) => delete errors[k])
  if (!form.bank_ref.trim()) errors.bank_ref = '请填写银行流水号'
  if (!form.paid_on) errors.paid_on = '请选择日期'
  if (!voucher.value.length) errors.voucher = '请上传银行回单'
  if (Object.keys(errors).length) return false
  loading.value = true
  try {
    const r = await registerPOPayment(
      props.payment.id,
      { bank_ref: form.bank_ref.trim(), paid_on: form.paid_on, voucher_key: voucher.value[0].key, note: form.note.trim() },
      { silent: true },
    )
    emit('done', r)
    if (r.status !== 'pending_review') Message.success(isRefund.value ? '已登记，到账已生效' : '已登记，付款已生效')
    else Message.success(fourEyesText('已登记，金额超过复核线，待另一名财务复核后生效', '已登记，金额超过复核线，复核通过后生效'))
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    loading.value = false
  }
}
</script>

<template>
  <a-modal :mask-closable="false"
    :visible="visible"
    :title="isRefund ? '登记到账' : '登记付款'"
    :width="560"
    :ok-text="isRefund ? '确认已到账' : '确认已付款'"
    :ok-loading="loading"
    :on-before-ok="onOk"
    unmount-on-close
    @cancel="emit('update:visible', false)"
    @update:visible="(v: boolean) => emit('update:visible', v)"
  >
    <template v-if="payment">
      <a-descriptions :column="1" size="small" bordered class="rp-desc">
        <a-descriptions-item label="批次">
          <span class="st-num">{{ payment.po_no }}</span> · {{ PAY_KIND2[payment.kind] ?? payment.kind }} 第 {{ payment.batch_no }} 批
        </a-descriptions-item>
        <a-descriptions-item label="金额"><Money :value="payment.amount_micros" /></a-descriptions-item>
        <a-descriptions-item v-if="!isRefund && payout" label="收款账户">
          {{ payout.holder_name }} · {{ payout.bank_name }} ****{{ payout.account_no_tail }}
          <div class="rp-hint">请在网银按账号尾号核对收款账户。</div>
        </a-descriptions-item>
      </a-descriptions>
      <a-alert v-if="needsReview" type="warning" class="rp-desc">{{ fourEyesText('单笔超过 ¥50,000 须经其他财务人员复核后生效。', '') }}</a-alert>
      <a-form layout="vertical" :model="form">
        <a-form-item label="银行流水号" required :validate-status="errors.bank_ref ? 'error' : undefined" :help="errors.bank_ref || undefined">
          <a-input v-model="form.bank_ref" :max-length="128" />
        </a-form-item>
        <a-form-item :label="isRefund ? '到账日期' : '付款日期'" required :validate-status="errors.paid_on ? 'error' : undefined" :help="errors.paid_on || undefined">
          <a-date-picker v-model="form.paid_on" value-format="YYYY-MM-DD" style="width: 100%" />
        </a-form-item>
        <a-form-item label="银行回单" required :validate-status="errors.voucher ? 'error' : undefined" :help="errors.voucher || undefined">
          <AdminUpload v-model="voucher" purpose="payout_voucher" />
        </a-form-item>
        <a-form-item label="备注">
          <a-input v-model="form.note" :max-length="500" />
        </a-form-item>
      </a-form>
    </template>
  </a-modal>
</template>

<style scoped>
.rp-desc { margin-bottom: 12px; }
.rp-hint { font-size: 12px; color: var(--st-text-3); }
</style>
