<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { getAsset, listListings, listRecoveries, type RecoveryFollowup, type SellerListing } from '@/api/console/sell-listings'
import { useSessionStore } from '@/stores/session'
import { formatDateTimeShort, formatTime } from '@/utils/format'
import { queryStr } from '@/utils/route-query'
import { recoveryGuide, retestResult } from '@/utils/todo-view'
import { fingerprintGap } from '../AssetDetail/recheck-state'
import { recoverySummary, newlyRestored, followupSummary } from './recovery-result'
import { errText, pauseText, sellerPauseReasons } from '../AssetDetail/sell-utils'

const props = defineProps<{ frozen: boolean; busy: Record<string, boolean> }>()
const emit = defineEmits<{ act: [listing: SellerListing]; retest: [listing: SellerListing] }>()
const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const stage = { seller: '待处理', scheduled: '已安排', testing: '检测中', review: '待复核', waiting: '等待恢复' }
const q = ref('')
const reason = ref('')
const items = ref<SellerListing[]>([])
const recent = computed(() => route.query.recovery === 'recent')
const followups = ref<RecoveryFollowup[]>([])
const recentRows = computed(() => followups.value.map(l => ({ l, summary: followupSummary(l) })))
const total = ref(0)
const loading = ref(false)
const failed = ref('')
const size = 12
const current = computed(() => {
  const n = Number(route.query.page)
  return Number.isSafeInteger(n) && n > 0 && n <= 100000 ? n : 1
})
const model = computed(() => queryStr(route.query.model))
const source = computed<'official' | 'relay' | undefined>(() => route.query.source === 'official' || route.query.source === 'relay' ? route.query.source : undefined)
const rows = computed(() => items.value.map(l => ({ l, g: recoveryGuide(l, props.frozen), receipt: recoverySummary(l), gap: fingerprintGap(l) })))
const restored = ref<SellerListing[]>([])

// 列表移除可能是换页、改了原因或已下架。只提示经本人资产详情核实的在售挂牌。
async function confirmRestored(previous: SellerListing[], current: SellerListing[], signal: AbortSignal) {
  const missing = previous.filter(l => l.recovery_task && !current.some(row => row.id === l.id))
  const ids = new Set(missing.map(l => l.asset_id))
  await Promise.all(Array.from(ids, async id => {
    try {
      const asset = await getAsset(id, { silent: true, signal })
      if (signal.aborted) return
      const rows = newlyRestored(missing, asset.listings)
      if (rows.length) restored.value = [...rows, ...restored.value.filter(l => !rows.some(r => r.id === l.id))].slice(0, size)
    } catch { /* 无法确认时不推断恢复结果，站内信仍可查看。 */ }
  }))
}
const polling = computed(() => rows.value.some(x => x.g.stage === 'testing'))
let timer: ReturnType<typeof setTimeout> | undefined
let controller: AbortController | undefined

