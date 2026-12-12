<script setup lang="ts">
/**
 * 登记打款弹窗（宽 560px）：打款金额、收款账户只读；银行流水号、打款日期、银行回单必填。
 * 银行回单上传到 POST /api/admin/files（purpose=payout_voucher），提交其对象键；卖家在结算申请里下载。
 * 系统初审的单在财务打款后卖家新出现风险（或已被系统退回审核），登记不拦，但要在「说明」里写一句，记进审计。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import dayjs from 'dayjs'
import Money from '@/components/Money.vue'
import { markSettlementPaid, type AdminSettlementRequest } from '@/api/admin/settlements'
import { toastErr } from '../admin2/helpers'
import AdminUpload from '../admin2/AdminUpload.vue'
import type { AdminUploadedFile } from '@/api/admin/files'

const props = defineProps<{ visible: boolean; req: AdminSettlementRequest | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; done: [AdminSettlementRequest] }>()

const form = reactive({ bank_serial: '', paid_on: '', note: '' })
/** 系统初审后新出现风险、已被退回审核的单（钱已经付出时仍可登记） */
const reverted = computed(() => props.req?.status === 'reviewing' && !!props.req.auto_review_note?.startsWith('系统初审后新出现'))
const voucher = ref<AdminUploadedFile[]>([])
const errors = reactive<Record<string, string>>({})
const loading = ref(false)

watch(
  () => props.visible,
  (v) => {
    if (!v) return
    Object.assign(form, { bank_serial: '', paid_on: dayjs().format('YYYY-MM-DD'), note: '' })
    voucher.value = []
    Object.keys(errors).forEach((k) => delete errors[k])
  },
)

async function onOk() {
  if (!props.req) return false
  Object.keys(errors).forEach((k) => delete errors[k])
  if (!form.bank_serial.trim()) errors.bank_serial = '请填写银行流水号'
  if (!form.paid_on) errors.paid_on = '请选择打款日期'
  if (!voucher.value.length) errors.voucher_key = '请上传银行回单'
  if (reverted.value && !form.note.trim()) errors.note = '请填写说明'
  if (Object.keys(errors).length) return false
  loading.value = true
  try {
    const r = await markSettlementPaid(
      props.req.id,
      { bank_serial: form.bank_serial.trim(), paid_on: form.paid_on, voucher_key: voucher.value[0].key, note: form.note.trim() || undefined },
      { silent: true },
    )
    Message.success('已登记付款，卖家可在「收入与结算」查看回单')
    emit('done', r)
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
  <a-modal :mask-closable="false" :visible="visible" title="登记打款" :width="560" ok-text="确认已付款" :ok-loading="loading" :on-before-ok="onOk" unmount-on-close @cancel="emit('update:visible', false)"
    @update:visible="(v: boolean) => emit('update:visible', v)">
    <template v-if="req">
      <a-alert v-if="reverted" type="warning" class="mp-alert">
        {{ req.auto_review_note }}。如已完成付款，请在「说明」中注明后登记。
      </a-alert>
      <a-descriptions :column="1" size="small" bordered class="mp-desc">
        <a-descriptions-item label="申请单号"><span class="st-num">{{ req.request_no }}</span></a-descriptions-item>
        <a-descriptions-item label="打款金额"><Money :value="req.amount_micros" /></a-descriptions-item>
        <a-descriptions-item label="收款账户">
          {{ req.payout_account.holder_name }} · {{ req.payout_account.bank_name }} ****{{ req.payout_account.account_no_tail }}
          <div class="mp-hint">请按开户行与账号尾号在网银中核对收款账户。</div>
        </a-descriptions-item>
      </a-descriptions>
      <a-form layout="vertical" :model="form">
        <a-form-item label="银行流水号" required :validate-status="errors.bank_serial ? 'error' : undefined" :help="errors.bank_serial || undefined">
          <a-input v-model="form.bank_serial" :max-length="64" />
        </a-form-item>
        <a-form-item label="打款日期" required :validate-status="errors.paid_on ? 'error' : undefined" :help="errors.paid_on || undefined">
          <a-date-picker v-model="form.paid_on" value-format="YYYY-MM-DD" style="width: 100%" />
        </a-form-item>
        <a-form-item label="银行回单" required :validate-status="errors.voucher_key ? 'error' : undefined" :help="errors.voucher_key || '卖家可在「收入与结算」的结算申请里下载'">
          <AdminUpload v-model="voucher" purpose="payout_voucher" />
        </a-form-item>
        <a-form-item label="说明" :required="reverted" :validate-status="errors.note ? 'error' : undefined"
          :help="errors.note || '卖家在付款后新出现争议、欠款等风险时必填，会记进审计'">
          <a-input v-model="form.note" :max-length="200" />
        </a-form-item>
      </a-form>
    </template>
  </a-modal>
</template>

<style scoped>
.mp-desc { margin-bottom: 12px; }
.mp-alert { margin-bottom: 12px; }
.mp-hint { font-size: 12px; color: var(--st-text-3); }
</style>
