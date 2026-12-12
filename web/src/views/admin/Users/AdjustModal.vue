<script setup lang="ts">
/**
 * 调账（财务发起、超管在「调账记录 · 待复核」复核，发起人不能复核自己的单）。
 * 单管理员模式下没有复核这一步，提交即记账（服务端同一事务执行，审计 approval.one_step）；余额不足等硬校验不过时整笔不生效。
 * 调账以新流水体现，不改旧流水。必填原因和凭证：凭证上传到 POST /api/admin/files（purpose=payout_voucher），最多 3 个。
 */
import { computed, nextTick, reactive, ref, watch } from 'vue'
import { useUnsavedGuard } from '@/composables/unsaved'
import { Message } from '@arco-design/web-vue'
import { createAdjustment, type AdjustLedger, type AdjustTargetType, type AdminUserDetail } from '@/api/admin/users'
import { formatMoneyTrim } from '@/utils/format'
import { useAdminSessionStore } from '@/stores/admin-session'
import { fourEyesText, toastErr, yuanInputToMicros } from '../admin2/helpers'
import AdminUpload from '../admin2/AdminUpload.vue'
import type { AdminUploadedFile } from '@/api/admin/files'

const props = defineProps<{ visible: boolean; userId: string | null; canSell?: boolean; user?: AdminUserDetail | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; done: [] }>()

const LEDGERS: Record<AdjustTargetType, { value: AdjustLedger; label: string }[]> = {
  wallet: [
    { value: 'cash_refundable', label: '充值余额（可退部分）' },
    { value: 'cash_transferred', label: '充值余额（收入转入部分）' },
    { value: 'gift', label: '赠送余额' },
  ],
  seller_ledger: [
    { value: 'pending', label: '卖出收入·待结算' },
    { value: 'payable', label: '卖出收入·可用' },
    { value: 'debt', label: '欠款' },
    { value: 'deposit', label: '保证金' },
  ],
}

const form = reactive<{ target_type: AdjustTargetType; ledger: AdjustLedger; direction: 'up' | 'down'; amount: string; reason: string }>({
  target_type: 'wallet',
  ledger: 'cash_refundable',
  direction: 'up',
  amount: '',
  reason: '',
})
const errors = reactive<Record<string, string>>({})
const vouchers = ref<AdminUploadedFile[]>([])
const loading = ref(false)
const session = useAdminSessionStore()
/** 改过未保存时关闭、离开页面先确认 */
const guard = useUnsavedGuard(() => [form, vouchers.value], { active: () => props.visible })

watch(
  () => props.visible,
  (v) => {
    if (!v) return
    Object.assign(form, { target_type: 'wallet', ledger: 'cash_refundable', direction: 'up', amount: '', reason: '' })
    vouchers.value = []
    Object.keys(errors).forEach((k) => delete errors[k])
    void nextTick(guard.markClean)
  },
)
watch(
  () => form.target_type,
  (t) => {
    form.ledger = LEDGERS[t][0].value
  },
)

/** 弹窗里显示这个人是谁（企业名或手机号）和所选科目的当前余额，避免只看 usr_ 编号记错人 */
const LEDGER_KEY: Record<AdjustLedger, string> = {
  cash_refundable: 'cash_refundable_micros',
  cash_transferred: 'cash_transferred_micros',
  gift: 'gift_micros',
  pending: 'income_pending_micros',
  payable: 'income_payable_micros',
  debt: 'debt_micros',
  deposit: 'deposit_micros',
}
const who = computed(() => {
  const u = props.user
  if (!u) return ''
  return [u.enterprise_name, u.phone_masked].filter(Boolean).join(' · ')
})
/** 所选科目当前余额（微元）；金额按区间显示（masked）或未加载时为 null，不显示预览 */
const currentMicros = computed<number | null>(() => {
  const d = props.user?.amount_detail
  if (!d || d.masked || !d.values) return null
  const v = d.values[LEDGER_KEY[form.ledger]]
  return typeof v === 'number' ? v : null
})

const micros = computed(() => yuanInputToMicros(form.amount))
/** 金额按实际精度显示：至少 2 位小数，多余的 0 去掉（调账可精确到 6 位） */
const money = (m: number) => formatMoneyTrim(m)
const signedMicros = computed(() => (micros.value === null ? null : form.direction === 'up' ? micros.value : -micros.value))
const afterMicros = computed(() => (currentMicros.value === null ? null : currentMicros.value + (signedMicros.value ?? 0)))

