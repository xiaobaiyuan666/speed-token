<script setup lang="ts">
import { computed, reactive, ref, watch } from 'vue'
import Money from '@/components/Money.vue'
import { formatPpm } from '@/utils/format'
import { yuanToMpm } from '../AssetDetail/sell-utils'
import { workloadError, type Workload } from '../../public/ModelDetail/quoteEstimate'
import { estimateUsage, limitReason, type Offer } from './estimate'
import MarketComparison from './MarketComparison.vue'
import { useMarketTrial } from './useMarketTrial'

const props = defineProps<{ offers: Offer[] }>()
const trial = useMarketTrial()
const selectedKey = ref('')
const current = computed(() => props.offers.find(o => o.key === selectedKey.value)
  ?? (trial.value && props.offers.find(o => o.model === trial.value?.model))
  ?? props.offers[0])
const original = computed(() => current.value && trial.value?.model === current.value.model ? trial.value?.usage : undefined)
const inputOnly = computed(() => current.value?.inputOnly ?? original.value?.batch ?? false)
const quantities = reactive<Workload>({ input: 10000, output: 1000, read: 0, write: 0, calls: 1 })
const useCache = ref(false)
function restore() {
  const initial = original.value ?? { input: 10000, output: 1000, read: 0, write: 0, calls: 1 }
  Object.assign(quantities, initial)
  useCache.value = !!(initial.read || initial.write)
}
// 账号刷新可能重建同一条试算记录，不能因此覆盖卖家正在修改的用量。
watch(() => original.value ? trial.value?.id : undefined, restore, { immediate: true })
const usage = computed<Workload>(() => ({
  input: quantities.input, output: inputOnly.value ? 0 : quantities.output, calls: quantities.calls,
  read: !inputOnly.value && useCache.value ? quantities.read : 0,
  write: !inputOnly.value && useCache.value ? quantities.write : 0,
  batch: inputOnly.value,
}))
const invalid = computed(() => {
  if (original.value && inputOnly.value !== original.value.batch) return '该模型的计费方式已变更，请重新试算。'
  return workloadError(usage.value) || limitReason(usage.value, current.value?.context, current.value?.maxOutput)
})
// 手填成本仅在当前试算中使用，以挂牌为单位保留切换前的值。
type Cost = Partial<Record<'input' | 'output' | 'read' | 'write', string>>
const costs = reactive(new Map<string, Cost>())
const manual = computed(() => costs.get(current.value?.key))
function setCost(field: keyof Cost, value: string) {
  costs.set(current.value.key, { ...manual.value, [field]: value })
}
const result = computed(() => {
  const offer = current.value
  if (!offer || invalid.value) return null
  const cost = offer.cost ?? {
    in: yuanToMpm(manual.value?.input), out: yuanToMpm(manual.value?.output),
    cache_read: yuanToMpm(manual.value?.read), cache_write: yuanToMpm(manual.value?.write),
  }
  return estimateUsage({ ...offer, cost }, usage.value)
})
</script>

