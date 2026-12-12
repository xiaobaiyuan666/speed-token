<script setup lang="ts">
/**
 * 对公转账「确认入账」弹窗（宽 560px）：经办财务填写后「提交复核」，不入账；
 * 另一名财务或超管在「对公待入账 · 待复核」里复核通过后才入账（硬规则，发起人不能复核自己的单）。
 * 付款户名必须与企业实名主体同名，不同名时不能提交，只能驳回并线下退回。
 * 单管理员模式下没有复核这一步，提交即入账（服务端同一事务记经办与入账，审计 approval.one_step），不再弹核对确认。
 * 系统 7 天自动关闭（offline_expired）后才到账的订单，同一个弹窗做「关单后到账补单」：先恢复待支付再经办，说明必填。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import { confirmOffline, type AdminRechargeOrder } from '@/api/admin/recharge'
import { microToYuan } from '@/utils/format'
import { useAdminSessionStore } from '@/stores/admin-session'
import { fourEyesText, toastErr, yuanInputToMicros } from '../admin2/helpers'
import FileLink from '../admin2/FileLink.vue'
import AdminUpload from '../admin2/AdminUpload.vue'
import type { AdminUploadedFile } from '@/api/admin/files'

const props = defineProps<{ visible: boolean; order: AdminRechargeOrder | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; done: [AdminRechargeOrder]; reject: [AdminRechargeOrder] }>()

const form = reactive({ bank_trade_no: '', amount: '', payer_name: '', arrived_on: '', note: '' })
const errors = reactive<Record<string, string>>({})
/** 银行到账回单（POST /api/admin/files purpose=transfer_voucher，可选） */
const receipt = ref<AdminUploadedFile[]>([])
const submitting = ref(false)
const session = useAdminSessionStore()

watch(
  () => props.visible,
  (v) => {
    if (!v || !props.order) return
    form.bank_trade_no = ''
    form.amount = microToYuan(props.order.amount_micros, 2, false)
    form.payer_name = props.order.enterprise_name ?? ''
    form.arrived_on = ''
    form.note = ''
    receipt.value = []
    Object.keys(errors).forEach((k) => delete errors[k])
  },
)

const late = computed(() => props.order?.status === 'closed')
const amountMicros = computed(() => yuanInputToMicros(form.amount, { fen: true }))
const amountDiffers = computed(() => !!props.order && amountMicros.value !== null && amountMicros.value !== props.order.amount_micros)
const nameMismatch = computed(() => {
  const want = (props.order?.enterprise_name ?? '').replace(/\s+/g, '')
  const got = form.payer_name.replace(/\s+/g, '')
  return !!got && (!want || want !== got)
})

function validate(): boolean {
  Object.keys(errors).forEach((k) => delete errors[k])
  if (!form.bank_trade_no.trim()) errors.bank_trade_no = '请填写银行流水号'
  if (amountMicros.value === null || amountMicros.value <= 0) errors.amount = '请填写实际到账金额（元，最多 2 位小数）'
  if (!form.payer_name.trim()) errors.payer_name = '请填写付款户名'
  else if (nameMismatch.value) errors.payer_name = '付款户名与企业实名主体不一致，不能确认，只能驳回并线下原路退回'
  if (!form.arrived_on) errors.arrived_on = '请选择到账日期'
  if (amountDiffers.value && !form.note.trim()) errors.note = '实际到账金额与申报金额不一致，请填写说明'
  if (late.value && !form.note.trim()) errors.note = '关单后到账补单要写说明（例如：周末转账，第 8 天到账）'
  return Object.keys(errors).length === 0
}