async function onOk() {
  if (!props.userId) return false
  Object.keys(errors).forEach((k) => delete errors[k])
  if (micros.value === null || micros.value <= 0) errors.amount = '请填写调账金额（元，最多 6 位小数）'
  if (!form.reason.trim()) errors.reason = '请填写调账原因'
  if (!vouchers.value.length) errors.voucher = '请上传调账凭证'
  if (Object.keys(errors).length) return false
  loading.value = true
  try {
    const adj = await createAdjustment(
      { target_type: form.target_type, target_id: props.userId, ledger: form.ledger, amount_micros: signedMicros.value!, reason: form.reason.trim(), voucher_keys: vouchers.value.map((v) => v.key) },
      { silent: true },
    )
    guard.markClean()
    emit('done')
    Message.success(adj.status === 'approved' ? '调账已记账' : fourEyesText('调账单已提交，等待超管复核', '调账单已提交'))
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
  <a-modal :visible="visible" title="发起调账" :width="560" :ok-text="session.singleAdmin ? '确认调账' : '提交复核'" :ok-loading="loading" :on-before-ok="onOk" unmount-on-close
    :mask-closable="false" :on-before-cancel="guard.beforeCancel(() => emit('update:visible', false))" @cancel="emit('update:visible', false)"
    @update:visible="(v: boolean) => emit('update:visible', v)">
    <a-alert type="info" class="aj-tip">{{ session.singleAdmin ? '确认后立即记账，请核对科目、方向与金额；调账以新流水体现，不改原有流水。' : '财务发起、超管复核后记账；调账以新流水体现，不改原有流水。' }}</a-alert>
    <a-form layout="vertical" :model="form">
      <a-form-item label="用户">
        <span v-if="who" class="aj-who">{{ who }}</span>
        <span class="st-num">{{ userId }}</span>
      </a-form-item>
      <a-form-item label="科目" required>
        <a-radio-group v-model="form.target_type" type="button" class="aj-row">
          <a-radio value="wallet">钱包</a-radio>
          <a-radio value="seller_ledger" :disabled="canSell === false">卖出收入</a-radio>
        </a-radio-group>
        <a-select v-model="form.ledger" :options="LEDGERS[form.target_type]" style="width: 260px" />
        <template v-if="currentMicros !== null" #extra>
          <span>
            当前 <span class="st-num">{{ money(currentMicros) }}</span>
            <template v-if="signedMicros !== null && afterMicros !== null">
              → 调账后 <span class="st-num" :class="{ 'aj-neg': afterMicros < 0 }">{{ money(afterMicros) }}</span>
              <span v-if="afterMicros < 0" class="aj-neg">（调账后为负数，请核对）</span>
            </template>
          </span>
        </template>
      </a-form-item>
      <a-form-item label="方向与金额（元）" required :validate-status="errors.amount ? 'error' : undefined" :help="errors.amount || (signedMicros !== null ? `将${form.direction === 'up' ? '调增' : '调减'} ${money(Math.abs(signedMicros))}` : undefined)">
        <a-radio-group v-model="form.direction" type="button" class="aj-row">
          <a-radio value="up">调增</a-radio>
          <a-radio value="down">调减</a-radio>
        </a-radio-group>
        <a-input v-model="form.amount" placeholder="0.00" style="width: 200px"><template #prefix>¥</template></a-input>
      </a-form-item>
      <a-form-item label="原因" required :validate-status="errors.reason ? 'error' : undefined" :help="errors.reason || '写明调账依据'">
        <a-textarea v-model="form.reason" :max-length="500" show-word-limit :auto-size="{ minRows: 3 }" />
      </a-form-item>
      <a-form-item label="凭证" required :validate-status="errors.voucher ? 'error' : undefined" :help="errors.voucher || undefined">
        <AdminUpload v-model="vouchers" purpose="payout_voucher" :max="3" />
      </a-form-item>
    </a-form>
  </a-modal>
</template>

<style scoped>
.aj-tip { margin-bottom: 12px; }
.aj-row { margin-right: 12px; }
.aj-who { margin-right: 8px; }
.aj-neg { color: var(--st-danger); }
</style>