function switchList() {
  void router.push({ path: '/sell/listings', query: {
    status: 'paused', recovery: recent.value ? undefined : 'recent',
    q: queryStr(route.query.q) || undefined, model: model.value || undefined, source: source.value,
  } })
}
function filters(page = 1, clear = false) {
  const query = {
    status: 'paused', page: page > 1 ? String(page) : undefined, q: clear ? undefined : q.value.trim() || undefined,
    recovery: recent.value ? 'recent' : undefined,
    state: !clear && recent.value ? reason.value || undefined : undefined,
    pause_reason: !clear && !recent.value ? reason.value || undefined : undefined, model: clear ? undefined : model.value || undefined,
    source: clear ? undefined : source.value,
  }
  const url = { path: '/sell/listings', query }
  if (router.resolve(url).fullPath === route.fullPath) void load()
  else void router.replace(url)
}
function onPage(page: number) {
  void router.replace({ query: { ...route.query, page: String(page) } })
}
async function load(quiet = false) {
  clearTimeout(timer)
  controller?.abort()
  const request = new AbortController()
  controller = request
  failed.value = ''
  loading.value = !quiet
  try {
    const query = { model: model.value || undefined, source: source.value, q: queryStr(route.query.q) || undefined, page: current.value, page_size: size }
    const options = { silent: true, signal: request.signal }
    if (recent.value) {
      const state = route.query.state
      const status = state === 'paused' || state === 'listed' ? state : undefined
      const result = await listRecoveries({ ...query, status }, options)
      if (request.signal.aborted) return
      if (!result.items.length && current.value > 1) {
        onPage(Math.max(1, Math.ceil(result.total / size)))
        return
      }
      followups.value = result.items
      total.value = result.total
      if (result.items.length) timer = setTimeout(refreshIfVisible, 60000)
      return
    }
    const result = await listListings({ ...query, status: 'paused', pause_reason: queryStr(route.query.pause_reason) || undefined }, options)
    if (request.signal.aborted) return
    if (!result.items.length && current.value > 1 && result.total <= (current.value - 1) * size) {
      onPage(Math.max(1, Math.ceil(result.total / size)))
      return
    }
    void confirmRestored(items.value, result.items, request.signal)
    restored.value = restored.value.filter(l => !result.items.some(r => l.id === r.id))
    total.value = result.total
    items.value = result.items
    // 只跟踪当前页已有的任务。回到后台时不继续请求，前台恢复后再查。
    if (polling.value || rows.value.some(x => x.g.next)) {
      timer = setTimeout(refreshIfVisible, polling.value ? 5000 : 60000)
    }
  } catch (e) {
    if (!request.signal.aborted) {
      items.value = []
      followups.value = []
      total.value = 0
      failed.value = errText(e)
    }
  } finally {
    if (!request.signal.aborted) loading.value = false
  }
}
function refreshIfVisible() {
  if (!document.hidden) void load(true)
}
watch([() => route.fullPath, () => session.account?.id], () => {
  q.value = queryStr(route.query.q)
  reason.value = queryStr(recent.value ? route.query.state : route.query.pause_reason)
  followups.value = []
  restored.value = []
  items.value = []
  total.value = 0
  if (route.path === '/sell/listings' && route.query.status === 'paused') void load()
}, { immediate: true })
document.addEventListener('visibilitychange', refreshIfVisible)
onBeforeUnmount(() => {
  document.removeEventListener('visibilitychange', refreshIfVisible)
  controller?.abort()
  clearTimeout(timer)
})
defineExpose({ load })
</script>

