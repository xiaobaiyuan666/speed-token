<script setup lang="ts">
/**
 * 卖出收入转入余额弹窗（宽 520px，卖家中心和结算页共用）。
 * 3 次点击：「转入余额」→「全部」→「确认转入」。Idempotency-Key 在打开弹窗时生成一次，失败重试沿用同一个。
 * 集中度命中时后端返回 status = pending_review：显示「已提交，复核中」，结果发站内信。
 */
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import { createIncomeTransfer, type IncomeTransfer, type WalletIncome } from '@/api/console/wallet'
import { newIdempotencyKey } from '@/api/http'
import { isApiError } from '@/api/errors'
import { useSessionStore } from '@/stores/session'
import { formatMoney } from '@/utils/format'
import { errText, microToInput, parseYuanFen } from './helpers'

const props = defineProps<{
  visible: boolean
  income: WalletIncome | null
  /** 当前充值余额（微元），用于「转入后充值余额」 */
  cashMicros: number | null
}>()
const emit = defineEmits<{
  (e: 'update:visible', v: boolean): void
  (e: 'done', t: IncomeTransfer): void
}>()

const session = useSessionStore()
const input = ref('')
const submitting = ref(false)
const errorMsg = ref('')
const reviewing = ref<IncomeTransfer | null>(null)
const showParts = ref(false)
let idemKey = ''
let idemAmount: number | null = null

const tr = computed(() => props.income?.transfer ?? null)
const transferable = computed(() => tr.value?.transferable_micros ?? 0)
const minMicros = computed(() => tr.value?.min_micros ?? 1_000_000)
const dailyRemaining = computed(() => tr.value?.daily_remaining_micros ?? null)
/** 本次最多可转 = min(可转入金额, 今日剩余额度) */
const maxMicros = computed(() => Math.max(0, Math.min(transferable.value, dailyRemaining.value ?? transferable.value)))
const blocked = computed(() => tr.value?.blocked_reason || '')

const amount = computed(() => (input.value === '' ? null : parseYuanFen(input.value)))
const amountError = computed(() => {
  if (input.value === '') return ''
  const a = amount.value
  if (a === null) return '请输入金额，最多 2 位小数'
  if (a < minMicros.value) return `单笔最少转入 ${formatMoney(minMicros.value)}`
  if (a > transferable.value) return '超过可转入金额'
  if (dailyRemaining.value !== null && a > dailyRemaining.value) return `超过单日转入上限，今日还可转 ${formatMoney(dailyRemaining.value)}`
  return ''
})
const cashAfter = computed(() => (props.cashMicros ?? 0) + (amount.value ?? 0))
const canSubmit = computed(() => !blocked.value && amount.value !== null && !amountError.value && !submitting.value)
const belowMin = computed(() => maxMicros.value < minMicros.value)

watch(
  () => props.visible,
  (v) => {
    if (!v) return
    input.value = ''
    errorMsg.value = ''
    reviewing.value = null
    showParts.value = false
    idemKey = newIdempotencyKey()
    idemAmount = null
  },
  { immediate: true },
)

function fillAll() {
  input.value = microToInput(maxMicros.value)
}

function close() {
  emit('update:visible', false)
}

