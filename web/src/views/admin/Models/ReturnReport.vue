<script setup lang="ts">
import { computed, ref, shallowRef, watch } from 'vue'
import { getMarketReturns } from '@/api/admin/models'
import { formatNumber } from '@/utils/format'
import { cohortRange, validReturns, type ReturnDays, type ReturnReport } from '@/api/market-returns'
import { reviewLink } from './supply'
import { rate } from './delivery'
import { returnRows, returnScopes, smallSample, type ReturnScope } from './returns'

defineEmits<{ inspect: [code: string] }>()
const report = shallowRef<ReturnReport>()
const days = ref<ReturnDays>(7)
const refresh = ref(0)
const loading = ref(false)
const failed = ref(false)
const scope = ref<ReturnScope>('all')
const search = ref('')
const page = ref(1)
const size = 8
const models = computed(() => returnRows(report.value?.items ?? [], scope.value, search.value))
const shown = computed(() => models.value.slice((page.value - 1) * size, page.value * size))
watch([scope, search, days], () => { page.value = 1 })

watch([days, refresh], async ([period], _, cleanup) => {
  const controller = new AbortController()
  cleanup(() => controller.abort())
  failed.value = false
  loading.value = true
  try {
    const next = await getMarketReturns(period, { silent: true, signal: controller.signal })
    if (controller.signal.aborted) return
    if (!validReturns(next, period)) {
      failed.value = true
      return
    }
    report.value = next
    page.value = Math.min(page.value, Math.max(1, Math.ceil(models.value.length / size)))
  } catch {
    if (!controller.signal.aborted) failed.value = true
  } finally {
    if (!controller.signal.aborted) loading.value = false
  }
}, { immediate: true })
</script>

<template>
  <section class="returns" aria-label="模型复购分析">
    <div class="returns__line">
      <a-radio-group v-model="days" size="small" type="button" aria-label="复购观察期">
        <a-radio :value="7">7 日复购</a-radio>
        <a-radio :value="30">30 日复购</a-radio>
      </a-radio-group>
      <a-button size="small" :loading="loading" @click="refresh++">{{ failed ? '重试' : '刷新' }}</a-button>
    </div>
    <p v-if="loading" role="status">正在核对成交与复购…</p>
    <a-alert v-else-if="failed" type="error">暂时无法读取复购分析，请重试</a-alert>
    <template v-else-if="report">
      <p>基准期 {{ cohortRange(report.from, report.to, days) }}（北京时间）。按期内首笔成交，观察次日起 {{ days }} 天内同模型复购。</p>
      <a-empty v-if="!report.items.length" description="这段基准期暂无可统计的买家记录" />
      <template v-else>
        <div class="returns__line">
          <a-select v-model="scope" size="small" aria-label="筛选复购结果">
            <a-option v-for="(label, key) in returnScopes" :key="key" :value="key">{{ label }}</a-option>
          </a-select>
          <a-input v-model="search" allow-clear size="small" placeholder="模型名 / 展示名" aria-label="查找复购模型" />
          <small>{{ models.length }} 个模型</small>
        </div>
        <div class="returns__grid returns__head">
          <span>模型</span>
          <span>复购 / 成交</span>
          <span>未复购</span>
          <span>复购去向（人）</span>
          <span>失败后成交</span>
          <span>联查</span>
        </div>
        <div v-for="row in shown" :key="row.model_code" class="returns__grid returns__row">
          <div class="returns__name">
            <b>{{ row.model_code }}</b>
            <small v-if="row.display_name !== row.model_code">{{ row.display_name }}</small>
          </div>
          <div>
            <small class="mobile">复购 / 成交</small>
            <b>{{ rate(row.returned, row.buyers) }}</b>
            <small v-if="row.buyers">{{ formatNumber(row.returned) }} / {{ formatNumber(row.buyers) }} 人</small>
            <small v-if="smallSample(row.buyers)" class="returns__small">样本少</small>
          </div>
          <div>
            <small class="mobile">未复购</small>
            {{ row.buyers ? formatNumber(row.missed) + ' 人' : '—' }}
          </div>
          <div class="returns__where">
            <template v-if="row.returned">
              <div class="returns__bar" aria-hidden="true">
                <i :style="{ flexGrow: row.original }"></i><i :style="{ flexGrow: row.alternative }"></i><i :style="{ flexGrow: row.changed }"></i>
              </div>
              <div class="returns__keys">
                <span>原挂牌 {{ formatNumber(row.original) }}</span>
                <span>原卖家其他挂牌 {{ formatNumber(row.alternative) }}</span>
                <span>仅其他卖家 {{ formatNumber(row.changed) }}</span>
              </div>
            </template>
            <small v-else>{{ row.buyers ? '暂无复购' : '暂无基准成交' }}</small>
          </div>
          <div>
            <small class="mobile">失败后成交</small>
            <b>{{ rate(row.recovered, row.interrupted) }}</b>
            <small v-if="row.interrupted">{{ formatNumber(row.recovered) }} / {{ formatNumber(row.interrupted) }} 人</small>
            <small v-if="smallSample(row.interrupted)" class="returns__small">样本少</small>
          </div>
          <div class="returns__links">
            <a-link @click="$emit('inspect', row.model_code)">看供需</a-link>
            <router-link :to="reviewLink(row, 'listed')" target="_blank" rel="noopener">查挂牌</router-link>
          </div>
        </div>
        <a-empty v-if="!shown.length" description="没有符合筛选条件的模型" />
        <a-pagination v-if="models.length > size" v-model:current="page" :page-size="size" :total="models.length" simple size="small" />
        <p>人数按模型去重。失败后成交单列，含当天后续成交，买家可能与复购组重叠。分母不足 5 人时标记样本少。</p>
        <details>
          <summary>统计口径</summary>
          <p>成交只计有明确挂牌和卖家的完整交付，扣除已退给买家的金额后仍有支出，含赠金。排除自购和探针。每位买家均已观察满 {{ days }} 天。</p>
          <p>复购买家按是否回到原挂牌、原卖家的其他挂牌、仅在其他卖家成交依次归组，每人只计一次。未复购只表示观察期内没有再次成交。</p>
          <p>失败组按基准期内首笔未完整交付的调用统计，排除平台拦截和客户端断开。该次调用结束后，买家在当天或随后 {{ days }} 天内成功购买同一模型，即计入失败后成交。</p>
          <p>各模型买家数不能直接相加。复购变化可能同时受价格、供应与买家用量影响。</p>
        </details>
      </template>
    </template>
  </section>
