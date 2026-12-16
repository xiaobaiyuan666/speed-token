<script setup lang="ts">
import { computed, defineAsyncComponent, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { getSellerOpportunities, type SellerOpportunities } from '@/api/console/sell-opportunities'
import { actionLabel, opportunityTarget } from './opportunities'

const props = defineProps<{ account?: string; frozen: boolean }>()
const DemandDrawer = defineAsyncComponent(() => import('./DemandDrawer.vue'))
const route = useRoute()
const router = useRouter()
const demandsOpen = ref(false)
const initialFilter = ref<'all' | 'ready' | 'stale'>('all')
function openDemands(filter: typeof initialFilter.value) {
  initialFilter.value = filter
  demandsOpen.value = true
}
function closeDemands() {
  demandsOpen.value = false
  if (route.query.demands === 'ready') {
    const query = { ...route.query }
    delete query.demands
    void router.replace({ query, hash: route.hash })
  }
  void load()
}
const report = ref<SellerOpportunities>()
const loading = ref(false)
const failed = ref(false)
const page = ref(1)
const size = 3
let generation = 0

async function load() {
  const id = ++generation
  if (!props.account) return
  loading.value = true
  failed.value = false
  try {
    const data = await getSellerOpportunities({ silent: true })
    if (generation !== id) return
    report.value = data
    page.value = Math.min(page.value, Math.ceil(data.items.length / size) || 1)
  } catch {
    if (generation === id) {
      failed.value = true
      report.value = undefined
    }
  } finally {
    if (generation === id) loading.value = false
  }
}
watch(() => props.account, () => {
  demandsOpen.value = false
  page.value = 1
  failed.value = loading.value = false
  report.value = undefined
  void load()
}, { immediate: true })

watch([() => props.account, () => route.query.demands], ([account, filter]) => {
  if (account && filter === 'ready') openDemands('ready')
}, { immediate: true })

const readOnly = computed(() => props.frozen || !!report.value?.frozen)
const rows = computed(() => (report.value?.items ?? [])
  .slice((page.value - 1) * size, page.value * size)
  .map(item => ({ ...item, target: opportunityTarget(item, readOnly.value || loading.value) })))
</script>

<template>
  <section v-if="account" class="st-card opp" aria-label="市场机会">
    <div class="opp__head">
      <h3 class="st-section-title">市场机会</h3>
      <span v-if="failed">暂时无法读取匹配结果</span>
      <span v-else-if="readOnly">卖出已冻结，仅可查看</span>
      <div v-else-if="report && (report.ready_demands || report.stale_demands)" class="opp__matches">
        <a-link v-if="report.ready_demands" @click="openDemands('ready')">{{ report.ready_demands }} 条求购可回应 ›</a-link>
        <a-link v-if="report.stale_demands" status="warning" @click="openDemands('stale')">{{ report.stale_demands }} 份报价失效 ›</a-link>
      </div>
      <span v-else-if="rows.length">按已接入的模型匹配，供应只算已验真且价格生效的报价。</span>
      <span v-else-if="!loading">暂无匹配的补供机会</span>
      <div class="opp__actions">
        <a-link :loading="loading" @click="load">{{ failed ? '重试' : '刷新' }}</a-link>
        <a-button type="outline" size="small" aria-haspopup="dialog" @click="openDemands('all')">买家求购</a-button>
      </div>
    </div>
    <div v-for="item in rows" :key="item.model_code" class="opp__row">
      <router-link :to="{ name: 'model-detail', params: { modelCode: item.model_code } }" class="opp__model">{{ item.model_code }}</router-link>
      <span class="opp__supply" :class="{ 'opp__none': !item.sellers }">{{ item.sellers ? '仅一家供应' : '暂无供应' }}</span>
      <span class="opp__demand">{{ [item.watched && '有人自选', item.charged && '近 7 天有扣费'].filter(Boolean).join(' · ') }}</span>
      <span class="opp__asset">{{ item.asset_name }}</span>
      <router-link v-if="item.target" :to="item.target" class="opp__go">{{ actionLabel[item.action] }} ›</router-link>
    </div>
    <div v-if="report && report.items.length > size" class="opp__pager">
      <span v-if="report.truncated">仅显示前 {{ report.items.length }} 个模型</span>
      <a-pagination v-model:current="page" simple size="small" :total="report.items.length" :page-size="size" />
    </div>
    <DemandDrawer v-if="demandsOpen" :key="initialFilter" :frozen="readOnly" :initial-filter="initialFilter" :opportunities="report?.items ?? []" @close="closeDemands" />
  </section>
</template>

<style scoped>
.opp { min-width: 0; container-type: inline-size; }
.opp__head, .opp__pager { display: flex; align-items: center; flex-wrap: wrap; gap: 4px 14px; color: var(--st-text-3); font-size: 12px; }
.opp__head:has(+ .opp__row) { margin-bottom: 10px; }
.opp__head h3 { margin: 0; }
.opp__matches { display: flex; flex-wrap: wrap; gap: 4px 10px; }
.opp__actions { margin-left: auto; display: flex; align-items: center; gap: 10px; }
.opp__actions .arco-link { font-size: 12px; }
.opp__row { display: grid; grid-template-columns: 1.3fr 100px 1fr 1fr 80px; grid-template-areas: "model supply demand asset go"; gap: 6px 14px; align-items: center; padding: 11px 0; border-top: 1px solid var(--st-table-line); font-size: 13px; overflow-wrap: anywhere; }
.opp__row:last-child { padding-bottom: 0; }
.opp__model { grid-area: model; color: var(--st-text-1); font-weight: 500; justify-self: start; }
.opp__supply { grid-area: supply; }
.opp__none { color: var(--st-warning); }
.opp__demand { grid-area: demand; }
.opp__asset { grid-area: asset; color: var(--st-text-3); }
.opp__go { grid-area: go; justify-self: end; }
.opp__go, .opp__model:hover { color: var(--st-primary-fill); }
.opp__pager { justify-content: flex-end; }
@container (max-width: 690px) {
  .opp__head { display: grid; grid-template-columns: 1fr auto; }
  .opp__head > span, .opp__matches { justify-self: start; grid-row: 2; grid-column: 1/-1; }
  .opp__row { grid-template-columns: minmax(0, 1fr) auto; grid-template-areas: "model supply" "demand demand" "asset go"; gap: 5px 12px; }
  .opp__supply, .opp__demand, .opp__asset { font-size: 12px; }
  .opp__supply { text-align: right; }
}
</style>
