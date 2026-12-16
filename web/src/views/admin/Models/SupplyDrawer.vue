<script setup lang="ts">
import { computed, ref, shallowRef, watch } from 'vue'
import { getMarketSupply, type SupplyReport } from '@/api/admin/models'
import { formatNumber, formatTime } from '@/utils/format'
import { filterSupply, hasSignal, marketLink, reviewLink, supplyOrder, supplyScopes, supplySummary, type SupplyScope } from './supply'
import WatchOutcomes from './WatchOutcomes.vue'
import DemandMatches from './DemandMatches.vue'
import DeliveryReport from './DeliveryReport.vue'
import RecoveryReport from './RecoveryReport.vue'
import ReturnReport from './ReturnReport.vue'

const visible = defineModel<boolean>('visible', { default: false })
const emit = defineEmits<{ onboard: [code: string] }>()
const report = shallowRef<SupplyReport>()
const loading = ref(false)
const error = ref('')
const refresh = ref(0)
const view = ref<'supply' | 'outcomes' | 'demands' | 'delivery'>('supply')
const resultView = ref<'delivery' | 'returns' | 'recovery'>('delivery')
const search = ref('')
const inspected = ref('')
const scope = ref<SupplyScope>('all')
const onlySignal = ref(false)
const page = ref(1)
const size = 10

const rows = computed(() => report.value?.items ?? [])
const summary = computed(() => supplySummary(rows.value))
const filtered = computed(() => {
  const matches = filterSupply(rows.value, scope.value, onlySignal.value, search.value)
  return inspected.value ? matches.filter(row => row.model_code === inspected.value) : matches
})
const shown = computed(() => filtered.value.slice((page.value - 1) * size, page.value * size))
const empty = computed(() => {
  if (inspected.value && !rows.value.some(row => row.model_code === inspected.value)) return '当前启用目录中已没有这个模型'
  return rows.value.length ? '没有符合当前筛选的模型' : '暂无启用模型'
})
watch([search, scope, onlySignal], () => { page.value = 1 })

watch([visible, refresh], async ([open], _, cleanup) => {
  if (!open) {
    view.value = 'supply'
    resultView.value = 'delivery'
    inspected.value = ''
    return
  }
  const controller = new AbortController()
  cleanup(() => controller.abort())
  loading.value = true
  error.value = ''
  try {
    const result = await getMarketSupply({ silent: true, signal: controller.signal })
    if (controller.signal.aborted) return
    // 升级期间旧接口只有在售数量，无法据此判断验真状态。
    if (result.items.some(r => r.verified_sellers == null || r.verified_quotes == null || r.rechecking == null)) {
      report.value = undefined
      error.value = '暂时没有验真统计，请更新服务后重试'
      return
    }
    report.value = { ...result, items: result.items.slice().sort(supplyOrder) }
    page.value = Math.min(page.value, Math.max(1, Math.ceil(filtered.value.length / size)))
  } catch (e) {
    if (controller.signal.aborted) return
    report.value = undefined
    error.value = (e as { display?: string }).display || '市场供需读取失败'
  } finally {
    if (!controller.signal.aborted) loading.value = false
  }
})

function showGroup(group: SupplyScope = 'all') {
  inspected.value = ''
  search.value = ''
  scope.value = group
  onlySignal.value = group === 'none'
  page.value = 1
}

function inspectSupply(model: string) {
  showGroup()
  inspected.value = model
  search.value = model
  view.value = 'supply'
  refresh.value++
}
</script>