<template>
  <div class="st-card recovery">
    <div class="recovery__head">
      <strong>{{ recent ? '恢复跟踪' : '暂停处理' }}<span v-if="!loading && !failed"> · {{ total }} 条</span></strong>
      <a-link @click="switchList">{{ recent ? '返回暂停处理' : '恢复跟踪' }}</a-link>
      <span class="muted">{{ recent ? '近 7 天恢复过的挂牌，再次暂停优先' : polling ? '检测进度自动刷新' : '按暂停时间从早到晚排列' }}</span>
      <a-link :disabled="loading" @click="load()">刷新</a-link>
    </div>
    <div class="recovery__filters">
      <a-input v-model="q" aria-label="查找挂牌" placeholder="资产、模型或挂牌短码" allow-clear @press-enter="filters()" />
      <a-select v-if="recent" v-model="reason" placeholder="全部状态" aria-label="恢复后状态" allow-clear @change="filters()">
        <a-option value="paused">再次暂停</a-option>
        <a-option value="listed">仍在售</a-option>
      </a-select>
      <a-select v-else v-model="reason" placeholder="暂停原因" aria-label="暂停原因" allow-clear @change="filters()">
        <a-option v-for="(_, k) in sellerPauseReasons" :key="k" :value="k">{{ pauseText(k) }}</a-option>
      </a-select>
      <a-button type="primary" @click="filters()">查询</a-button>
      <a-button @click="filters(1, true)">重置</a-button>
    </div>
    <div v-if="model || source" class="scope">{{ model }} {{ source === 'relay' ? '中转' : source === 'official' ? '官方直连' : '' }}</div>
    <div v-if="restored.length" role="status" class="restored">
      已恢复接单
      <router-link v-for="l in restored" :key="l.id" :to="{ path: '/sell/assets/' + l.asset_id, query: { listing_id: l.id } }">
        {{ l.model_code }}<span v-if="l.short_code">@{{ l.short_code }}</span>
      </router-link>
      <a-link @click="restored = []">收起</a-link>
    </div>
    <a-alert v-if="failed" type="error">{{ failed }} <a-link @click="load()">重试</a-link></a-alert>
    <a-spin v-else-if="loading" :loading="true" style="width:100%;min-height:128px" />
    <template v-else-if="recent">
      <a-empty v-if="!recentRows.length" description="没有符合条件的恢复记录" />
      <div v-else class="muted followup__hint">从最近一次恢复算至再次暂停或现在。仅计买家的最终调用结果，不含探针、自用和平台拦截。</div>
      <article v-for="{ l, summary } in recentRows" :key="l.id" class="recovery__row followup">
        <div class="identity">
          <router-link :to="{ path: '/sell/assets/' + l.asset_id, query: { listing_id: l.id } }">
            {{ l.model_code }}<span v-if="l.short_code">@{{ l.short_code }}</span>
          </router-link>
          <div class="muted">{{ l.asset_name }}</div>
        </div>
        <div>
          <div>{{ formatDateTimeShort(l.restored_at) }} 恢复</div>
          <div class="muted">上次暂停 · {{ pauseText(l.previous_reason) }}</div>
          <div v-if="l.recoveries > 1" class="repeat">近 7 天恢复 {{ l.recoveries }} 次</div>
        </div>
        <div class="progress">
          <span class="recovery__stage" :class="{ review: summary.warning }">{{ summary.label }}</span>
          <span class="st-num">{{ summary.result }}</span>
          <div v-if="summary.details" class="muted">{{ summary.details }}</div>
          <div v-if="l.paused_at" class="repeat">{{ formatDateTimeShort(l.paused_at) }} · {{ pauseText(l.pause_reason) }}</div>
          <div v-else-if="l.last_request_at" class="muted">最近调用 {{ formatDateTimeShort(l.last_request_at) }}</div>
        </div>
        <div class="recovery__actions">
          <router-link v-if="l.paused_at" :to="{ path: '/sell/listings', query: { status: 'paused', q: l.short_code || undefined, model: l.model_code } }">处理暂停</router-link>
          <router-link :to="{ path: '/sell/quality', query: { listing_id: l.id, delivery_window: '7d' } }">质量报告</router-link>
        </div>
      </article>
    </template>
    <a-empty v-else-if="!rows.length && !restored.length" description="没有符合条件的暂停挂牌" />
    <template v-else>
      <article v-for="{ l, g, receipt, gap } in rows" :key="l.id" class="recovery__row">
        <div class="identity">
          <router-link :to="{ path: '/sell/assets/' + l.asset_id, query: { listing_id: l.id } }">
            {{ l.model_code }}<span v-if="l.short_code">@{{ l.short_code }}</span>
          </router-link>
          <div class="muted">{{ l.asset_name }}</div>
        </div>
        <div>
          <div>{{ pauseText(l.pause_reason) }}</div>
          <div class="muted">{{ formatDateTimeShort(l.paused_at) }} 暂停</div>
          <div v-if="l.auto_retest?.delist_at" class="muted">下架期限 {{ formatDateTimeShort(l.auto_retest.delist_at) }}</div>
        </div>
        <div class="progress">
          <span class="recovery__stage" :class="g.stage">{{ stage[g.stage] }}</span>
          {{ receipt?.replaceGuide && g.action === 'resume' ? receipt.text : g.text }}<span v-if="g.next"> · {{ formatDateTimeShort(g.next) }}</span>
          <div v-if="receipt && l.recovery_result" class="recovery__result" :class="{ muted: receipt.replaceGuide && g.action === 'resume' }">
            上次{{ l.recovery_result.kind === 'resume' ? '检测' : '验真' }} {{ formatDateTimeShort(l.recovery_result.finished_at) }}
            <span v-if="gap"> · 已通过，最早 {{ formatTime(gap, 'MM-DD HH:mm:ss') }} 再次通过可恢复</span>
            <span v-else-if="!receipt.replaceGuide || g.action !== 'resume'"> · {{ receipt.text }}</span>
          </div>
          <div v-else-if="l.auto_retest?.last_at && l.auto_retest.attempts" class="muted">
            自动重测 {{ l.auto_retest.attempts }} 次 · 最近 {{ formatDateTimeShort(l.auto_retest.last_at) }}
            {{ l.auto_retest.last_result && g.stage !== 'testing' ? retestResult[l.auto_retest.last_result] : '' }}
          </div>
          <div v-if="l.auto_retest?.note_at" class="muted">说明提交于 {{ formatDateTimeShort(l.auto_retest.note_at) }}</div>
        </div>
        <div class="recovery__actions">
          <router-link v-if="receipt?.replaceKey && g.action === 'resume' && !l.pending_change && !frozen"
            :to="{ path: '/sell/assets/' + l.asset_id, query: { listing_id: l.id, tab: 'settings', action: 'replace_key' } }">更换 Key</router-link>
          <a-button v-if="g.label" type="outline" size="small" :loading="busy[l.id]" @click="emit('act', l)">{{ gap && g.action === 'retest' ? '提前重测' : receipt && g.action === 'resume' ? '重新检测' : g.label }}</a-button>
          <a-link v-if="g.action === 'replace_key'" :disabled="busy[l.id]" @click="emit('retest', l)">原 Key 重测</a-link>
          <router-link v-if="l.recovery_task?.kind === 'reverify' || l.recovery_result?.kind === 'reverify' || l.auto_retest?.last_at || l.last_report_id"
            :to="{ path: '/sell/assets/' + l.asset_id, query: { listing_id: l.id, tab: 'records', log: 'reports' } }">验真报告</router-link>
          <router-link v-if="l.pause_reason === 'low_success' || l.pause_reason === 'unavailable'"
            :to="{ path: '/sell/quality', query: { tab: 'overview', listing_id: l.id } }">质量报告</router-link>
        </div>
      </article>
    </template>
    <a-pagination v-if="!loading && !failed && total > size" :current="current" :page-size="size" :total="total" simple @change="onPage" />
  </div>
