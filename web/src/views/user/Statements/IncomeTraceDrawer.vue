<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { getIncomeTrace, type IncomeTrace } from '@/api/console/sell-statements'
import CopyText from '@/components/CopyText.vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import { formatTime, formatTokens } from '@/utils/format'
import { ENTRY_TYPE_LABEL, errMsg, HOLD_FLAG_LABEL, upper } from './helpers'
import { meterLines, payoutLabel, REVERSAL_REASON, splitLines, summarizeTrace, traceStatus } from './income-trace'

const props = defineProps<{ usageId: string }>()
const emit = defineEmits<{ close: [] }>()
const data = ref<IncomeTrace | null>(null)
const summary = computed(() => summarizeTrace(data.value?.entries ?? []))
const holdText = computed(() => summary.value?.original.hold_flags.map(flag => HOLD_FLAG_LABEL[flag] ?? flag).join('、'))
const loading = ref(false)
const error = ref('')
let seq = 0

async function load() {
  const run = ++seq
  data.value = null
  error.value = ''
  loading.value = true
  try {
    const result = await getIncomeTrace(props.usageId, { silent: true })
    if (run === seq) data.value = result
  } catch (e) {
    if (run === seq) error.value = errMsg(e, '对账记录加载失败')
  } finally {
    if (run === seq) loading.value = false
  }
}
watch(() => props.usageId, load, { immediate: true })
</script>

<template>
  <a-drawer visible title="逐笔对账" width="min(620px, 100vw)" :footer="false" @cancel="emit('close')">
    <a-spin v-if="loading" tip="加载对账记录" />
    <a-alert v-else-if="error" type="error">{{ error }} <a-link @click="load">重试</a-link></a-alert>
    <div v-else-if="data" class="trace">
      <div class="line">
        <strong>{{ data.model_code }}<template v-if="data.listing_short_code">@{{ data.listing_short_code }}</template></strong>
        <CopyText :text="data.usage_record_id" />
      </div>
      <div class="line hint">
        <span>发起 {{ formatTime(data.request_time) }}</span>
        <span v-if="data.ended_at">结束 {{ formatTime(data.ended_at) }}</span>
      </div>
      <template v-if="summary">
        <div class="numbers">
          <span>{{ summary.original.type === 'probe' ? '原补偿' : '原成交' }}<Money :value="summary.original.gross_amount_micros" detail /></span>
          <span v-if="summary.original.type !== 'probe'">买家已退<Money :value="summary.refunded" detail /></span>
          <span>净服务费<Money :value="summary.fee" detail /></span>
          <strong>净应结<Money :value="summary.income" detail /></strong>
        </div>
        <div v-if="summary.original.hold_flags.length && summary.original.status !== 'reversed'" class="hold">
          暂停结算 · {{ holdText }}
        </div>
      </template>
      <a-alert v-else type="info">这笔调用暂无结算分录。</a-alert>
      <div v-for="d in data.disputes" :key="d.id" class="line">
        <router-link :to="{ path: '/sell/disputes', query: { id: d.id } }" target="_blank" rel="noopener">争议 {{ d.dispute_no }} ↗</router-link>
        <StatusTag kind="dispute" :value="upper(d.status)" />
      </div>
      <details v-if="meterLines(data).length">
        <summary>计费用量与历史单价</summary>
        <div v-for="line in meterLines(data)" :key="line.label" class="line">
          <span>{{ line.label }} {{ formatTokens(line.count) }}</span>
          <UnitPrice v-if="line.price != null" :value="line.price" />
          <span v-else class="hint">无历史单价</span>
        </div>
      </details>
      <section v-for="e in data.entries" :key="e.id">
        <div class="line">
          <strong>{{ ENTRY_TYPE_LABEL[e.type] }}<template v-if="e.reversal_reason"> · {{ REVERSAL_REASON[e.reversal_reason] ?? '其他' }}</template></strong>
          <span>{{ traceStatus(e) }}</span>
        </div>
        <div class="line hint">
          <CopyText :text="e.id" />
          <span>生成 {{ formatTime(e.created_at) }}</span>
          <span v-if="e.settle_at">归属 {{ formatTime(e.settle_at) }}</span>
        </div>
        <div class="amounts">
          <span>{{ e.type === 'reversal' ? '冲正额' : '原金额' }} <Money :value="e.gross_amount_micros" detail /></span>
          <span>{{ e.type === 'reversal' ? '退回服务费' : '扣服务费' }} <Money :value="-e.platform_fee_micros" signed detail /></span>
          <span>应结变动 <Money :value="e.seller_income_micros" signed detail /></span>
        </div>
        <div v-if="e.type === 'reversal'" class="amounts hint">
          <span v-if="summary?.original.type === 'deal'">退回买家 <Money :value="e.refunded_micros" detail /></span>
          <span v-for="part in splitLines(e.split)" :key="part.label">{{ part.label }} <Money :value="part.amount" detail /></span>
        </div>
        <div class="line hint">
          <template v-if="e.type !== 'reversal' && e.status !== 'reversed'">
            <span v-if="e.released_at">转可用 {{ formatTime(e.released_at) }}</span>
            <span v-else-if="e.release_at && !e.hold_flags.length">观察期至 {{ formatTime(e.release_at) }}</span>
          </template>
          <span>{{ e.statement ? e.statement.period + ' 账期 · ' + e.statement.statement_no : '未出单' }}</span>
        </div>
      </section>
      <section v-if="summary?.statements.length">
        <strong>账期与去向</strong>
        <p class="hint">以下是整张对账单的金额。每笔调用的净应结见上方。</p>
        <div v-for="s in summary.statements" :key="s.id" class="statement">
          <div class="line">
            <router-link :to="{ path: '/sell/statements', query: { tab: 'statements', statement: s.id } }" target="_blank" rel="noopener">
              {{ s.period }} · {{ s.statement_no }} ↗
            </router-link>
            <StatusTag kind="statement" :value="upper(s.status)" />
          </div>
          <div class="amounts">
            <span>{{ payoutLabel(s) }} <Money :value="s.payable_amount_micros" /></span>
            <span v-if="s.transferred_amount_micros">此前随时转入余额 <Money :value="s.transferred_amount_micros" detail /></span>
          </div>
        </div>
      </section>
    </div>
  </a-drawer>
</template>

<style scoped>
.trace { font-size: 13px; line-height: 1.7; overflow-wrap: anywhere; }
.line, .amounts { display: flex; align-items: center; flex-wrap: wrap; gap: 4px 12px; }
.line { justify-content: space-between; margin: 5px 0; }
.hint, .numbers { font-size: 12px; color: var(--st-text-3); }
.numbers { display: grid; grid-template-columns: repeat(auto-fit, minmax(116px, 1fr)); gap: 8px; margin: 14px 0; padding: 12px; border-radius: 8px; background: var(--color-fill-1); }
.numbers > * { display: grid; }
.numbers strong, .numbers :deep(.st-money) { color: var(--st-text-1); font-size: 14px; }
.hold { color: rgb(var(--orange-7)); margin-bottom: 10px; }
summary, .trace a { color: rgb(var(--primary-6)); cursor: pointer; }
summary:hover, .trace a:hover { text-decoration: underline; }
section, .statement + .statement { border-top: 1px solid var(--st-table-line); margin-top: 12px; padding-top: 10px; }
.amounts { margin: 8px 0; }
p { margin: 4px 0 10px; }
</style>