<template>
  <a-drawer v-model:visible="visible" title="市场供需" width="min(960px, 100vw)" :mask-closable="false" :footer="false" unmount-on-close>
    <a-radio-group v-model="view" type="button" class="supply__view" aria-label="市场供需视图">
      <a-radio value="supply">模型供需</a-radio>
      <a-radio value="outcomes">提醒后成交</a-radio>
      <a-radio value="demands">需求撮合</a-radio>
      <a-radio value="delivery">调用结果</a-radio>
    </a-radio-group>
    <div v-if="view === 'delivery'" class="supply__results" role="group" aria-label="结果分析">
      <button type="button" :aria-pressed="resultView === 'delivery'" @click="resultView = 'delivery'">调用交付</button>
      <button type="button" :aria-pressed="resultView === 'recovery'" @click="resultView = 'recovery'">线路恢复</button>
      <button type="button" :aria-pressed="resultView === 'returns'" @click="resultView = 'returns'">买家复购</button>
    </div>
    <KeepAlive>
      <WatchOutcomes v-if="view === 'outcomes'" @inspect="inspectSupply" />
      <DemandMatches v-else-if="view === 'demands'" @inspect="inspectSupply" />
      <RecoveryReport v-else-if="view === 'delivery' && resultView === 'recovery'" />
      <ReturnReport v-else-if="view === 'delivery' && resultView === 'returns'" @inspect="inspectSupply" />
      <DeliveryReport v-else-if="view === 'delivery'" @inspect="inspectSupply" />
    </KeepAlive>
    <div v-if="view === 'supply'" class="supply">
      <div class="supply__line">
        <div v-if="report && !loading" class="supply__totals">
          <button type="button" @click="showGroup('multiple')">多卖家覆盖 <b>{{ summary.coverage }}</b>（{{ summary.multiple }} / {{ rows.length }} 个启用模型）</button>
          <button type="button" @click="showGroup('none')">有扣费或自选、暂无已验真报价 <b>{{ summary.gaps }}</b> 个</button>
        </div>
        <span v-else>{{ loading ? '正在读取市场供需…' : error }}</span>
        <a-button size="small" :loading="loading" @click="refresh++">{{ error ? '重试' : '刷新' }}</a-button>
      </div>
      <template v-if="report && !loading">
        <div class="supply__filters">
          <a-input v-model="search" allow-clear placeholder="模型名 / 展示名" aria-label="查找模型" @update:model-value="inspected = ''" />
          <a-select v-model="scope" aria-label="供给范围">
            <a-option v-for="(label, value) in supplyScopes" :key="value" :value="value">{{ label }}</a-option>
          </a-select>
          <a-checkbox v-model="onlySignal">只看有扣费或自选</a-checkbox>
          <a-link v-if="scope !== 'all' || search || onlySignal" @click="showGroup()">重置</a-link>
        </div>
        <div class="supply__note">
          按价格已生效、验真通过的在售报价统计卖家数，含自营。给买家发提醒时还会排除其自有供给。<br>
          {{ report.from }} 至 {{ report.to }}（北京时间）扣费买家按账号去重，含赠金，退款不扣减，汇总有延迟。自选与扣费人数可能重合。
        </div>
        <div class="supply__grid supply__head">
          <span>模型</span><span>已验真报价</span><span>扣费买家</span><span>自选账号</span><span>联查</span>
        </div>
        <div v-for="row in shown" :key="row.model_code" class="supply__grid supply__row">
          <div class="supply__name">
            <b>{{ row.model_code }}</b>
            <small v-if="row.display_name !== row.model_code">{{ row.display_name }}</small>
          </div>
          <div class="supply__quotes">
            <span v-if="row.verified_quotes">{{ row.verified_sellers }} 家 · {{ row.verified_quotes }} 份<span class="supply__mobile">已验真报价</span></span>
            <span v-else :class="{ muted: !hasSignal(row) }">{{ row.quotes ? '暂无已验真报价' : '暂无报价' }}</span>
            <small v-if="row.quotes > row.verified_quotes" class="muted">
              在售有价 {{ row.sellers }} 家 {{ row.quotes }} 份
              <span v-if="row.rechecking"> · 复验中 {{ row.rechecking }}</span>
              <span v-if="row.quotes > row.verified_quotes + row.rechecking"> · 其他待核查 {{ row.quotes - row.verified_quotes - row.rechecking }}</span>
            </small>
          </div>
          <div class="supply__count"><span>扣费买家 </span>{{ formatNumber(row.buyers) }}</div>
          <div class="supply__count"><span>自选账号 </span>{{ formatNumber(row.watchers) }}</div>
          <div class="supply__links">
            <router-link :to="marketLink(row)" target="_blank" rel="noopener">市场</router-link>
            <router-link v-if="row.pending" :to="reviewLink(row, 'pending')" target="_blank" rel="noopener">待审 {{ row.pending }}</router-link>
            <router-link v-if="row.paused" :to="reviewLink(row, 'paused')" target="_blank" rel="noopener">暂停 {{ row.paused }}</router-link>
            <router-link v-if="row.unpriced || row.quotes" :to="reviewLink(row, 'listed')" target="_blank" rel="noopener">
              {{ row.unpriced ? '缺生效价 ' + row.unpriced : '在售挂牌' }}
            </router-link>
            <a-link v-if="!row.verified_quotes" @click="emit('onboard', row.model_code)">接入进度</a-link>
          </div>
        </div>
        <a-empty v-if="!shown.length" :description="empty" />
        <div class="supply__line supply__foot">
          <span>{{ formatTime(report.as_of, 'MM-DD HH:mm') }} 查询 · 共 {{ filtered.length }} 个模型</span>
          <a-pagination v-if="filtered.length > size" v-model:current="page" :page-size="size" :total="filtered.length" size="small" simple />
        </div>
      </template>
    </div>
  </a-drawer>
