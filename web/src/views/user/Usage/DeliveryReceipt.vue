<script setup lang="ts">
import { computed } from 'vue'
import type { CallLogDetail, LogAttempt } from '@/api/console/usage'
import CopyText from '@/components/CopyText.vue'
import Money from '@/components/Money.vue'
import SourceTag from '@/components/SourceTag.vue'
import { routeEvidence } from '@/components/tryEvidence'
import SupplyPreview from '@/components/SupplyPreview.vue'
import { receiptInput, recoveryPlan } from '@/components/supplyPreview'
import LogReprice from './LogReprice.vue'

const props = defineProps<{ detail: CallLogDetail }>()
const d = computed(() => props.detail)
const routing = computed(() => routeEvidence(d.value))
const recovery = computed(() => recoveryPlan(d.value))
const charged = computed(() => d.value.billing_state.startsWith('charged'))
const attempts = computed(() => Array.isArray(d.value.attempts) ? d.value.attempts : [])
const routes = computed(() => attempts.value.map((a: LogAttempt) => {
  const who = [a.model_code, a.listing_short_code && '@' + a.listing_short_code].filter(Boolean).join('')
  const result = a.error_code || (a.status_code ? 'HTTP ' + a.status_code : '状态未记录')
  return (who || '第 ' + a.attempt + ' 次') + ' · ' + result
}))
</script>

<template>
  <section class="receipt" aria-label="调用回执">
    <header>
      <div>
        <strong>{{ d.model_code }}</strong>
        <span v-if="d.listing_short_code" class="receipt__code">@<CopyText :text="d.listing_short_code" /></span>
      </div>
      <div v-if="charged" class="receipt__cost">
        {{ d.refund ? '净支出' : '本次扣费' }}
        <Money :value="d.cost_micros - (d.refund?.amount_micros ?? 0)" detail />
      </div>
      <span v-else>{{ d.billing_state === 'blocked' ? '已拦截' : '未计费' }}</span>
    </header>
    <div v-if="d.seller_name || d.listing_id" class="receipt__line">
      <span>{{ d.success ? '实际供应' : '尝试报价' }}</span>
      <div>{{ d.seller_name || (d.self_operated ? '平台自营' : '卖家名称未记录') }}
        <SourceTag :source="d.source_tag" :self-operated="d.self_operated" />
      </div>
    </div>
    <div v-for="row in routing" :key="row.label" class="receipt__line">
      <span>{{ row.label }}</span><div :class="{ 'receipt__change': row.strong }">{{ row.text }}</div>
    </div>
    <details v-if="routes.length > 1" class="receipt__attempts">
      <summary>查看 {{ routes.length }} 次尝试</summary>
      <ol><li v-for="(line, i) in routes" :key="i">{{ line }}</li></ol>
    </details>
    <div v-if="d.refund" class="receipt__line">
      <span>费用调整</span>
      <div>原扣费 <Money :value="d.cost_micros" detail /> · 已退 <Money :value="d.refund.amount_micros" detail /></div>
    </div>
    <div v-if="recovery" class="receipt__recovery">
      <span v-if="recovery.caution">{{ recovery.caution }}</span>
      <div>
        <router-link :to="{ name: 'model-detail', params: { modelCode: recovery.model } }">比较 {{ recovery.model }} 当前报价</router-link>
        <span v-if="recovery.key"> · 按原 Key 检查 {{ recovery.name }}</span>
      </div>
      <SupplyPreview v-if="recovery.key" :key="d.request_id" :original-input="receiptInput(d)" :key-id="recovery.key" :model="recovery.name" :call-type="d.call_type" :stream="d.stream" :smart="recovery.smart" />
    </div>
    <LogReprice v-if="charged && d.success" :key="d.request_id" :detail="d" />
  </section>
</template>

<style scoped>
.receipt { padding: 14px; background: var(--st-bg-page); border: 1px solid var(--st-table-line); border-radius: 8px; margin-bottom: 16px; line-height: 1.6; overflow-wrap: anywhere; }
.receipt header { display: flex; flex-wrap: wrap; gap: 2px 12px; align-items: baseline; justify-content: space-between; margin-bottom: 10px; }
.receipt strong { color: var(--st-text-1); font-size: 16px; }
.receipt__code { font-size: 13px; margin-left: 4px; color: var(--st-text-2); }
.receipt__cost { font-size: 14px; font-weight: 600; }
.receipt__line { display: grid; grid-template-columns: 66px minmax(0,1fr); gap: 4px; align-items: baseline; font-size: 13px; margin-top: 6px; }
.receipt__line > span { color: var(--st-text-3); }
.receipt__line > div { display: flex; gap: 4px; flex-wrap: wrap; align-items: center; }
.receipt__change { color: var(--st-text-1); font-weight: 500; }
.receipt__recovery { display: grid; gap: 6px; margin-top: 12px; padding-top: 10px; border-top: 1px solid var(--st-table-line); font-size: 13px; }
.receipt__recovery a { color: rgb(var(--primary-6)); }
.receipt__attempts { font-size: 12px; margin-top: 8px; color: var(--st-text-2); }
.receipt__attempts summary { cursor: pointer; color: rgb(var(--primary-6)); }
.receipt__attempts ol { padding-left: 20px; margin: 6px 0; }
</style>
