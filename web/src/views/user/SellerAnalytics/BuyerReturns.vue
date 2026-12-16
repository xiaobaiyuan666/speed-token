<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { getSellerReturns } from '@/api/console/sell-returns'
import type { AnalyticsListing } from '@/api/console/sell-analytics'
import { isApiError } from '@/api/errors'
import { formatNumber } from '@/utils/format'
import { useSessionStore } from '@/stores/session'
import { qualityLink } from '../Quality/links'
import { repeatText } from './analytics'
import { qualityTargets } from './returns'
import { cohortRange, validCohort, type ReturnReport } from '@/api/market-returns'

const props = defineProps<{ days: 7 | 30; model: string; listingId?: string; listings: AnalyticsListing[] }>()
const router = useRouter()
const session = useSessionStore()
const response = ref<ReturnReport>()
const loading = ref(true)
const error = ref('')
const retry = ref(0)
const page = ref(1)
const limit = 6
const shown = computed(() => (response.value?.items ?? []).slice((page.value - 1) * limit, page.value * limit).map(row => ({
  ...row,
  targets: qualityTargets(props.listings, row.model_code),
  metrics: [
    { label: '成交后回访', base: row.buyers, count: row.returned },
    { label: '未完整交付后成交', base: row.interrupted, count: row.recovered },
  ],
})))

watch([() => props.days, () => props.model, () => props.listingId, retry, () => session.account?.id],
  async ([days, model, listing], _, cleanup) => {
    const controller = new AbortController()
    const { signal } = controller
    cleanup(() => controller.abort())
    response.value = undefined
    page.value = 1
    loading.value = true
    error.value = ''
    try {
      const report = await getSellerReturns({ days, model, listing_id: listing }, { silent: true, signal })
      if (signal.aborted) return
      if (!validCohort(report, days, model)) error.value = '回访数据与当前筛选不符，请重新查询。'
      else response.value = report
    } catch (e) {
      if (!signal.aborted) error.value = isApiError(e) ? e.display : '暂时无法读取回访记录。'
    } finally {
      if (!signal.aborted) loading.value = false
    }
  }, { immediate: true })
</script>

<template>
  <section class="returns" :class="{ compact: listingId }" aria-label="买家回访">
    <div v-if="loading" role="status">正在查询买家回访…</div>
    <a-alert v-else-if="error" type="error">{{ error }} <a-link @click="retry++">重试</a-link></a-alert>
    <template v-else-if="response">
      <header>
        <strong>{{ days }} 天回访</strong>
        <span>基准期 {{ cohortRange(response.from, response.to, days) }}（北京时间）</span>
        <details>
          <summary>统计口径</summary>
          <p>从基准期内首笔成交的次日起，{{ days }} 天内再次成交算回访。遇到未完整交付的买家另计，从基准期内首次未完整交付的调用结束后，统计至第 {{ days }} 天结束，含当天后续成交。</p>
          <p>只统计本店同模型。两组买家可重合，不同模型的人数不能相加。不足 5 人时标记为样本少。</p>
          <p>成交需完整交付且扣除退款后仍有支出，含赠金。排除自购、探针、平台拦截和客户端断开。</p>
        </details>
        <span v-if="listingId">以本挂牌为起点，后续成交统计本店同模型的全部挂牌。</span>
      </header>
      <div v-if="!shown.length" class="empty">基准期内暂无符合条件的买家。</div>
      <template v-else>
        <div class="grid columns" aria-hidden="true">
          <span>模型</span><span>成交后回访</span><span>其中回到原挂牌</span><span>未完整交付后成交</span><span>挂牌质量</span>
        </div>
        <article v-for="r in shown" :key="r.model_code" class="grid" :aria-label="r.model_code">
          <b class="model" :title="r.display_name">{{ r.model_code }}</b>
          <div v-for="(m, i) in r.metrics" :key="m.label" class="metric" :class="{ recovery: i }">
            <span class="label">{{ m.label }}</span>
            <span class="value">
              <template v-if="m.base">
                <strong>{{ repeatText({ paid: m.base, repeat: m.count }) }}</strong>
                <span>{{ formatNumber(m.count) }} / {{ formatNumber(m.base) }} 人</span>
                <small v-if="m.base < 5">样本少</small>
              </template>
              <span v-else>—</span>
            </span>
          </div>
          <div class="metric original">
            <span class="label">其中回到原挂牌</span>
            <span>{{ r.returned ? formatNumber(r.same_listing) + ' 人' : '—' }}</span>
          </div>
          <div v-if="!listingId" class="quality">
            <router-link v-if="r.targets.length === 1" :to="qualityLink(r.targets[0].listing_id)">查看质量</router-link>
            <a-dropdown v-else-if="r.targets.length > 1" trigger="click" @select="router.push(qualityLink(String($event)))">
              <a-link>选择挂牌</a-link>
              <template #content>
                <a-doption v-for="l in r.targets" :key="l.listing_id" :value="l.listing_id">{{ l.asset_name }} · @{{ l.short_code }}</a-doption>
              </template>
            </a-dropdown>
            <span v-else>—</span>
          </div>
        </article>
        <a-pagination v-if="response.items.length > limit" v-model:current="page" :total="response.items.length" :page-size="limit" simple size="small" />
      </template>
    </template>
  </section>
</template>

<style scoped>
.returns { container-type: inline-size; color: var(--st-text-2); background: var(--st-bg-card); font-size: 13px; border: 1px solid var(--st-table-line); border-radius: 6px; margin: 10px 0 14px; padding: 12px 14px; line-height: 1.6; overflow-wrap: anywhere; }
header { display: flex; align-items: baseline; gap: 4px 12px; flex-wrap: wrap; margin-bottom: 8px; }
header > span, .columns, .label { font-size: 12px; color: var(--st-text-3); }
summary, a { color: rgb(var(--primary-6)); cursor: pointer; }
p { margin: 5px 0 0; }
strong, b { color: var(--st-text-1); font-weight: 600; }
.grid { display: grid; grid-template-columns: minmax(110px, 1fr) minmax(160px, 1.1fr) minmax(100px, 0.7fr) minmax(160px, 1.1fr) 76px; align-items: center; gap: 6px 12px; padding: 8px 0; font-variant-numeric: tabular-nums; }
article { border-top: 1px solid var(--st-table-line); }
.grid:last-child { padding-bottom: 0; }
@container (width > 760px) {
  .label { position: absolute; clip-path: inset(50%); width: 1px; height: 1px; overflow: hidden; }
}
.value { display: inline-flex; align-items: baseline; gap: 2px 8px; flex-wrap: wrap; }
.recovery { order: 1; }
.quality { order: 2; }
small { font-size: 12px; color: var(--st-warning); }
@container (max-width: 760px) {
  .columns { display: none; }
  article.grid { grid-template-columns: minmax(0,1fr) auto; }
  .quality { order: 0; grid-area: 1/2; }
  .metric { display: flex; align-items: baseline; justify-content: space-between; flex-wrap: wrap; gap: 2px 8px; grid-column: 1 / -1; }
  .compact .model { display: none; }
}
</style>