async function confirm() {
  if (!canSubmit.value || amount.value === null) return
  // 金额变了就换一个幂等键（同键不同参数后端 409）
  if (idemAmount !== null && idemAmount !== amount.value) idemKey = newIdempotencyKey()
  idemAmount = amount.value
  submitting.value = true
  errorMsg.value = ''
  try {
    const t = await createIncomeTransfer({ mode: 'anytime', amount_micros: amount.value }, idemKey, { silent: true })
    void session.refreshWallet()
    emit('done', t)
    if (t.status === 'pending_review') {
      reviewing.value = t
      return
    }
    Message.success(`已转入 ${formatMoney(t.amount_micros)}`)
    close()
  } catch (e) {
    errorMsg.value = errText(e)
    if (isApiError(e) && e.code === 'idempotency_conflict') idemKey = newIdempotencyKey()
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <a-modal :visible="visible" title="卖出收入转入余额" :width="520" :footer="false" :mask-closable="false" unmount-on-close @cancel="close">
    <a-result v-if="reviewing" status="info" title="已提交，复核中" :subtitle="`本次转入 ${formatMoney(reviewing.amount_micros)} 需要人工复核后到账，结果会通过站内信通知你。`">
      <template #extra><a-button type="primary" @click="close">确定</a-button></template>
    </a-result>

    <div v-else class="tf">
      <div class="tf__row">
        <span class="tf__label">可转入金额</span>
        <span class="tf__big"><Money :value="transferable" /></span>
      </div>
      <a-link class="tf__parts-toggle" @click="showParts = !showParts">{{ showParts ? '收起构成' : '查看构成' }}</a-link>
      <div v-if="showParts && tr" class="tf__parts">
        <div><span>观察期满、未出账的收入</span><Money :value="tr.released_unstated_micros" /></div>
        <div><span>减：已转入、未出账部分</span><Money :value="tr.pending_transfers_micros" /></div>
        <div><span>已计入对账单（在「对账单与结算」中转入或结算）</span><Money :value="tr.in_statements_micros" /></div>
        <div><span>待结算（观察期内，不可转）</span><Money :value="income?.pending_micros" /></div>
        <div><span>结算处理中（不可转）</span><Money :value="income?.requested_micros" /></div>
      </div>

      <div class="tf__row tf__row--input">
        <span class="tf__label">转入金额</span>
        <div class="tf__input">
          <a-input v-model="input" placeholder="0.00" :error="!!amountError" :disabled="!!blocked || belowMin" allow-clear>
            <template #prefix>¥</template>
          </a-input>
          <a-button :disabled="!!blocked || belowMin" @click="fillAll">全部</a-button>
        </div>
      </div>
      <div v-if="amountError" class="tf__err">{{ amountError }}</div>
      <div v-else-if="dailyRemaining !== null && dailyRemaining < transferable" class="tf__hint">今日剩余可转额度 <Money :value="dailyRemaining" /></div>

      <a-alert v-if="blocked" type="warning">{{ blocked }}</a-alert>
      <a-alert v-else-if="belowMin" type="info">可转入金额不足单笔下限 {{ formatMoney(minMicros) }}，暂不能转入。</a-alert>

      <a-divider :margin="12" />
      <div class="tf__row">
        <span class="tf__label">转入后充值余额</span>
        <span class="tf__after"><Money :value="cashAfter" /></span>
      </div>
      <ul class="tf__notes">
        <li>即时到账，转入后只能用于平台内消费</li>
        <li>转入不可撤销，转入的金额不能退款、不能再结算</li>
        <li>平台服务费已在成交时扣除，转入不再收费</li>
      </ul>
      <a-alert v-if="errorMsg" type="error">{{ errorMsg }}</a-alert>
      <div class="tf__foot">
        <a-button @click="close">取消</a-button>
        <a-button type="primary" :loading="submitting" :disabled="!canSubmit" @click="confirm">确认转入</a-button>
      </div>
    </div>
  </a-modal>
</template>

<style scoped>
.tf { display: flex; flex-direction: column; gap: 10px; }
.tf__row { display: flex; justify-content: space-between; align-items: center; gap: 12px; }
.tf__label { color: var(--st-text-2); font-size: 13px; flex-shrink: 0; }
.tf__big { font-size: 20px; font-weight: 600; }
.tf__after { font-size: 16px; font-weight: 600; }
.tf__input { display: flex; gap: 8px; width: 300px; }
.tf__err { font-size: 12px; color: var(--st-danger); text-align: right; }
.tf__hint { font-size: 12px; color: var(--st-text-3); text-align: right; }
.tf__parts-toggle { align-self: flex-end; font-size: 12px; }
.tf__parts { background: var(--st-bg-page); border-radius: var(--st-radius-input); padding: 8px 12px; font-size: 12px; color: var(--st-text-3); }
.tf__parts > div { display: flex; justify-content: space-between; line-height: 22px; }
.tf__notes { margin: 0; padding-left: 18px; font-size: 12px; color: var(--st-text-3); line-height: 20px; }
.tf__foot { display: flex; justify-content: flex-end; gap: 8px; margin-top: 4px; }
</style>