async function onOk() {
  if (!props.order || !validate()) return false
  submitting.value = true
  try {
    const o = await confirmOffline(
      props.order.order_no,
      {
        bank_trade_no: form.bank_trade_no.trim(),
        amount_micros: amountMicros.value!,
        payer_name: form.payer_name.trim(),
        arrived_on: form.arrived_on,
        note: form.note.trim() || undefined,
        receipt_file_id: receipt.value[0]?.id,
        late_after_close: late.value || undefined,
      },
      { silent: true },
    )
    emit('done', o)
    Message.success(session.singleAdmin ? '已入账' : '已提交复核，等待另一名财务或超管确认后入账')
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <a-modal :mask-closable="false"
    :visible="visible"
    :title="late ? '关单后到账补单' : '确认入账'"
    :width="560"
    :ok-text="fourEyesText('提交复核', '确认入账')"
    :ok-loading="submitting"
    :ok-button-props="{ disabled: nameMismatch }"
    :on-before-ok="onOk"
    unmount-on-close
    @cancel="emit('update:visible', false)"
    @update:visible="(v: boolean) => emit('update:visible', v)"
  >
    <template v-if="order">
      <a-alert v-if="late" type="warning" class="oc-desc">
        该订单因 7 天未上传凭证已自动关闭，款项在关闭后到账。{{ fourEyesText('提交后订单恢复待支付并进入入账复核。', '确认后订单恢复并按实际到账金额入账（入账前复核充值限额）。') }}
      </a-alert>
      <a-descriptions :column="2" size="small" class="oc-desc">
        <a-descriptions-item label="订单号"><span class="st-num">{{ order.order_no }}</span></a-descriptions-item>
        <a-descriptions-item label="备注码"><span class="st-num">{{ order.transfer_remark || '—' }}</span></a-descriptions-item>
        <a-descriptions-item label="企业名称">{{ order.enterprise_name || '未企业实名' }}</a-descriptions-item>
        <a-descriptions-item label="申报金额"><Money :value="order.amount_micros" /></a-descriptions-item>
        <a-descriptions-item label="转账凭证"><FileLink :file-key="order.voucher_key" :file-keys="order.voucher_keys" text="查看凭证" /></a-descriptions-item>
      </a-descriptions>
      <a-form layout="vertical" :model="form">
        <a-form-item label="银行流水号" required :validate-status="errors.bank_trade_no ? 'error' : undefined" :help="errors.bank_trade_no || '系统会校验未被其他订单使用过'">
          <a-input v-model="form.bank_trade_no" :max-length="64" placeholder="网银回单上的流水号" />
        </a-form-item>
        <a-form-item label="实际到账金额（元）" required :validate-status="errors.amount || amountDiffers ? 'error' : undefined" :help="errors.amount || (amountDiffers ? '与申报金额不一致，将按实际到账金额入账，需填写说明' : undefined)">
          <a-input v-model="form.amount" placeholder="0.00"><template #prefix>¥</template></a-input>
        </a-form-item>
        <a-form-item label="付款户名" required :validate-status="errors.payer_name || nameMismatch ? 'error' : undefined" :help="errors.payer_name || (nameMismatch ? '与企业实名主体不同名：不能确认，只能驳回并线下原路退回' : '必须与用户企业实名主体同名')">
          <a-input v-model="form.payer_name" :max-length="100" />
        </a-form-item>
        <a-form-item label="到账日期" required :validate-status="errors.arrived_on ? 'error' : undefined" :help="errors.arrived_on || undefined">
          <a-date-picker v-model="form.arrived_on" value-format="YYYY-MM-DD" style="width: 100%" />
        </a-form-item>
        <a-form-item label="说明" :required="amountDiffers || late" :validate-status="errors.note ? 'error' : undefined" :help="errors.note || undefined">
          <a-textarea v-model="form.note" :max-length="500" :auto-size="{ minRows: 2, maxRows: 4 }" placeholder="金额不一致等情况的说明" />
        </a-form-item>
        <a-form-item label="银行回单">
          <AdminUpload v-model="receipt" purpose="transfer_voucher" />
        </a-form-item>
      </a-form>
      <div v-if="nameMismatch" class="oc-reject">
        <a-button status="danger" size="small" @click="emit('reject', order)">驳回并线下退回</a-button>
      </div>
    </template>
  </a-modal>
</template>

<style scoped>
.oc-desc { margin-bottom: 12px; }
.oc-hint { font-size: 12px; color: var(--st-text-3); }
.oc-reject { display: flex; justify-content: flex-end; }
</style>