</template>

<style scoped>
.supply__view { margin-bottom: 16px; }
.supply__results { display: flex; flex-wrap: wrap; gap: 6px clamp(12px, 4vw, 22px); border-bottom: 1px solid var(--st-table-line); margin-bottom: 14px; }
.supply__results button { background: none; border: 0; border-bottom: 2px solid transparent; font: inherit; color: var(--st-text-2); cursor: pointer; padding: 0 2px 8px; }
.supply__results button[aria-pressed="true"] { color: var(--st-primary-fill); border-color: currentColor; }
.supply { color: var(--st-text-1); font-size: 13px; line-height: 1.6; }
.supply__line, .supply__links, .supply__filters { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 12px; }
.supply__line { justify-content: space-between; }
.supply__totals { display: flex; flex-wrap: wrap; gap: 4px 22px; }
.supply__totals button { font: inherit; text-align: left; color: inherit; background: none; border: none; padding: 0; cursor: pointer; }
.supply__totals b { font-size: 16px; color: var(--st-primary-fill); }
.supply__totals button:hover { text-decoration: underline; }
.supply__filters { margin: 16px 0 10px; }
.supply__filters :deep(.arco-input-wrapper) { width: 210px; }
.supply__filters :deep(.arco-select) { width: 166px; }
.supply__note, .supply__head, .supply__foot, .supply__name small, .muted { font-size: 12px; color: var(--st-text-3); }
.supply__note { margin-bottom: 14px; }
.supply__grid { display: grid; grid-template-columns: minmax(0, 1fr) 174px 76px 76px minmax(155px, .95fr); align-items: center; gap: 8px; padding: 11px 10px; }
.supply__row { border-bottom: 1px solid var(--st-table-line); }
.supply__head { background: var(--st-bg-page); padding-block: 7px; }
.supply__name { overflow-wrap: anywhere; }
.supply__name small { display: block; }
.supply__count, .supply__quotes { font-variant-numeric: tabular-nums; }
.supply__quotes small { display: block; }
.supply__count span, .supply__mobile { display: none; }
.supply__links { gap: 4px 12px; }
.supply__links a { white-space: nowrap; color: var(--st-primary-fill); text-decoration: none; font-size: 13px; padding: 0; }
.supply__links a:hover { text-decoration: underline; }
.supply__foot { margin-top: 14px; }
@media (max-width: 720px) {
  .supply__view :deep(.arco-radio-button-content) { padding-inline: 7px; font-size: 13px; }
  .supply__head { display: none; }
  .supply__filters :deep(.arco-input-wrapper) { width: 100%; }
  .supply__row { grid-template-columns: 1fr 1fr; gap: 5px; padding-inline: 0; }
  .supply__name, .supply__links { grid-column: 1 / -1; }
  .supply__quotes { grid-column: 1 / -1; }
  .supply__mobile { display: inline; }
  .supply__count span { display: inline; color: var(--st-text-3); }
}
@media (max-width: 360px) {
  .supply__view :deep(.arco-radio-button-content) { padding-inline: 4px; font-size: 12px; }
}
</style>
