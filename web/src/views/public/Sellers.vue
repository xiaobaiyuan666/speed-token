<script setup lang="ts">
/**
 * 卖家列表（路由 /sellers，游客可看）：GET /api/market/sellers。
 * 只列有在售挂牌的卖家（优选在前）；按等级多选筛选（各等级数 grade_counts 不受筛选影响）、按模型筛选；
 * 每个卖家列出在售挂牌（最多 20 个），点短码进该挂牌的可信报告。筛选条件写进地址栏（?grade=preferred,normal&model=），可分享。
 */
import { computed, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { IconUser, IconUserGroup } from '@arco-design/web-vue/es/icon'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import { afterSaleText } from './ModelDetail/record'
import GradeTag from '@/components/GradeTag.vue'
import ProbeMark from '@/components/ProbeMark.vue'
import StoreBookmarks from './StoreBookmarks.vue'
import { getSellers, type SellerGradeCode, type SellerList } from '@/api/trust'
import { isApiError } from '@/api/errors'
import { formatNumber } from '@/utils/format'
import { GRADE_HELP, GRADE_LABEL, GRADE_ORDER, ppmPct } from '@/utils/trust'

const route = useRoute()
const router = useRouter()

const PAGE_SIZE = 20
const data = ref<SellerList | null>(null)
const loading = ref(false)
const err = ref('')

function parseGrades(v: unknown): SellerGradeCode[] {
  const s = typeof v === 'string' ? v : ''
  return s.split(',').filter((x): x is SellerGradeCode => (GRADE_ORDER as string[]).includes(x))
}
const grades = ref<SellerGradeCode[]>(parseGrades(route.query.grade))
const model = ref(typeof route.query.model === 'string' ? route.query.model : '')
const page = ref(Number(route.query.page) > 0 ? Number(route.query.page) : 1)

let request = 0
async function load() {
  const id = ++request
  loading.value = true
  err.value = ''
  try {
    const result = await getSellers({ grade: grades.value, model: model.value.trim(), page: page.value, page_size: PAGE_SIZE }, { silent: true })
    if (id === request) data.value = result
  } catch (e) {
    if (id !== request) return
    err.value = isApiError(e) ? e.display : '加载失败'
  } finally {
    if (id === request) loading.value = false
  }
}

function sync() {
  const q: Record<string, string> = {}
  if (grades.value.length) q.grade = grades.value.join(',')
  if (model.value.trim()) q.model = model.value.trim()
  if (page.value > 1) q.page = String(page.value)
  router.replace({ query: q })
  load()
}
watch(grades, () => {
  page.value = 1
  sync()
})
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
const counts = computed(() => data.value?.grade_counts ?? {})
</script>

<template>
  <div class="st-page sl">
    <PageHeader description="在售卖家及其等级。等级每日按公开规则以客观指标重算。">
      <template #extra>
        <StoreBookmarks />
        <a-button @click="router.push('/trust/methodology')">等级规则</a-button>
      </template>
    </PageHeader>

    <div class="st-card sl__bar">
      <span class="sl__label">等级：</span>
      <a-checkbox-group v-model="grades" class="sl__grades">
        <a-checkbox v-for="g in GRADE_ORDER" :key="g" :value="g">
          <a-tooltip :content="GRADE_HELP[g]" mini>
            <span>{{ GRADE_LABEL[g] }}<span class="sl__count">{{ counts[g] ?? 0 }}</span></span>
          </a-tooltip>
        </a-checkbox>
      </a-checkbox-group>
      <a-input-search v-model="model" class="sl__model" placeholder="按模型筛选，如 gpt-4o" allow-clear @search="onModel" @press-enter="onModel" @clear="onModel" />
    </div>

    <div class="st-card">
      <a-spin :loading="loading" class="sl__spin">
        <EmptyState v-if="err" title="加载失败" :description="err"><a-button type="primary" @click="load">重试</a-button></EmptyState>
        <EmptyState v-else-if="!loading && !items.length" compact title="没有符合条件的卖家" description="请调整筛选条件" />
        <div v-else class="sl__list">
          <div v-for="s in items" :key="s.seller_ref" class="sl__item">
            <div class="sl__top">
              <router-link class="sl__name" :to="{ name: 'seller-storefront', params: { sellerRef: s.seller_ref } }" title="查看卖家店铺">
                <IconUserGroup v-if="s.kyc_type === 'enterprise'" class="sl__kyc" />
                <IconUser v-else class="sl__kyc" />
                {{ s.display_name || '卖家店铺' }} ›
              </router-link>
              <GradeTag :badge="s.grade" />
              <a-tag v-if="s.self_operated" size="small" class="st-tag st-tag--gray">自营</a-tag>
              <span class="sl__stat">
                {{ s.listing_count }} 个在售挂牌 ·
                <template v-if="s.success_rate_30d_ppm !== null">
                  {{ s.seller_record?.window_days ?? 30 }} 天成功率 <b>{{ ppmPct(s.success_rate_30d_ppm) }}</b> · 请求 {{ formatNumber(s.sample_n_30d) }}
                </template>
                <!-- 买家样本不足时显示近 7 天平台探测的成功率 -->
                <template v-else-if="s.probe_success_rate_7d_ppm != null">
                  7 天探测成功率 <b>{{ ppmPct(s.probe_success_rate_7d_ppm) }}</b><ProbeMark :n="s.probe_n_7d" window="近 7 天" />
                </template>
                <template v-else>{{ s.seller_record?.window_days ?? 30 }} 天成功率 <b>样本不足</b> · 请求 {{ formatNumber(s.sample_n_30d) }}</template>
              </span>
              <span class="sl__stat sl__service">
                <template v-if="s.seller_record?.disputes">{{ s.seller_record.window_days }} 天售后 · {{ afterSaleText(s.seller_record.disputes) }}</template>
                <template v-else>售后暂无统计</template>
              </span>
            </div>
            <div class="sl__listings">
              <router-link v-for="l in s.listings ?? []" :key="l.short_code" :to="`/trust/${encodeURIComponent(l.short_code)}`" class="sl__lst">
                {{ l.model_code }}@{{ l.short_code }}
              </router-link>
              <span v-if="(s.listings?.length ?? 0) < s.listing_count" class="sl__more">等 {{ s.listing_count }} 个</span>
            </div>
          </div>
        </div>
      </a-spin>
      <div v-if="(data?.total ?? 0) > PAGE_SIZE" class="sl__pager">
        <a-pagination :total="data?.total ?? 0" :current="page" :page-size="PAGE_SIZE" size="small" simple @change="onPage" />
      </div>
    </div>
  </div>
</template>

<style scoped>
.sl { min-width: 0; }
.sl__bar { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 16px; }
.sl__label { font-size: 13px; color: var(--st-text-3); }
.sl__grades { display: flex; flex-wrap: wrap; gap: 4px 0; }
.sl__count { margin-left: 4px; font-size: 12px; color: var(--st-text-3); }
.sl__model { width: 240px; max-width: 100%; margin-left: auto; }
.sl__spin { display: block; width: 100%; min-height: 80px; }
.sl__list { display: flex; flex-direction: column; }
.sl__item { padding: 12px 0; border-bottom: 1px solid var(--st-table-line); min-width: 0; }
.sl__item:last-child { border-bottom: none; }
.sl__top { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 10px; }
.sl__name { color: var(--st-primary-active); font-weight: 600; display: inline-flex; align-items: center; gap: 6px; word-break: break-all; text-decoration: none; }
.sl__name:hover { text-decoration: underline; }
.sl__kyc { color: var(--st-text-3); }
.sl__stat { margin-left: auto; font-size: 12px; color: var(--st-text-3); }
@media (min-width: 961px) { .sl__service { margin-left: 18px; min-width: 222px; } }
.sl__stat b { color: var(--st-text-1); font-weight: 500; }
.sl__listings { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 8px; }
.sl__lst { font-family: var(--st-mono); font-size: 12px; padding: 1px 6px; border-radius: 3px; background: var(--st-bg-page); color: var(--st-primary-fill); text-decoration: none; word-break: break-all; }
.sl__lst:hover { background: var(--st-primary-light); }
.sl__more { font-size: 12px; color: var(--st-text-3); align-self: center; }
.sl__pager { display: flex; justify-content: flex-end; margin-top: 12px; }
@media (max-width: 640px) {
  .sl__model { width: 100%; margin-left: 0; }
  .sl__stat { margin-left: 0; width: 100%; }
}
</style>