</template>

<style scoped>
.returns { font-size: 13px; line-height: 1.6; color: var(--st-text-1); font-variant-numeric: tabular-nums; }
.returns__line, .returns__links, .returns__keys { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 10px; }
.returns__line :deep(.arco-btn), .returns__line small { margin-left: auto; }
.returns__line :deep(.arco-input-wrapper) { width: 190px; }
.returns__line :deep(.arco-select) { width: 158px; }
.returns p, .returns small, .returns__head { font-size: 12px; color: var(--st-text-3); }
.returns p { margin: 10px 0; }
.returns summary { cursor: pointer; color: var(--st-text-2); }
.returns__grid { display: grid; grid-template-columns: minmax(0, 1fr) 100px 75px minmax(0, 1.8fr) 100px 100px; gap: 9px; align-items: center; padding: 12px 10px; overflow-wrap: anywhere; }
.returns__head { margin-top: 14px; padding-block: 7px; background: var(--st-bg-page); }
.returns__row { border-bottom: 1px solid var(--st-table-line); }
.returns__row b, .returns .returns__small { display: block; }
.returns .returns__small { color: var(--st-warning); }
.returns__bar { display: flex; height: 5px; margin-bottom: 6px; border-radius: 3px; overflow: hidden; }
.returns__keys { font-size: 12px; color: var(--st-text-2); }
.returns__keys span::before { content: ''; display: inline-block; width: 6px; height: 6px; border-radius: 50%; vertical-align: 1px; margin-right: 4px; }
.returns__bar i:first-child, .returns__keys span:first-child::before { background: var(--st-primary-fill); }
.returns__bar i:nth-child(2), .returns__keys span:nth-child(2)::before { background: rgb(var(--cyan-6)); }
.returns__bar i:last-child, .returns__keys span:last-child::before { background: var(--st-text-3); }
.returns__links a { color: var(--st-primary-fill); text-decoration: none; }
.returns__links a:hover { text-decoration: underline; }
.returns__links :deep(.arco-link) { font-size: inherit; padding-inline: 0; }
.returns :deep(.arco-pagination) { margin-top: 12px; justify-content: flex-end; }
.mobile { display: none; }
@media (max-width: 760px) {
  .returns__line :deep(.arco-input-wrapper) { flex: 1; min-width: 130px; }
  .returns__line :deep(.arco-select) { width: 144px; }
  .returns__line small, .returns__head { display: none; }
  .returns__row { grid-template-columns: repeat(3, minmax(0, 1fr)); padding-inline: 0; align-items: start; }
  .returns__name, .returns__where, .returns__links { grid-column: 1 / -1; }
  .returns__where { grid-row: 3; }
  .returns__links { gap: 20px; }
  .mobile { display: block; }
}
</style>
