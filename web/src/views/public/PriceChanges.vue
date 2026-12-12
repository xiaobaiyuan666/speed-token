<script setup lang="ts">
/**
 * 涨价预告（路由 /price-changes，游客可看）：GET /api/market/price-changes。
 * 列出在售挂牌已排好、尚未生效的涨价（默认公示 72 小时，期间仍按原价计费），按生效时间先后；可按模型筛选（?model=）。
 * 近 7 天调用过这些挂牌的买家另收站内信（与邮件，按通知设置）。
 */
import { computed, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import { getUpcomingRaises, type UpcomingRaiseList } from '@/api/price-changes'
import { isApiError } from '@/api/errors'
import { formatTime } from '@/utils/format'
import { priceDiffs, untilText } from '@/utils/price-change'

const route = useRoute()
const router = useRouter()
const PAGE_SIZE = 20
const data = ref<UpcomingRaiseList | null>(null)
const loading = ref(false)
const err = ref('')
const model = ref(typeof route.query.model === 'string' ? route.query.model : '')
const page = ref(Number(route.query.page) > 0 ? Number(route.query.page) : 1)

async function load() {
  loading.value = true
  err.value = ''
  try {
    data.value = await getUpcomingRaises({ model: model.value.trim(), page: page.value, page_size: PAGE_SIZE }, { silent: true })
  } catch (e) {
    err.value = isApiError(e) ? e.display : '加载失败'
  } finally {
    loading.value = false
  }
}
function sync() {
  const q: Record<string, string> = {}
  if (model.value.trim()) q.model = model.value.trim()
  if (page.value > 1) q.page = String(page.value)
  router.replace({ query: q })
  load()
}
function onModel() {
  page.value = 1
  sync()
}
function onPage(p: number) {
  page.value = p
  sync()
}
load()
const items = computed(() => data.value?.items ?? [])
</script>

<template>
  <div class="st-page pcx">
    <PageHeader description="卖家已登记、尚未生效的涨价。涨价公示期内仍按原价计费；如需更换，可在模型详情里看其他卖家的报价。" />

    <div class="st-card pcx__bar">
      <a-input-search v-model="model" class="pcx__model" placeholder="按模型筛选，如 gpt-4o" allow-clear @search="onModel" @press-enter="onModel" @clear="onModel" />
    </div>

    <div class="st-card">
      <a-spin :loading="loading" class="pcx__spin">
        <EmptyState v-if="err" title="加载失败" :description="err"><a-button type="primary" @click="load">重试</a-button></EmptyState>
        <EmptyState v-else-if="!loading && !items.length" compact title="暂无即将生效的涨价" description="卖家登记涨价后会在这里公示" />
        <div v-else class="pcx__list">
          <div v-for="it in items" :key="it.short_code + it.effective_from" class="pcx__item">
            <div class="pcx__top">
              <router-link :to="`/hall/${encodeURIComponent(it.model_code)}`" class="pcx__model-name">{{ it.model_name }}</router-link>
              <router-link :to="`/trust/${encodeURIComponent(it.short_code)}`" class="pcx__lst">{{ it.short_code }}</router-link>
              <a-tag v-if="it.self_operated" size="small" class="st-tag st-tag--gray">自营</a-tag>
              <span class="pcx__when">
                {{ formatTime(it.effective_from, 'YYYY-MM-DD HH:mm') }} 起 · <b>{{ untilText(it.effective_from) }}</b>
              </span>
            </div>
            <div class="pcx__diffs">
              <span v-for="d in priceDiffs(it.current, it.next)" :key="d.label" class="pcx__diff" :class="{ 'is-up': d.up }">
                {{ d.label }} ¥{{ d.from }} → ¥{{ d.to }}<template v-if="d.pct">（{{ d.pct }}）</template>
              </span>
              <span class="pcx__unit">元 / 百万 tokens · 登记于 {{ formatTime(it.announced_at, 'MM-DD HH:mm') }}</span>
            </div>
          </div>
        </div>
      </a-spin>
      <div v-if="(data?.total ?? 0) > PAGE_SIZE" class="pcx__pager">
        <a-pagination :total="data?.total ?? 0" :current="page" :page-size="PAGE_SIZE" size="small" simple @change="onPage" />
      </div>
    </div>
  </div>
</template>

<style scoped>
.pcx { min-width: 0; }
.pcx__bar { display: flex; justify-content: flex-end; }
.pcx__model { width: 260px; max-width: 100%; }
.pcx__spin { display: block; width: 100%; min-height: 80px; }
.pcx__list { display: flex; flex-direction: column; }
.pcx__item { padding: 12px 0; border-bottom: 1px solid var(--st-table-line); min-width: 0; }
.pcx__item:last-child { border-bottom: none; }
.pcx__top { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 10px; }
.pcx__model-name { font-weight: 600; color: var(--st-text-1); text-decoration: none; word-break: break-all; }
.pcx__model-name:hover { color: var(--st-primary-fill); }
.pcx__lst { font-family: var(--st-mono); font-size: 12px; padding: 1px 6px; border-radius: 3px; background: var(--st-bg-page); color: var(--st-primary-fill); text-decoration: none; }
.pcx__when { margin-left: auto; font-size: 12px; color: var(--st-text-3); }
.pcx__when b { color: var(--st-warning, #d46b08); font-weight: 500; }
.pcx__diffs { display: flex; flex-wrap: wrap; gap: 4px 14px; margin-top: 6px; font-size: 13px; }
.pcx__diff { font-variant-numeric: tabular-nums; }
.pcx__diff.is-up { color: var(--st-danger, #cb2634); }
.pcx__unit { font-size: 12px; color: var(--st-text-3); }
.pcx__pager { display: flex; justify-content: flex-end; margin-top: 12px; }
@media (max-width: 640px) {
  .pcx__model { width: 100%; }
  .pcx__when { margin-left: 0; width: 100%; }
}
</style>