</template>

<style scoped>
.recovery { line-height: 1.6; }
.restored { display: flex; gap: 4px 12px; flex-wrap: wrap; color: var(--st-success); font-size: 13px; margin: 10px 0; overflow-wrap: anywhere; }
.restored a { color: rgb(var(--primary-6)); }
.recovery__result { font-size: 12px; margin-top: 2px; }
.recovery__head { display: flex; gap: 6px 14px; align-items: center; flex-wrap: wrap; margin-bottom: 12px; }
.recovery__head .arco-link:last-child { margin-left: auto; }
.followup__hint { margin-bottom: 12px; }
.repeat { color: var(--st-warning); font-size: 12px; }
.muted { font-size: 12px; color: var(--st-text-3); }
.recovery__filters { display: grid; grid-template-columns: minmax(0, 300px) minmax(0, 215px) auto auto; justify-content: start; gap: 8px; margin-bottom: 12px; }
.recovery__filters > * { min-width: 0; }
.recovery__row { display: grid; align-items: center; grid-template-columns: 1.1fr 1fr 1.5fr minmax(118px, .9fr); gap: 14px; border-top: 1px solid var(--st-table-line); padding: 16px 0; font-size: 13px; }
.recovery__row > *, .scope { min-width: 0; overflow-wrap: anywhere; }
.recovery__row a { color: rgb(var(--primary-6)); text-decoration: none; }
.recovery__row a:hover { text-decoration: underline; }
.identity a { font-weight: 600; }
.identity a span { font-weight: 400; }
.recovery__stage { padding: 2px 6px; font-size: 12px; margin-right: 4px; background: var(--color-fill-2); color: var(--st-text-2); border-radius: 4px; }
.seller, .review { color: var(--st-warning); background: var(--color-warning-light-1); }
.testing, .scheduled { color: rgb(var(--primary-6)); background: var(--color-primary-light-1); }
.recovery__actions { display: flex; flex-wrap: wrap; justify-content: flex-end; align-items: center; gap: 6px 12px; font-size: 12px; }
.recovery__actions:empty { display: none; }
@media(max-width: 1024px) {
  .recovery__row { grid-template-columns: minmax(0, 1fr) minmax(0, 1fr); gap: 10px 12px; }
}
@media(max-width: 650px) {
  .recovery__filters { grid-template-columns: minmax(0, 1fr) auto auto; }
  .recovery__filters > :first-child { grid-column: 1 / -1; }
  .recovery__row { grid-template-columns: minmax(0, 1fr); gap: 4px; padding: 14px 0; }
  .recovery__actions { justify-content: flex-start; margin-top: 6px; }
  .progress { margin-top: 4px; }
}
</style>
