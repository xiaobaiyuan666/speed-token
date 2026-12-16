<script setup lang="ts">
import { computed, ref, shallowRef, watch } from 'vue'
import { getDemandMatches, type DemandMatchReport } from '@/api/admin/models'
import { formatNumber } from '@/utils/format'
import { beijingShort } from '@/utils/keyBudget'
import { coverageFor, coverageLabels, demandMetrics, demandRows, demandTotals, openMetrics, openTotals, waitingTotals, type CoverageScope, type DemandMetric } from './demandMatches'
import { marketLink, reviewLink } from './supply'

defineEmits<{ inspect: [code: string] }>()
const report = shallowRef<DemandMatchReport>()
const refresh = ref(0)
const loading = ref(false)
const failed = ref(false)
const search = ref('')
const scope = ref<DemandMetric>('published')
const coverage = ref<CoverageScope>('all')
const page = ref(1)
const size = 8

const items = computed(() => report.value?.items ?? [])
const totals = computed(() => demandTotals(items.value))
const open = computed(() => items.value.length ? openTotals(items.value) : undefined)
const labels = { ...demandMetrics, ...openMetrics }
const showResponses = computed(() => open.value && (scope.value === 'responded' || scope.value in openMetrics))
const gap = computed(() => scope.value === 'requote' ? '待重报' : '待回应')
const reasons = computed(() => scope.value === 'requote' ? { ...coverageLabels, ready: '可重报' } : coverageLabels)
const breakdown = computed(() => {
  if (scope.value === 'waiting' && totals.value.waiting) return waitingTotals(items.value)
  if (scope.value === 'requote' && open.value?.requote) return waitingTotals(items.value, 'requote')
})
const models = computed(() => demandRows(items.value, scope.value, search.value, breakdown.value ? coverage.value : 'all'))
const shown = computed(() => models.value.slice((page.value - 1) * size, page.value * size)
  .map(row => ({ ...row, counts: coverageFor(row, scope.value) })))
const empty = computed(() => {
  if (!items.value.length) return '近 30 天暂无买家发布需求'
  if (search.value.trim()) return '没有符合当前筛选的模型'
  if (breakdown.value && coverage.value !== 'all') return '暂无「' + reasons.value[coverage.value] + '」的需求'
  return '暂无「' + labels[scope.value] + '」的需求'
})

watch(scope, () => { coverage.value = 'all' })
watch([search, scope, coverage], () => { page.value = 1 })
watch(refresh, async (_, __, cleanup) => {
  const controller = new AbortController()
  cleanup(() => controller.abort())
  failed.value = false
  loading.value = true
  try {
    const next = await getDemandMatches({ silent: true, signal: controller.signal })
    if (controller.signal.aborted) return
    report.value = next
    if (!open.value && scope.value in openMetrics) scope.value = 'responded'
    page.value = Math.min(page.value, Math.max(1, Math.ceil(models.value.length / size)))
  } catch {
    if (!controller.signal.aborted) failed.value = true
  } finally {
    if (!controller.signal.aborted) loading.value = false
  }
}, { immediate: true })
</script>