<template>
  <section v-if="current" class="estimate">
    <div class="estimate-line">
      <strong>收入试算</strong>
      <a-select v-if="offers.length > 1" :model-value="current.key" @update:model-value="(v) => selectedKey = String(v)" size="small" allow-search
        :options="offers.map((o) => ({ value: o.key, label: o.name }))" aria-label="试算挂牌" style="width: min(280px, 100%)" />
      <span v-else>{{ current.name }}</span>
      <a-link v-if="original" @click="restore">恢复市场试算量</a-link>
      <span v-else-if="trial" class="estimate-note">市场试算量仅用于 {{ trial.model }}</span>
    </div>
    <div class="estimate-line">
      <label>每次输入 <a-input-number v-model="quantities.input" :min="1" :precision="0" size="small" hide-button /></label>
      <label v-if="!inputOnly">每次输出 <a-input-number v-model="quantities.output" :min="0" :precision="0" size="small" hide-button /></label>
      <label>调用次数 <a-input-number v-model="quantities.calls" :min="1" :precision="0" size="small" hide-button /></label>
      <a-checkbox v-if="!inputOnly" v-model="useCache">输入含缓存读写</a-checkbox>
      <span v-else class="estimate-note">按整批输入 Token 计费</span>
    </div>
    <div v-if="!inputOnly && useCache" class="estimate-line">
      <label>每次缓存读 <a-input-number v-model="quantities.read" :min="0" :precision="0" size="small" hide-button /></label>
      <label>每次缓存写 <a-input-number v-model="quantities.write" :min="0" :precision="0" size="small" hide-button /></label>
      <span v-if="(usage.read && current.cacheRead == null) || (usage.write && current.cacheWrite == null)" class="estimate-note">未单独设置的缓存价按普通输入价试算</span>
    </div>
    <div v-if="!current.cost" class="estimate-line">
      <label>上游输入价 <a-input :model-value="manual?.input ?? ''" size="small" placeholder="选填" @input="setCost('input', $event)" /></label>
      <label v-if="!inputOnly">上游输出价 <a-input :model-value="manual?.output ?? ''" size="small" placeholder="选填" @input="setCost('output', $event)" /></label>
      <label v-if="usage.read">上游缓存读价 <a-input :model-value="manual?.read ?? ''" size="small" placeholder="选填" @input="setCost('read', $event)" /></label>
      <label v-if="usage.write">上游缓存写价 <a-input :model-value="manual?.write ?? ''" size="small" placeholder="选填" @input="setCost('write', $event)" /></label>
      <span class="estimate-note">元 / 百万 Token，最多 4 位小数，仅本次试算使用</span>
    </div>
    <div v-if="result" class="estimate-line">
      <span>买家支付{{ usage.calls > 1 ? '合计' : '' }} <Money :value="result.gross" trim /></span>
      <span>服务费 <template v-if="current.fee != null">({{ formatPpm(current.fee) }}) </template><Money :value="result.fee" trim /></span>
      <strong>应结 <Money :value="result.income" trim /></strong>
      <span v-if="result.cost !== null">上游成本 <Money :value="result.cost" trim /></span>
      <span v-if="result.fee === null" class="estimate-note">费率未知，暂无法计算应结</span>
      <span v-else-if="result.profit === null" class="estimate-note">成本未知，暂无法计算盈亏</span>
      <span v-else :class="{ loss: result.profit < 0n }">{{ result.profit < 0n ? '预计亏损' : '预计收益' }} <Money :value="result.profit" signed trim /></span>
    </div>
    <div v-else class="estimate-note">{{ invalid || '填写有效的挂牌价和调用量后可试算。' }}</div>
    <MarketComparison v-if="current.model && !current.buyerOverhead" :model="current.model" :usage="usage"
      :gross="result?.gross ?? null" :automatic="!!original" />
    <div class="estimate-note">
      <template v-if="current.buyerOverhead">买家承担的附加提示词费用待实测，本次未计入，暂不与其他报价比较。</template>
      <template v-else-if="!current.cost">试算未计入附加提示词开销。</template>
      验真与抽检的上游费用由你承担。服务费以请求开始时的费率为准。
    </div>
  </section>
</template>

<style scoped>
.estimate { min-width: 0; overflow-wrap: anywhere; margin: 12px 0; padding: 14px; background: var(--st-bg-page); border-radius: 6px; font-size: 13px; }
.estimate-line { display: flex; align-items: center; gap: 8px 16px; flex-wrap: wrap; margin-bottom: 10px; }
.estimate-line label { display: inline-flex; gap: 6px; align-items: center; }
.estimate-line :deep(.arco-input-wrapper), .estimate-line :deep(.arco-input-number) { width: 100px; }
.estimate-note { color: var(--st-text-3); font-size: 12px; line-height: 1.6; }
.loss { color: var(--st-danger); font-weight: 600; }
</style>
