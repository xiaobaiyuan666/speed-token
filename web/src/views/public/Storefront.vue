<script setup lang="ts">
import { computed, ref, shallowRef, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { IconSearch } from '@arco-design/web-vue/es/icon'
import { isApiError } from '@/api/errors'
import { getPublicListing, getQuotes } from '@/api/market'
import { getStorefront, type Storefront, type StoreOffer } from '@/api/storefront'
import CopyText from '@/components/CopyText.vue'
import EmptyState from '@/components/EmptyState.vue'
import GradeTag from '@/components/GradeTag.vue'
import PageHeader from '@/components/PageHeader.vue'
import SourceTag from '@/components/SourceTag.vue'
import { useSessionStore } from '@/stores/session'
import { formatMoneyTrim, formatNumber } from '@/utils/format'
import { beijingShort } from '@/utils/keyBudget'
import { kindLabel } from '@/utils/model-kind'
import { VERIFY_STATUS } from '@/utils/status'
import { ppmPct } from '@/utils/trust'
import SellerRecord from './ModelDetail/SellerRecord.vue'
import { reviewedOffer, selectionIssue } from './ModelDetail/record'
import { priceChanges, priceSummary } from './ModelDetail/offerHistory'
import { filterOffers, matchesStore, rateHint, unavailable } from './Storefront/offers'
import StoreBookmarks from './StoreBookmarks.vue'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const sellerRef = computed(() => String(route.params.sellerRef ?? ''))
const shareURL = computed(() => new URL(route.path, location.origin).href)
const store = shallowRef<Storefront>()
const seller = computed(() => store.value?.seller)
const history = computed(() => store.value?.history)
const items = computed(() => store.value?.items ?? [])
const models = computed(() => new Set(items.value.map(item => item.model_code)).size)
const recommended = computed(() => items.value.filter(item => item.featured).length)
const hasPriceRecord = computed(() => items.value.some(item => item.prices.covered_seconds > 0))
const table = ref<HTMLElement>()
const attempt = ref(0)
const error = ref('')
const missing = ref(false)
const query = ref('')
const featured = ref(false)
const page = ref(1)
const pageSize = 12
const filtered = computed(() => filterOffers(items.value, query.value, featured.value))
const shown = computed(() => filtered.value.slice((page.value - 1) * pageSize, page.value * pageSize))
const pending = ref('')
const issue = ref('')
const failedCode = ref('')
let active: AbortController | undefined

function clearFilter() {
  query.value = ''
  featured.value = false
}

watch([query, featured, page], () => { issue.value = '' })
watch([query, featured], () => { page.value = 1 })
watch(page, () => {
  if (table.value && table.value.getBoundingClientRect().top < 0) table.value.scrollIntoView()
}, { flush: 'post' })

// 不复用上一家店铺或另一账号的购买资格。页面切走后，正在核价的请求不能再跳转。
watch([sellerRef, () => session.account?.id, attempt], async ([id], previous, cleanup) => {
  const controller = new AbortController()
  const { signal } = controller
  active = controller
  cleanup(() => controller.abort())
  store.value = undefined
  issue.value = pending.value = error.value = ''
  page.value = 1
  if (id !== previous[0]) clearFilter()
  missing.value = !/^sl_[a-f0-9]{12}$/.test(id)
  if (missing.value) return
  try {
    const result = await getStorefront(id, { signal, silent: true })
    if (signal.aborted) return
    if (result.seller.seller_ref !== id || !result.items.length) {
      missing.value = true
      return
    }
    store.value = result
    if (!recommended.value) featured.value = false
  } catch (e) {
    if (signal.aborted) return
    if (isApiError(e) && e.status === 404) missing.value = true
    else error.value = '暂时无法读取卖家店铺'
  }
}, { immediate: true })

async function inspect(item: StoreOffer) {
  if (!active || pending.value || store.value?.mine || unavailable(item)) return
  const { signal } = active
  issue.value = ''
  pending.value = failedCode.value = item.short_code
  try {
    const opts = { signal, silent: true }
    const [detail, quotes] = await Promise.all([
      getPublicListing(item.short_code, opts), getQuotes(item.model_code, undefined, opts),
    ])
    if (signal.aborted) return
    if (quotes.model_code !== item.model_code || !matchesStore(sellerRef.value, item, detail)) {
      issue.value = '报价已变化，请刷新后核对。'
      return
    }
    const current = quotes.items.find(row => row.short_code === item.short_code)
    issue.value = selectionIssue(current, detail, Date.now())
    if (!issue.value && current) await router.push({
      name: 'model-detail', params: { modelCode: item.model_code }, query: { listing: item.short_code },
      state: { reviewedOffer: reviewedOffer(current) },
    })
  } catch (e) {
    if (!signal.aborted) issue.value = isApiError(e) && e.status === 404 ? '原报价已下架或不可见。' : '暂时无法核对现价，请稍后重试。'
  } finally {
    if (!signal.aborted) pending.value = ''
  }
}
</script>

<template>
  <div class="st-page shop">
    <PageHeader :title="seller?.display_name || '卖家店铺'">
      <template v-if="seller" #title-extra>
        <GradeTag :badge="seller.grade" />
        <a-tag v-if="seller.self_operated" size="small" class="st-tag st-tag--gray">自营</a-tag>
        <a-tag v-if="store?.mine" size="small" class="st-tag st-tag--primary">我的店铺</a-tag>
      </template>
      <template v-if="seller" #description>
        <template v-if="seller.kyc_type === 'enterprise'">企业实名 · </template>
        <template v-else-if="seller.kyc_type === 'individual'">个人实名 · </template>
        {{ models }} 个模型 · {{ items.length }} 份在售报价
      </template>
      <template #extra>
        <StoreBookmarks v-if="store && !store.mine" :seller-ref="store.seller.seller_ref" />
        <router-link v-if="store?.mine && session.sellAccess" to="/sell/profile?tab=store">管理店铺</router-link>
        <CopyText v-if="seller" :text="shareURL" display="分享" title="复制店铺链接" success-text="已复制店铺链接" :mono="false" />
        <router-link to="/sellers">卖家列表</router-link>
        <router-link to="/trust/methodology">等级规则</router-link>
      </template>
    </PageHeader>

    <div v-if="missing || error" class="st-card">
      <EmptyState :title="missing ? '店铺暂无在售报价或不可见' : error">
        <a-button v-if="missing" type="primary" @click="router.push('/hall')">去模型市场</a-button>
        <a-button v-else type="primary" @click="attempt++">重试</a-button>
      </EmptyState>
    </div>
    <a-skeleton v-else-if="!store || !seller || !history" animation><a-skeleton-line :rows="6" /></a-skeleton>
    <template v-else>
      <div class="st-card performance">
        <SellerRecord :record="seller.seller_record" :grade="seller.grade" />
        <section>
          <header>
            <strong>在售报价表现</strong>
            <small>{{ history.from.slice(5) }} 至 {{ beijingShort(history.as_of) }}（北京）</small>
          </header>
          <dl>
            <div><dt>买家请求</dt><dd>{{ formatNumber(history.requests) }}</dd></div>
            <div><dt>限流次数</dt><dd>{{ formatNumber(history.limited) }}</dd></div>
            <div><dt>扣除限流后成功率</dt><dd :class="{ muted: !!rateHint(history) }">{{ rateHint(history) || ppmPct(history.success_rate_ppm) }}</dd></div>
          </dl>
          <template v-if="hasPriceRecord">
            <div>近 30 天 · {{ history.changed_listings }} 份价目有变更 · {{ history.covered_listings }} 份覆盖全期</div>
            <p v-if="history.changed_listings">{{ priceChanges(history) }}</p>
            <p v-else-if="history.covered_listings < items.length">部分报价的价格记录未覆盖全期</p>
          </template>
          <p v-else>近 30 天暂无可核对的价格记录</p>
        </section>
      </div>

      <section ref="table" class="st-card offers">
        <header>
          <strong>在售报价</strong>
          <small>元 / 百万 Token</small>
          <a-checkbox v-if="recommended" v-model="featured" :disabled="!!pending">卖家推荐（{{ recommended }}）</a-checkbox>
          <a-input v-model="query" allow-clear :disabled="!!pending" placeholder="搜索模型或短码" aria-label="搜索模型或短码">
            <template #prefix><IconSearch /></template>
          </a-input>
          <a-button :disabled="!!pending" @click="attempt++">刷新</a-button>
        </header>
        <EmptyState v-if="!filtered.length" compact title="没有匹配的报价">
          <a-button @click="clearFilter">清除筛选</a-button>
        </EmptyState>
        <template v-else>
          <div class="row columns" aria-hidden="true">
            <span>模型 / 挂牌</span><span>输入价</span><span>输出价</span><span>近 30 天价格记录</span><span></span>
          </div>
          <article v-for="item in shown" :key="item.short_code" class="row">
            <div class="model">
              <div><b>{{ item.model_code }}</b> <span class="st-num">@{{ item.short_code }}</span></div>
              <div class="tags">
                <a-tag v-if="item.featured" size="small" class="st-tag st-tag--primary">卖家推荐</a-tag>
                <SourceTag :source="item.source_tag" />
                <small v-if="item.kind !== 'chat'">{{ kindLabel(item.kind) }}</small>
                <small>{{ item.verify_status === 'none' ? '暂无验真' : VERIFY_STATUS[item.verify_status]?.label }}</small>
                <small v-if="item.overhead_bearer === 'buyer'" class="warn">附加提示词另计</small>
              </div>
            </div>
            <div class="price"><span>输入价</span>{{ formatMoneyTrim(item.price_in_micros_per_m) }}</div>
            <div class="price"><span>输出价</span>{{ item.kind === 'chat' ? formatMoneyTrim(item.price_out_micros_per_m) : '不计费' }}</div>
            <div class="changes">{{ priceSummary(item.prices) }}</div>
            <div class="actions">
              <router-link :to="{ name: 'trust-report', params: { shortCode: item.short_code } }">可信报告</router-link>
              <small v-if="store.mine || unavailable(item)">{{ store.mine ? '本人挂牌' : unavailable(item) }}</small>
              <a-button v-else type="outline" size="small" :loading="pending === item.short_code" :disabled="!!pending" @click="inspect(item)">查看报价</a-button>
            </div>
            <div v-if="issue && item.short_code === failedCode" class="notice warn" role="alert">
              {{ issue }} <a-link @click="attempt++">刷新报价</a-link>
            </div>
          </article>
          <a-pagination v-if="filtered.length > pageSize" v-model:current="page" :page-size="pageSize" :total="filtered.length" :disabled="!!pending" simple />
        </template>
      </section>
    </template>
  </div>
</template>

<style scoped>
.shop { min-width: 0; color: var(--st-text-1); font-size: 13px; line-height: 1.55; overflow-wrap: anywhere; }
.shop :deep(.st-page-header__main) { flex-wrap: wrap; min-width: 0; }
.shop :deep(.st-page-title) { white-space: normal; }
.shop :deep(.st-page-header__extra) { gap: 14px; flex: none; }
.shop a { color: var(--st-primary-active); text-decoration: none; }
.shop a:hover { text-decoration: underline; }
header, .tags, .actions { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 10px; }
header strong { font-size: 15px; }
small, p { font-size: 12px; color: var(--st-text-3); }
p { margin: 7px 0 0; }
.performance { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 24px; }
.performance > section + section { border-left: 1px solid var(--st-table-line); padding-left: 24px; }
.performance header { align-items: baseline; justify-content: space-between; }
dl { margin: 13px 0; display: grid; grid-template-columns: 1fr 1fr 1.3fr; gap: 4px; }
dt { color: var(--st-text-2); }
dd, .price { font-variant-numeric: tabular-nums; }
dd { margin: 4px 0 0; font-weight: 600; font-size: 17px; }
.muted { font-size: 13px; color: var(--st-text-3); font-weight: 400; line-height: 24px; }
.offers { container-type: inline-size; scroll-margin-top: 68px; }
.offers header { margin-bottom: 14px; }
.offers header small { margin-right: auto; }
.offers header :deep(.arco-input-wrapper) { width: 230px; }
.row { display: grid; grid-template-columns: minmax(0, 1.35fr) repeat(2, minmax(0, 0.52fr)) minmax(0, 1.4fr) 164px; gap: 8px 16px; align-items: center; padding: 14px 0; }
.columns { font-size: 12px; padding: 7px 0; }
.columns, .changes { color: var(--st-text-2); }
.columns span:nth-child(2), .columns span:nth-child(3), .price { text-align: right; }
.price { font-weight: 500; }
.price span { display: none; }
article { border-top: 1px solid var(--st-table-line); }
.model b { font-size: 14px; }
.model .st-num { color: var(--st-text-3); font-size: 12px; }
.tags { margin-top: 5px; gap: 5px 7px; }
.actions { justify-content: flex-end; }
.changes, .columns span:nth-child(4) { padding-left: 14px; }
.warn { color: var(--st-warning); }
.notice { grid-column: 1 / -1; text-align: right; }
.offers :deep(.arco-pagination) { margin-top: 10px; justify-content: center; }
@container (max-width: 880px) {
  .row { grid-template-columns: minmax(0, 1fr) repeat(2, minmax(80px, .55fr)) minmax(0, 1fr) 90px; gap: 8px; }
  .changes, .columns span:nth-child(4) { padding-left: 6px; }
}
@container (max-width: 660px) {
  .row { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .columns { display: none; }
  .model, .changes, .actions { grid-column: 1 / -1; }
  .changes { padding: 0; font-size: 12px; }
  .price { text-align: left; }
  .price span { display: block; font-weight: 400; font-size: 12px; color: var(--st-text-3); }
  .actions { justify-content: space-between; }
}
@container (max-width: 600px) {
  .offers header :deep(.arco-input-wrapper) { flex: 1 1 calc(100% - 86px); min-width: 0; }
  .offers header :deep(.arco-checkbox) { font-size: 12px; padding: 0; }
}
@media(max-width: 1050px) {
  .performance { grid-template-columns: minmax(0, 1fr); gap: 16px; }
  .performance > section + section { border: none; border-top: 1px solid var(--st-table-line); padding: 14px 0 0; }
}
@media(max-width: 420px) {
  dt { font-size: 12px; }
  .shop :deep(.st-page-header__extra) { gap: 8px; font-size: 12px; }
}
</style>
