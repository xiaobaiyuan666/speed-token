<script setup lang="ts">
/**
 * 收入与结算 › 转入记录 › 余额不足时自动转入（GET/PUT /api/console/wallet/income-auto-transfer）。
 * 充值余额（不含赠送）低于阈值时，系统每分钟检查一次，按「随时转」同一套规则把可用卖出收入转入余额：
 * 每次最多「每次转入金额」，本人每天不超过「每天上限」（与平台单日转入上限取小，含手动转入）。转入后不可退款、不可结算。
 * 平台总开关 income_auto_transfer_enabled 默认打开，运营关掉时只展示说明、不能开启。
 * 开关拨动即保存（与控制台其他开关一致）；金额改了没保存时在标题旁标「未保存」。
 */
import { computed, onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import { getAutoTransfer, putAutoTransfer, type AutoTransferRule } from '@/api/console/wallet'
import { formatTime } from '@/utils/format'
import { autoResultText, autoSummary, validateAutoForm } from '@/utils/auto-transfer'
import { errText } from '../Wallet/helpers'

const emit = defineEmits<{ changed: [] }>()

const rule = ref<AutoTransferRule | null>(null)
const loading = ref(false)
const saving = ref(false)
const loadError = ref('')
/** 表单以元编辑（两位小数），提交时换成微元 */
const form = reactive({ enabled: false, threshold: 0, amount: 0, dailyMax: 0 })

const toMicros = (y: number | undefined) => Math.round((y ?? 0) * 100) * 10_000
const toYuan = (m: number) => m / 1_000_000

function fill(r: AutoTransferRule) {
  rule.value = r
  form.enabled = r.enabled
  form.threshold = toYuan(r.threshold_micros)
  form.amount = toYuan(r.amount_micros)
  form.dailyMax = toYuan(r.daily_max_micros)
}

async function load() {
  loading.value = true
  try {
    fill(await getAutoTransfer({ silent: true }))
    loadError.value = ''
  } catch (e) {
    loadError.value = errText(e)
  } finally {
    loading.value = false
  }
}
onMounted(load)
defineExpose({ reload: load })

const body = computed(() => ({
  enabled: form.enabled,
  threshold_micros: toMicros(form.threshold),
  amount_micros: toMicros(form.amount),
  daily_max_micros: toMicros(form.dailyMax),
}))
const formError = computed(() => (rule.value ? validateAutoForm(body.value, rule.value.min_micros) : ''))
const summary = computed(() => (rule.value && !formError.value ? autoSummary(body.value, rule.value.platform_daily_max_micros) : ''))
const last = computed(() => autoResultText(rule.value?.last_result, rule.value?.last_message, rule.value?.last_transfer_no))
const dirty = computed(() => {
  const r = rule.value
  if (!r) return false
  const b = body.value
  return !r.configured || b.enabled !== r.enabled || b.threshold_micros !== r.threshold_micros || b.amount_micros !== r.amount_micros || b.daily_max_micros !== r.daily_max_micros
})
const canEnable = computed(() => !!rule.value?.platform_enabled)

async function save(): Promise<boolean> {
  if (formError.value) {
    Message.warning(formError.value)
    return false
  }
  saving.value = true
  try {
    fill(await putAutoTransfer(body.value))
    Message.success(form.enabled ? '已开启自动转入' : '已保存，自动转入未开启')
    emit('changed')
    return true
  } catch (e) {
    Message.error(errText(e))
    return false
  } finally {
    saving.value = false
  }
}

/** 开关拨动即保存（带上当前金额）；金额不合规或保存失败时开关回到已保存的状态 */
async function onSwitch(v: string | number | boolean) {
  form.enabled = !!v
  if (!(await save()) && rule.value) form.enabled = rule.value.enabled
}
/** 金额改了但没保存（开关立即保存，不算在内） */
const amountsDirty = computed(() => {
  const r = rule.value
  if (!r || !r.configured) return false
  const b = body.value
  return b.threshold_micros !== r.threshold_micros || b.amount_micros !== r.amount_micros || b.daily_max_micros !== r.daily_max_micros
})
</script>

<template>
  <div class="at st-card" :class="{ 'at--on': rule?.enabled }">
    <a-spin :loading="loading && !rule" class="at__spin">
      <div class="at__head">
        <div>
          <div class="at__title">
            余额不足时自动转入
            <a-tag v-if="amountsDirty" size="small" color="orange" class="at__dirty">未保存</a-tag>
          </div>
          <div class="at__desc">充值余额（不含赠送余额）低于阈值时，系统把可用的卖出收入自动转入充值余额，避免自己调用时因余额不足中断。转入后只能在平台消费，不可退款、不可结算。</div>
        </div>
        <a-tooltip :content="canEnable ? '' : '平台已暂停自动转入'" :disabled="canEnable || form.enabled">
          <a-switch
            :model-value="form.enabled"
            :loading="saving"
            :disabled="!rule || saving || (!canEnable && !form.enabled)"
            @change="onSwitch"
          />
        </a-tooltip>
      </div>
      <a-alert v-if="loadError" type="error" class="at__alert">{{ loadError }} <a-link @click="load">重试</a-link></a-alert>
      <template v-if="rule">
        <a-alert v-if="!rule.platform_enabled" type="info" class="at__alert">平台已暂停自动转入，恢复后可在这里开启；现在可以随时手动转入余额。</a-alert>
        <div class="at__form">
          <label class="at__field">
            <span>充值余额低于</span>
            <a-input-number v-model="form.threshold" :min="0.01" :precision="2" :step="10" size="small" class="at__num">
              <template #prefix>¥</template>
            </a-input-number>
          </label>
          <label class="at__field">
            <span>每次最多转入</span>
            <a-input-number v-model="form.amount" :min="0.01" :precision="2" :step="10" size="small" class="at__num">
              <template #prefix>¥</template>
            </a-input-number>
          </label>
          <label class="at__field">
            <span>每天最多转入</span>
            <a-input-number v-model="form.dailyMax" :min="0.01" :precision="2" :step="50" size="small" class="at__num">
              <template #prefix>¥</template>
            </a-input-number>
          </label>
          <a-button type="primary" size="small" :loading="saving" :disabled="!dirty || !!formError" @click="save">保存</a-button>
        </div>
        <div v-if="formError" class="at__err">{{ formError }}</div>
        <div v-else-if="summary" class="at__mini">{{ summary }}。可转金额只算已过观察期的可用收入，规则与手动「随时转」相同（单笔最少 <Money :value="rule.min_micros" />，有欠款、冻结、认定程序时不转）。</div>
        <div class="at__mini">
          当前充值余额 <Money :value="rule.cash_micros" />，今天已自动转入 <Money :value="rule.today_used_micros" />
          <template v-if="rule.transfer_blocked">；<span class="at__warn">{{ rule.transfer_blocked }}</span></template>
        </div>
        <div v-if="rule.enabled && last" class="at__mini">
          最近一次（{{ formatTime(rule.last_run_at, 'MM-DD HH:mm') }}）：
          <a-tag size="small" class="st-tag" :class="`st-tag--${last.color}`">{{ last.label }}</a-tag>
          {{ last.text }}
        </div>
      </template>
    </a-spin>
  </div>
</template>

<style scoped>
.at { padding: 14px 16px; margin-bottom: 12px; }
.at__spin { display: block; }
.at__head { display: flex; justify-content: space-between; gap: 16px; align-items: flex-start; }
.at__title { font-weight: 600; color: var(--st-text-1); }
.at__dirty { margin-left: 6px; vertical-align: 1px; }
.at__desc { font-size: 12px; color: var(--st-text-3); line-height: 18px; margin-top: 2px; }
.at__alert { margin-top: 10px; }
.at__form { display: flex; flex-wrap: wrap; gap: 12px 20px; align-items: center; margin-top: 12px; }
.at__field { display: inline-flex; align-items: center; gap: 8px; font-size: 13px; color: var(--st-text-2); }
.at__num { width: 140px; }
.at__mini { font-size: 12px; color: var(--st-text-3); line-height: 20px; margin-top: 6px; }
.at__err { font-size: 12px; color: rgb(var(--danger-6)); margin-top: 6px; }
.at__warn { color: rgb(var(--warning-6)); }
@media (max-width: 640px) {
  .at__num { width: 120px; }
}
</style>
