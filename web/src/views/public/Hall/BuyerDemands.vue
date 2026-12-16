<script setup lang="ts">
import { computed, ref, shallowRef, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { closeDemand, getDemand, listDemands, publishDemand, type BuyerDemand, type DemandAlternative, type DemandList, type DemandOffer } from '@/api/console/buy-demands'
import { getPublicListing, getQuotes, type MarketCatalogRow, type QuoteRow, type Quotes } from '@/api/market'
import { useSessionStore } from '@/stores/session'
import { formatMoneyTrim } from '@/utils/format'
import { beijingShort } from '@/utils/keyBudget'
import { errMsg } from '../Login/helpers'
import QuoteEstimator from '../ModelDetail/QuoteEstimator.vue'
import { selectionIssue } from '../ModelDetail/record'
import DemandReceipt from './DemandReceipt.vue'
import DemandUsage from './DemandUsage.vue'
import { comparableAlternatives, comparableOffers, demandInput, inactiveText, offerIssue, offerSummary, sameAlternative } from './demands'

const props = defineProps<{ modelCode?: string; kind?: BuyerDemand['kind']; maxOutput?: number | null; catalog?: MarketCatalogRow[] }>()
const emit = defineEmits<{ quote: [short: string, quotes: Quotes, focus: boolean] }>()
const session = useSessionStore()
const route = useRoute()
const router = useRouter()

// URL 只标记当前查看的需求。账号、单价和卖家响应每次都从接口读取。
const entry = computed(() => {
  const id = route.query.demand
  if (route.name === 'hall' && !props.modelCode) return id === 'mine' ? id : ''
  return route.name === 'model-detail' && props.modelCode && typeof id === 'string' && (id === 'new' || id.startsWith('dmd_')) ? id : ''
})
const mine = computed(() => entry.value === 'mine')
const title = computed(() => mine.value ? '我的需求' : entry.value === 'new' ? '发布需求' : '需求详情')
const model = ref('')
const input = ref('')
const output = ref('')
const draft = computed(() => props.modelCode && props.kind ? demandInput(props.modelCode, props.kind, input.value, output.value) : null)
const list = shallowRef<DemandList>()
const current = shallowRef<BuyerDemand>()
const comparison = shallowRef<{ rows: QuoteRow[]; market: boolean; excluded: number; truncated?: boolean }>()
const hasOffers = computed(() => current.value?.offers.some(o => o.active))
const page = ref(1)
const size = 8
const shown = computed(() => list.value?.items.slice((page.value - 1) * size, page.value * size) ?? [])
const status = { open: '进行中', closed: '已关闭', expired: '已到期' }
const options = computed(() => props.catalog?.map(row => row.model_code))
const refresh = ref(0)
const loading = ref(false)
const pending = ref('')
const error = ref('')
const confirming = ref(false)
const canCreate = ref(false)
let active: AbortController | undefined

function setEntry(id?: string) {
  return router.replace({ path: route.path, query: { ...route.query, demand: id }, hash: route.hash })
}

watch([entry, () => props.modelCode, () => session.account?.id, () => session.loggedIn, refresh], async (_, __, cleanup) => {
  list.value = undefined
  current.value = undefined
  comparison.value = undefined
  canCreate.value = confirming.value = false
  pending.value = error.value = input.value = output.value = model.value = ''
  page.value = 1
  loading.value = false
  if (!session.loggedIn || !entry.value) return
  const controller = new AbortController()
  active = controller
  const { signal } = controller
  cleanup(() => controller.abort())
  loading.value = true
  try {
    const opts = { silent: true, signal }
    if (mine.value || entry.value === 'new') {
      const result = await listDemands(props.modelCode, opts)
      if (signal.aborted) return
      if (mine.value) list.value = result
      else {
        const open = result.items.find(d => d.model_code === props.modelCode && d.state === 'open')
        if (open) await setEntry(open.id)
        else canCreate.value = true
      }
    } else {
      const item = await getDemand(entry.value, opts)
      if (signal.aborted) return
      if (item.model_code !== props.modelCode || item.id !== entry.value) error.value = '没有找到该模型的需求。'
      else current.value = item
    }
  } catch (e) {
    if (!signal.aborted) error.value = errMsg(e, '暂时无法读取需求')
  } finally {
    if (!signal.aborted) loading.value = false
  }
}, { immediate: true })

async function submit() {
  if (!canCreate.value || !draft.value || pending.value || !active || !session.loggedIn) return
  const { signal } = active
  error.value = ''
  pending.value = 'publish'
  try {
    const item = await publishDemand(draft.value, { signal, silent: true })
    if (signal.aborted) return
    await setEntry(item.id)
  } catch (e) {
    if (!signal.aborted) error.value = errMsg(e, '未能确认发布结果，请刷新查看')
  } finally {
    if (!signal.aborted) pending.value = ''
  }
}

async function finish() {
  if (!current.value || pending.value || !active || !session.loggedIn) return
  const { signal } = active
  error.value = ''
  pending.value = 'close'
  try {
    const item = await closeDemand(current.value.id, { signal, silent: true })
    if (signal.aborted) return
    current.value = item
    confirming.value = false
  } catch (e) {
    if (!signal.aborted) error.value = errMsg(e, '未能确认关闭结果，请刷新查看')
  } finally {
    if (!signal.aborted) pending.value = ''
  }
}

function chooseCompared(short: string) {
  const c = comparison.value
  if (!c?.rows.some(q => q.short_code === short)) return
  const offer = (c.market ? current.value?.alternatives?.items : current.value?.offers)?.find(o => o.short_code === short)
  if (offer) void inspect(c.market, offer)
}

// 不把全站行情混进卖家响应。点选时同时核对展示过的试算价与这次读到的最新价。
async function inspect(market = false, offer?: DemandOffer | DemandAlternative) {
  const d = current.value
  if (!d || d.state !== 'open' || pending.value || !active || !session.loggedIn) return
  if (offer && (market !== ('effective_from' in offer) || ('active' in offer && !offer.active))) return
  const { signal } = active
  pending.value = market ? 'market' : offer && 'id' in offer ? offer.id : 'compare'
  error.value = ''
  try {
    const opts = { signal, silent: true }
    const [latest, quotes, detail] = await Promise.all([
      getDemand(d.id, market ? { ...opts, query: { alternatives: 1 } } : opts), getQuotes(d.model_code, undefined, opts),
      offer ? getPublicListing(offer.short_code, opts).catch(() => null) : undefined,
    ])
    if (signal.aborted) return
    if (latest.id !== d.id || latest.model_code !== d.model_code || quotes.model_code !== d.model_code ||
        latest.kind !== d.kind || props.kind !== d.kind) {
      error.value = '模型或需求已变更，请刷新。'
      return
    }
    current.value = latest
    if (latest.state !== 'open') {
      comparison.value = undefined
      error.value = '需求已结束，请重新发布。'
      return
    }
    if (!offer) {
      const rows = market ? comparableAlternatives(latest, quotes.items) : comparableOffers(latest, quotes.items)
      const total = market ? latest.alternatives?.items.length ?? 0 : latest.offers.length
      comparison.value = { rows, market, excluded: total - rows.length, truncated: latest.alternatives?.truncated }
      return
    }
    if ('effective_from' in offer) {
      const alt = latest.alternatives?.items.find(a => a.short_code === offer.short_code)
      if (!sameAlternative(offer, alt) || !comparableAlternatives(latest, quotes.items).some(q => q.short_code === offer.short_code)) {
        error.value = '这份在售报价已变更或不再符合需求，请刷新后重选。'
        return
      }
    } else error.value = offerIssue(latest, offer, quotes.items)
    if (error.value) return
    if (!detail || detail.model_code !== d.model_code || detail.model_param !== d.model_code + '@' + offer.short_code ||
        (offer.seller_ref && detail.seller_ref !== offer.seller_ref) || detail.verify_status !== 'verified') {
      error.value = '挂牌已变更或暂不可用，请刷新后重选。'
      return
    }
    const now = Date.now()
    const find = (q: QuoteRow) => q.short_code === offer.short_code
    error.value = selectionIssue(quotes.items.find(find), detail, now) ||
      (comparison.value ? selectionIssue(comparison.value.rows.find(find), detail, now) : '')
    if (!error.value && 'effective_from' in offer && detail.prices.find(p => p.current)?.effective_from !== offer.effective_from)
      error.value = '报价版本已更新，请刷新后重选。'
    if (!error.value) emit('quote', offer.short_code, quotes, !!comparison.value)
  } catch (e) {
    if (!signal.aborted) error.value = errMsg(e, '暂时无法确认现价，请重试')
  } finally {
    if (!signal.aborted) pending.value = ''
  }
}
</script>

<template>
  <a-drawer :visible="!!entry" :title="title" :footer="false" width="min(560px, 100vw)" unmount-on-close
    :mask-closable="!pending" :closable="!pending" :esc-to-close="!pending" @cancel="setEntry()">
    <section class="demand">
      <template v-if="session.status === 'guest'">
        <p>登录后可以发布需求、查看卖家报价，收到响应时会有站内信。</p>
        <a-button type="primary" @click="router.push({ path: '/login', query: { mode: 'code', redirect: route.fullPath } })">登录</a-button>
      </template>
      <p v-else-if="!session.loggedIn || loading" role="status">正在读取需求…</p>
      <template v-else>
        <a-alert v-if="error" type="error">
          {{ error }}
          <template #action><a-link @click="refresh++">刷新</a-link></template>
        </a-alert>
        <template v-if="mine && list">
          <div v-if="options?.length" class="demand__create">
            <a-select v-model="model" :options="options" allow-search placeholder="搜索模型" aria-label="搜索要发布需求的模型" />
            <a-button type="primary" :disabled="!model" @click="router.push({ name: 'model-detail', params: { modelCode: model }, query: { demand: 'new' } })">发布需求</a-button>
          </div>
          <div class="demand__line">
            <b>进行中 {{ list.items.filter(d => d.state === 'open').length }} / 20</b>
            <a-button size="small" @click="refresh++">刷新</a-button>
          </div>
          <a-empty v-if="!shown.length" description="暂无需求，可在模型详情中发布" />
          <article v-for="d in shown" :key="d.id">
            <div class="demand__line">
              <strong>{{ d.model_code }}</strong>
              <span :class="{ available: d.state === 'open' }">{{ status[d.state] }}</span>
            </div>
            <p>输入 ≤ {{ formatMoneyTrim(d.max_in_micros_per_m) }}<template v-if="d.kind === 'chat'"> · 输出 ≤ {{ formatMoneyTrim(d.max_out_micros_per_m) }}</template> / 百万 Token</p>
            <div class="demand__line">
              <span>{{ beijingShort(d.created_at) }} 发布 · {{ offerSummary(d) }}</span>
              <router-link :to="{ name: 'model-detail', params: { modelCode: d.model_code }, query: { demand: d.id } }">查看需求</router-link>
            </div>
          </article>
          <p v-if="list.truncated">仅显示前 {{ list.items.length }} 条，进行中的需求优先。</p>
          <a-pagination v-if="list.items.length > size" v-model:current="page" :total="list.items.length" :page-size="size" simple size="small" />
        </template>
        <template v-else-if="current">
          <div class="demand__line">
            <strong>{{ current.model_code }}</strong>
            <span :class="{ available: current.state === 'open' }">{{ status[current.state] }}</span>
          </div>
          <p>输入 ≤ {{ formatMoneyTrim(current.max_in_micros_per_m) }}<template v-if="current.kind === 'chat'"> · 输出 ≤ {{ formatMoneyTrim(current.max_out_micros_per_m) }}</template> / 百万 Token</p>
          <p>{{ beijingShort(current.created_at) }} 发布 · {{ beijingShort(current.closed_at || current.expires_at) }} {{ current.closed_at ? '关闭' : '到期' }}（北京时间）</p>
          <div class="demand__line demand__head">
            <b>{{ offerSummary(current) }}</b>
            <div class="demand__line">
              <a-button v-if="current.state === 'open' && hasOffers" type="primary" size="small"
                :loading="pending === 'compare'" :disabled="!!pending || !kind" @click="inspect()">按用量比价</a-button>
              <a-button size="small" :disabled="!!pending" @click="refresh++">刷新</a-button>
            </div>
          </div>
          <div v-if="current.state === 'open' && !hasOffers" class="demand__wait">
            <p>新报价会通过站内信通知。也可以直接比较符合单价上限的在售报价，需求会继续保留。</p>
            <a-button size="small" type="primary" :loading="pending === 'market'" :disabled="!!pending || !kind" @click="inspect(true)">找预算内的在售报价</a-button>
          </div>
          <QuoteEstimator v-if="comparison" :quotes="comparison.rows" :max-output="maxOutput" :embed="current.kind !== 'chat'"
            :demand="{ model: current.model_code, market: comparison.market, excluded: comparison.excluded, truncated: comparison.truncated, error }"
            :loading="!!pending" @refresh="inspect(comparison.market)" @buy="chooseCompared" @close="comparison = undefined">
            <template #changes>
              <a-link v-if="comparison.market && hasOffers" :disabled="!!pending" @click="inspect()">已有有效响应，比较卖家报价</a-link>
              <a-link v-else-if="!comparison.market && !hasOffers" :disabled="!!pending" @click="inspect(true)">响应均已失效，找预算内的在售报价</a-link>
            </template>
            <template #usage="{ apply }"><DemandUsage :demand="current" @apply="apply" /></template>
          </QuoteEstimator>
          <a-empty v-if="current.state !== 'open' && !current.offers.length" description="没有收到报价" />
          <article v-for="offer in current.offers" :key="offer.id">
            <div class="demand__line">
              <strong>
                <router-link v-if="offer.active && offer.seller_ref" :to="{ name: 'seller-storefront', params: { sellerRef: offer.seller_ref } }" title="查看卖家店铺">{{ offer.seller_name }}</router-link>
                <template v-else>{{ offer.seller_name }}</template>
                · @{{ offer.short_code }}
              </strong>
              <span>{{ beijingShort(offer.created_at) }}</span>
            </div>
            <div class="demand__line">
              <span>输入 {{ formatMoneyTrim(offer.price_in_micros_per_m) }}<template v-if="current.kind === 'chat'"> · 输出 {{ formatMoneyTrim(offer.price_out_micros_per_m) }}</template></span>
              <a-button v-if="current.state === 'open' && offer.active" type="outline" size="small" :loading="pending === offer.id" :disabled="!!pending || !kind" @click="inspect(false, offer)">查看报价</a-button>
              <span v-else>{{ current.state === 'open' ? inactiveText(offer) : '历史报价' }}</span>
            </div>
          </article>
          <p v-if="current.offers.length">响应时的单价仅供比较。缓存和实际调用费用以请求时的计费规则为准。</p>
          <DemandReceipt v-if="current.offers.length" :key="current.id" :id="current.id" />
          <div v-if="confirming" class="demand__line demand__foot">
            <span>关闭后不再接收报价。</span>
            <a-button :disabled="!!pending" @click="confirming = false">取消</a-button>
            <a-button type="primary" status="danger" :loading="!!pending" @click="finish">确认关闭</a-button>
          </div>
          <div v-else class="demand__line demand__foot">
            <router-link :to="{ name: 'hall', query: { demand: 'mine' } }">我的需求</router-link>
            <a-button v-if="current.state === 'open'" :disabled="!!pending" @click="confirming = true">关闭需求</a-button>
            <a-button v-else-if="kind" type="outline" @click="setEntry('new')">重新发布</a-button>
          </div>
        </template>
        <form v-else-if="canCreate && kind" @submit.prevent="submit">
          <strong>{{ modelCode }}</strong>
          <p>填写期望单价上限（元 / 百万 Token），卖家可用符合条件的在售报价响应。</p>
          <label>输入单价上限
            <a-input v-model="input" placeholder="输入单价上限" inputmode="decimal" :disabled="!!pending"><template #prefix>¥</template></a-input>
          </label>
          <label v-if="kind === 'chat'">输出单价上限
            <a-input v-model="output" placeholder="输出单价上限" inputmode="decimal" :disabled="!!pending"><template #prefix>¥</template></a-input>
          </label>
          <p v-if="!draft && (input || output)">请填写大于 0 且不超过 100 万元的单价，最多 6 位小数。</p>
          <p>7 天有效，同一模型限一条进行中的需求。卖家看不到你的身份。发布不下单、不锁价，不修改路由。</p>
          <div class="demand__line demand__foot">
            <router-link :to="{ name: 'hall', query: { demand: 'mine' } }">我的需求</router-link>
            <a-button type="primary" html-type="submit" :disabled="!draft" :loading="!!pending">确认发布</a-button>
          </div>
        </form>
        <p v-else-if="canCreate">尚未读取到模型信息，请返回模型页重试。</p>
      </template>
    </section>
  </a-drawer>
</template>

<style scoped>
.demand { color: var(--st-text-2); font-size: 13px; line-height: 1.65; overflow-wrap: anywhere; }
.demand strong { color: var(--st-text-1); font-size: 15px; }
.demand p { color: var(--st-text-3); margin: 6px 0 12px; }
.demand article { border-top: 1px solid var(--st-table-line); padding: 14px 0; }
.demand a, .available { color: var(--st-primary); }
.demand label { display: block; margin: 16px 0; }
.demand label :deep(.arco-input-wrapper) { margin-top: 6px; }
.demand__line, .demand__create { display: flex; justify-content: space-between; align-items: center; gap: 8px 12px; }
.demand__create { margin-bottom: 20px; }
.demand__create :deep(.arco-select) { min-width: 0; }
.demand__line { flex-wrap: wrap; margin: 4px 0; min-height: 26px; }
.demand__head { margin-top: 24px; }
.demand__wait { background: var(--color-fill-1); border-radius: 8px; padding: 12px 14px; margin: 8px 0 16px; }
.demand__wait p { margin-top: 0; color: var(--st-text-2); }
.demand__foot { border-top: 1px solid var(--st-table-line); padding-top: 16px; margin-top: 14px; }
.demand :deep(.arco-alert) { margin-bottom: 18px; }
.demand :deep(.arco-pagination) { justify-content: center; }
</style>