<template>
  <section class="matches" aria-label="买家需求撮合">
    <div class="matches__line">
      <strong>近 30 天发布的需求</strong>
      <a-button size="small" :loading="loading" @click="refresh++">{{ failed ? '重试' : '刷新' }}</a-button>
    </div>
    <p v-if="loading" role="status">正在读取需求和回应…</p>
    <a-alert v-else-if="failed" type="error">需求撮合数据读取失败</a-alert>
    <template v-else-if="report">
      <p>{{ beijingShort(report.from) }} 至 {{ beijingShort(report.as_of) }}（北京时间）</p>
      <div class="matches__totals">
        <button v-for="(label, key) in demandMetrics" :key="key" type="button" :aria-pressed="scope === key" @click="scope = key">
          {{ label }}
          <b>{{ formatNumber(totals[key]) }}</b>
        </button>
      </div>
      <div v-if="open" class="matches__open" role="group" aria-label="进行中、已回应且未成交">
        <span>进行中、已回应且未成交</span>
        <button v-for="(label, key) in openMetrics" :key="key" type="button" :aria-pressed="scope === key" @click="scope = key">
          {{ label }} <b>{{ formatNumber(open[key]) }}</b>
        </button>
      </div>
      <div class="matches__line">
        <strong>{{ labels[scope] }} · {{ models.length }} 个模型</strong>
        <a-select v-if="breakdown" v-model="coverage" :aria-label="'筛选' + gap + '需求'" size="small">
          <a-option value="all">全部{{ gap }}需求</a-option>
          <a-option v-for="(label, key) in reasons" :key="key" :value="key">{{ label }} · {{ formatNumber(breakdown[key]) }}</a-option>
        </a-select>
        <a-input v-model="search" allow-clear placeholder="查找模型" aria-label="查找需求模型" size="small" />
      </div>
      <p v-if="!breakdown && ((scope === 'waiting' && totals.waiting) || (scope === 'requote' && open?.requote))" role="status">暂时没有报价匹配明细，仅展示撮合总数。</p>
      <div class="matches__grid matches__header" :class="{ 'matches__coverage': breakdown }">
        <span>模型</span>
        <template v-if="breakdown">
          <span>{{ gap }}</span>
          <span v-for="(label, key) in reasons" :key="key" :class="{ focus: coverage === key }">{{ label }}</span>
        </template>
        <template v-else-if="showResponses">
          <span>已获回应</span><span>{{ openMetrics.quoted }}</span><span>{{ openMetrics.requote }}</span><span>结束未成交</span><span>回应后成交</span>
        </template>
        <template v-else>
          <span>发布</span><span>待首次回应</span><span>结束未回应</span><span>已获回应</span><span>回应后成交</span>
        </template>
        <span>联查</span>
      </div>
      <div v-for="row in shown" :key="row.model_code" class="matches__grid matches__row" :class="{ 'matches__coverage': breakdown }">
        <b>{{ row.model_code }}</b>
        <template v-if="breakdown && row.counts">
          <span><small>{{ gap }}</small>{{ formatNumber(scope === 'requote' ? row.requote : row.waiting) }}</span>
          <span v-for="(label, key) in reasons" :key="key" :class="{ focus: coverage === key }">
            <small>{{ label }}</small>{{ formatNumber(row.counts[key]) }}
          </span>
        </template>
        <template v-else-if="showResponses && row.quoted != null && row.requote != null">
          <span><small>已获回应</small>{{ formatNumber(row.responded) }}</span>
          <span><small>{{ openMetrics.quoted }}</small>{{ formatNumber(row.quoted) }}</span>
          <span><small>{{ openMetrics.requote }}</small>{{ formatNumber(row.requote) }}</span>
          <span><small>结束未成交</small>{{ formatNumber(row.responded - row.charged - row.quoted - row.requote) }}</span>
          <span><small>回应后成交</small>{{ formatNumber(row.charged) }}</span>
        </template>
        <template v-else>
          <span><small>发布</small>{{ formatNumber(row.published) }}</span>
          <span><small>待首次回应</small>{{ formatNumber(row.waiting) }}</span>
          <span><small>结束未回应</small>{{ formatNumber(row.published - row.responded - row.waiting) }}</span>
          <span><small>已获回应</small>{{ formatNumber(row.responded) }}</span>
          <span><small>回应后成交</small>{{ formatNumber(row.charged) }}</span>
        </template>
        <div class="matches__actions">
          <a-link @click="$emit('inspect', row.model_code)">看供需</a-link>
          <template v-if="breakdown && row.counts">
            <router-link v-if="row.counts.ineligible" :to="reviewLink(row, 'listed')" target="_blank" rel="noopener">查挂牌</router-link>
            <router-link v-if="row.counts.over_budget || row.counts.ready" :to="marketLink(row)" target="_blank" rel="noopener">看市场</router-link>
          </template>
        </div>
      </div>
      <a-empty v-if="!shown.length" :description="empty" />
      <a-pagination v-if="models.length > size" v-model:current="page" :page-size="size" :total="models.length" simple size="small" />
      <template v-if="breakdown">
        <p>按当前供给分类，每份需求只计一次。「{{ reasons.ready }}」表示已有符合预算的挂牌，仍待卖家提交报价。</p>
        <p>无在售价可从「看供需」核对待审、暂停和缺价挂牌。资格不符含自供、验真、账号或线路状态等限制。超预算指没有同一份合格报价满足全部限价。</p>
      </template>
      <template v-else>
        <p v-if="showResponses">已获回应按需求计数。进行中且未成交的需求只要有一份有效报价，就不计入「报价全部失效」。</p>
        <p v-else>每份需求在各项中只计一次。选择「待首次回应」查看当前报价与预算匹配情况。已获回应包含已关闭或到期的需求。</p>
        <p>回应后成交属于已获回应。买家须在需求和回应有效期内按该挂牌的同一价格版本产生扣费。含赠金和自动调用，退款不扣减。</p>
      </template>
    </template>
  </section>
</template>

<style scoped>
.matches { font-size: 13px; line-height: 1.6; color: var(--st-text-1); font-variant-numeric: tabular-nums; }
.matches__line { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 8px; }
.matches__line :deep(.arco-input-wrapper), .matches__line :deep(.arco-select) { width: 185px; }
.matches__line :deep(.arco-select) { margin-left: auto; }
.matches p, .matches__header, .matches__row small { color: var(--st-text-3); font-size: 12px; }
.matches p { margin: 8px 0; }
.matches__totals { display: grid; grid-template-columns: repeat(4, minmax(0,1fr)); gap: 10px; margin: 14px 0 22px; }
.matches__totals button { font: inherit; color: var(--st-text-2); text-align: left; background: transparent; border: 1px solid var(--st-table-line); border-radius: 8px; padding: 12px 16px; cursor: pointer; }
.matches__totals button:hover { border-color: var(--st-primary-fill); }
.matches__totals button[aria-pressed=true] { color: var(--st-primary-fill); border-color: var(--st-primary-fill); background: rgb(var(--primary-1)); }
.matches__totals b { display: block; font-size: 21px; font-weight: 500; }
.matches__open { display: flex; align-items: center; gap: 6px; color: var(--st-text-2); margin: -10px 0 16px; }
.matches__open button { font: inherit; color: inherit; cursor: pointer; border: 1px solid var(--st-table-line); background: transparent; padding: 3px 10px; border-radius: 6px; }
.matches__open button:hover, .matches__open button[aria-pressed=true] { color: var(--st-primary-fill); border-color: var(--st-primary-fill); background: rgb(var(--primary-1)); }
.matches__open b { margin-left: 4px; }
.matches__grid { display: grid; grid-template-columns: minmax(130px,2fr) 65px repeat(4, minmax(72px, 1fr)) 62px; align-items: center; gap: 8px; padding: 10px; overflow-wrap: anywhere; }
.matches__coverage { grid-template-columns: minmax(110px,2fr) repeat(5, minmax(56px, 1fr)) 158px; }
.matches__actions { display: flex; align-items: center; flex-wrap: wrap; gap: 8px; }
.matches__actions a, .matches__coverage .focus { color: var(--st-primary-fill); }
.matches__header { margin-top: 10px; padding-block: 7px; background: var(--st-bg-page); }
.matches__row { border-bottom: 1px solid var(--st-table-line); }
.matches__row small { display: none; }
.matches__row :deep(.arco-link) { font-size: 13px; }
.matches :deep(.arco-pagination) { margin: 12px 0; justify-content: flex-end; }
@media (max-width: 720px) {
  .matches__totals { grid-template-columns: 1fr 1fr; gap: 6px; margin-block: 10px 16px; }
  .matches__totals button { padding: 6px 10px; }
  .matches__totals b { font-size: 16px; }
  .matches__open { display: grid; grid-template-columns: 1fr 1fr; margin-top: 0; }
  .matches__open span { grid-column: 1 / -1; font-size: 12px; }
  .matches__open button { padding-inline: 3px; }
  .matches__line :deep(.arco-input-wrapper), .matches__line :deep(.arco-select) { width: 100%; }
  .matches__header { display: none; }
  .matches__row { grid-template-columns: 1fr 1fr; padding-inline: 0; }
  .matches__row b { grid-column: 1 / -1; }
  .matches__coverage .matches__actions { grid-column: 1 / -1; }
  .matches__row small { display: block; }
  .matches__row :deep(.arco-link) { justify-self: start; padding-inline: 0; }
}
</style>
