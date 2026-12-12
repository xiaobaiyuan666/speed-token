<script setup lang="ts">
/**
 * Playground（多轮对话与多模型对比）。
 *
 * - 多轮对话、系统提示、参数（temperature、top_p、max_tokens；留空用模型默认值），流式显示；每轮显示首字延迟、总耗时、
 *   token 用量与费用（先显示按挂牌单价算的预估，入账后换成实收，含赠送余额支付的部分）。
 * - 对比模式：最多 3 栏并排，同一问题并行发给各栏的模型或指定挂牌，标出最快、最便宜的一栏。
 * - 调用用平台为你建的「Playground」专用 Key（服务端派生明文、浏览器拿不到），走与外部调用同一条网关链路：
 *   余额 / 体验额度扣费（赠送余额只能用于自营挂牌）、限速、Key 额度、路由偏好都照常；用量明细里标签为 playground。
 * - 向量、重排模型不在这里提供（没有对话输出）。
 * - 每条模型回复下方标「内容由 AI 生成」（人工智能生成合成内容标识办法第 4、8、9 条，2025-09-01 施行）。
 * 后端：server/internal/playground；纯函数在 utils/playground.ts。
 */
import { AI_LABEL } from '@/utils/legal'
import { CONTENT_BLOCKED_LABEL, PLAYGROUND_INPUT_BLOCKED_TEXT, playgroundBlockedText, isContentBlocked } from '@/utils/content-safety'
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import CopyText from '@/components/CopyText.vue'
import { getQuotes, getTicker, type QuoteRow, type TickerRow } from '@/api/market'
import {
  enablePlayground,
  getPlaygroundCharges,
  getPlaygroundKey,
  streamChat,
  type PlaygroundKeyState,
} from '@/api/console/playground'
import { errorText, isApiError } from '@/api/errors'
import { microToUnitPrice } from '@/utils/format'
import { sellerGroupLabel } from '@/utils/seller-group'
import {
  MAX_COLUMNS,
  MAX_TOKENS_LIMIT,
  PLAYGROUND_TAG,
  applyCharge,
  bestColumns,
  blockedText,
  costText,
  modelParam,
  msText,
  newRef,
  paramsBody,
  paramsError,
  parseModelParam,
  pendingChargeIds,
  playgroundAllowed,
  roundStats,
  summarize,
  toRequestMessages,
  turnCost,
  type TurnItem,
} from '@/utils/playground'

const route = useRoute()
const router = useRouter()

/* ---------------- 专用 Key ---------------- */
const keyState = ref<PlaygroundKeyState | null>(null)
const keyLoading = ref(false)
const keyFailed = ref(false)
const enabling = ref(false)
const ack = ref(false)

async function loadKey() {
  keyLoading.value = true
  keyFailed.value = false
  try {
    keyState.value = await getPlaygroundKey({ silent: true })
  } catch {
    keyFailed.value = true
  } finally {
    keyLoading.value = false
  }
}

/** auto：进页面时自动开通（注册时已勾过「我已知悉」、不需要再确认的账号），不弹成功提示；失败时留在开通卡片上，不跳转 */
async function enable(auto = false) {
  if (!keyState.value) return
  enabling.value = true
  try {
    keyState.value = await enablePlayground(keyState.value.needs_disclosure ? ack.value : false, { silent: true })
    if (!auto) Message.success('已开通在线体验')
  } catch (e) {
    if (isApiError(e) && e.body?.next === 'disclosure_ack') {
      keyState.value = { ...keyState.value, needs_disclosure: true }
      if (auto) return
      Message.warning('请先阅读并勾选上方说明')
    } else if (isApiError(e) && e.code === 'kyc_required') {
      if (!auto) Message.warning(e.message)
      if (!auto) void router.push({ path: '/account', query: { tab: 'kyc', redirect: route.fullPath } })
    } else if (!auto) Message.error(isApiError(e) ? e.message : '开通失败，请重试')
  } finally {
    enabling.value = false
  }
}

/* ---------------- 模型 ---------------- */
const tickerRows = ref<TickerRow[]>([])
const modelOptions = computed(() =>
  tickerRows.value
    .filter((r) => playgroundAllowed(r.kind) && r.listing_count > 0)
    .map((r) => ({ value: r.model_code, label: r.display_name && r.display_name !== r.model_code ? `${r.model_code}（${r.display_name}）` : r.model_code })),
)
const embedCodes = computed(() => new Set(tickerRows.value.filter((r) => !playgroundAllowed(r.kind)).map((r) => r.model_code)))

async function loadModels() {
  try {
    const r = await getTicker(undefined, { silent: true })
    tickerRows.value = r.data?.items ?? []
  } catch {
    tickerRows.value = []
  }
}

interface Column {
  model: string
  listing: string // '' = 智能路由
  quotes: QuoteRow[]
  quotesLoading: boolean
  items: TurnItem[]
  ctrl: AbortController | null
}

const newColumn = (model = '', listing = ''): Column => ({ model, listing, quotes: [], quotesLoading: false, items: [], ctrl: null })
const columns = reactive<Column[]>([newColumn()])
const compare = ref(false)

const quoteCache = new Map<string, QuoteRow[]>()
async function onModelChange(col: Column) {
  // 手动输入「模型名@短码」时拆成模型 + 指定挂牌
  const { model, short } = parseModelParam(col.model || '')
  col.model = model
  col.listing = short
  await loadQuotes(col)
}
async function loadQuotes(col: Column) {
  const code = col.model
  col.quotes = []
  if (!code || embedCodes.value.has(code)) return
  if (quoteCache.has(code)) {
    col.quotes = quoteCache.get(code)!
    return
  }
  col.quotesLoading = true
  try {
    const q = await getQuotes(code, undefined, { silent: true })
    quoteCache.set(code, q.items)
    if (col.model === code) col.quotes = q.items
  } catch {
    /* 选挂牌是可选项，读不到就只给智能路由 */
  } finally {
    col.quotesLoading = false
  }
}
function listingLabel(q: QuoteRow): string {
  const who = sellerGroupLabel(q) // 「卖家 · 分组」
  const tag = q.self_operated ? ' · 自营' : q.source_tag === 'official' ? ' · 官方直连' : ''
  return `${q.short_code} · ${who}${tag} · 输入 ¥${microToUnitPrice(q.price_in_micros_per_m)} / 输出 ¥${microToUnitPrice(q.price_out_micros_per_m)}`
}

function setCompare(on: boolean) {
  if (busy.value) return
  compare.value = on
  if (on && columns.length < 2) columns.push(newColumn())
  if (!on) columns.splice(1)
}
function addColumn() {
  if (columns.length < MAX_COLUMNS && !busy.value) columns.push(newColumn())
}
function removeColumn(i: number) {
  if (columns.length > 1 && !busy.value) columns.splice(i, 1)
  if (columns.length === 1) compare.value = false
}

/* ---------------- 参数与输入 ---------------- */
const system = ref('')
// a-input-number 清空为 undefined；传给纯函数时统一成 null（= 用模型默认值）
const params = reactive({ temperature: undefined as number | undefined, top_p: undefined as number | undefined, max_tokens: undefined as number | undefined })
const paramValues = () => ({ temperature: params.temperature ?? null, top_p: params.top_p ?? null, max_tokens: params.max_tokens ?? null })
const input = ref('')
const turnNo = ref(0)

const busy = computed(() => columns.some((c) => c.ctrl))
const embedPicked = computed(() => columns.some((c) => embedCodes.value.has(c.model)))
const canSend = computed(
  () => !!keyState.value?.ready && !busy.value && !!input.value.trim() && columns.every((c) => !!c.model) && !embedPicked.value,
)
const hasHistory = computed(() => columns.some((c) => c.items.length))

/* ---------------- 发送 ---------------- */
const listRefs: (HTMLElement | null)[] = []
function scrollDown(i: number) {
  void nextTick(() => {
    const el = listRefs[i]
    if (el) el.scrollTop = el.scrollHeight
  })
}

async function runColumn(col: Column, i: number, traceRef: string, turn: number) {
  const messages = toRequestMessages(col.items)
  col.items.push({ role: 'assistant', content: '', pending: true, stats: {}, turn })
  const item = col.items[col.items.length - 1]
  const ctrl = new AbortController()
  col.ctrl = ctrl
  scrollDown(i)
  try {
    await streamChat(
      { model: modelParam(col.model, col.listing), system: system.value || undefined, messages, ...paramsBody(paramValues()), ref: traceRef },
      {
        onStart: (e) => {
          item.stats = {
            ...item.stats,
            requestId: e.request_id,
            listing: e.listing,
            source: e.source,
            maxTokensCapped: e.max_tokens_capped,
            model: e.model,
            fallbackFrom: e.fallback_from || undefined,
          }
        },
        onDelta: (c, r) => {
          if (c) item.content += c
          if (r) item.reasoning = (item.reasoning ?? '') + r
          scrollDown(i)
        },
        onDone: (e) => {
          item.stats = {
            ...item.stats,
            requestId: e.request_id,
            listing: e.listing,
            source: e.source,
            ttftMs: e.ttft_ms,
            totalMs: e.total_ms,
            usage: e.usage,
            estMicros: e.est_cost_micros,
            finishReason: e.finish_reason,
            model: e.model || item.stats?.model,
            fallbackFrom: e.fallback_from || item.stats?.fallbackFrom,
          }
        },
        onError: (e) => {
          const text = e.message && /[一-龥]/.test(e.message) ? e.message : errorText(e.code, e.status, e.message)
          item.error = [text, e.fix ? `处理建议：${e.fix}` : ''].filter(Boolean).join(' ')
          // 生成内容未通过内容安全检查——气泡换成拦截提示，已生成的部分不再显示
          if (isContentBlocked(e.code)) {
            item.content = ''
            item.reasoning = ''
            item.blocked = true
            item.error = playgroundBlockedText(e.partial)
          }
          item.stats = { ...item.stats, requestId: e.request_id || item.stats?.requestId, totalMs: e.total_ms, help: e.help }
        },
      },
      ctrl.signal,
    )
  } catch (e) {
    if (isApiError(e) && e.code === 'aborted') {
      if (!item.content) item.error = '已停止'
    } else if (isApiError(e)) {
      item.error = e.message
      if (isContentBlocked(e.code)) {
        item.blocked = true
        item.error = PLAYGROUND_INPUT_BLOCKED_TEXT
      }
      if (e.body?.next === 'playground_enable' || e.body?.next === 'api_keys') void loadKey()
    } else item.error = '发送失败，请重试'
  } finally {
    item.pending = false
    col.ctrl = null
    scrollDown(i)
  }
}

async function send() {
  const err = paramsError(paramValues())
  if (err) return Message.warning(err)
  if (!canSend.value) return
  const text = input.value
  input.value = ''
  turnNo.value++
  const t = turnNo.value
  await Promise.allSettled(
    columns.map((col, i) => {
      col.items.push({ role: 'user', content: text })
      return runColumn(col, i, newRef(t, i), t)
    }),
  )
  scheduleCharges()
}

function stop() {
  columns.forEach((c) => c.ctrl?.abort())
}

function clearAll() {
  if (busy.value) return
  columns.forEach((c) => (c.items = []))
}

function onKeydown(e: KeyboardEvent) {
  if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) {
    e.preventDefault()
    void send()
  }
}

/* ---------------- 实收费用（用量入账后，通常 10～15 秒） ---------------- */
let chargeTimer: ReturnType<typeof setTimeout> | null = null
let chargeTries = 0
const MAX_CHARGE_TRIES = 8
function scheduleCharges() {
  chargeTries = 0
  if (chargeTimer) clearTimeout(chargeTimer)
  chargeTimer = setTimeout(pollCharges, 6000)
}
async function pollCharges() {
  chargeTimer = null
  const ids = pendingChargeIds(columns.map((c) => c.items))
  if (!ids.length) return
  try {
    const r = await getPlaygroundCharges(ids, { silent: true })
    const byId = new Map(r.items.map((c) => [c.request_id, c]))
    // 未计费只在后端说结果已定、或已是最后一次查询时才算数（网关重试的后续尝试可能晚入账）
    const final = chargeTries + 1 >= MAX_CHARGE_TRIES
    for (const col of columns)
      for (const it of col.items) {
        const c = it.stats?.requestId ? byId.get(it.stats.requestId) : undefined
        if (c && it.stats) applyCharge(it.stats, c, final)
      }
  } catch {
    /* 下次再查 */
  }
  if (++chargeTries < MAX_CHARGE_TRIES && pendingChargeIds(columns.map((c) => c.items)).length) chargeTimer = setTimeout(pollCharges, 5000)
}

/* ---------------- 展示 ---------------- */
// 只比本轮：某栏这一轮出错、没发出去或是新加的栏时不参与
const lastStats = computed(() => roundStats(columns.map((c) => c.items), turnNo.value))
const best = computed(() => (compare.value ? bestColumns(lastStats.value) : { fastest: -1, cheapest: -1 }))
const summaries = computed(() => columns.map((c) => summarize(c.items)))

function sourceText(s?: string) {
  return s === 'official' ? '官方直连' : s === 'relay' ? '中转' : ''
}
function helpOf(it: TurnItem): string {
  const h = it.stats?.help
  return h && h.startsWith('/') ? h : ''
}

onMounted(async () => {
  await Promise.all([loadKey(), loadModels()])
  // 不需要再确认说明的账号进页面直接开通，省掉「开通在线体验」这一下
  if (keyState.value && !keyState.value.key && !keyState.value.needs_disclosure) await enable(true)
  const q = route.query
  if (typeof q.model === 'string' && q.model) {
    const { model, short } = parseModelParam(q.model)
    columns[0].model = model
    columns[0].listing = typeof q.listing === 'string' && /^[a-z0-9]{6}$/.test(q.listing) ? q.listing : short
    await loadQuotes(columns[0])
  }
})
onBeforeUnmount(() => {
  stop()
  if (chargeTimer) clearTimeout(chargeTimer)
})
</script>

<template>
  <div class="st-page pg">
    <PageHeader description="在线对话与多模型对比，按正常价格计费，计入用量明细。">
      <template #extra>
        <a-button type="text" @click="router.push({ path: '/buy/usage', query: { tag: PLAYGROUND_TAG } })">查看用量</a-button>
      </template>
    </PageHeader>

    <a-result v-if="keyFailed && !keyState" status="error" title="读取失败">
      <template #extra><a-button type="primary" @click="loadKey">重试</a-button></template>
    </a-result>

    <a-spin v-else :loading="(keyLoading && !keyState) || (enabling && !keyState?.key)" class="pg__spin">
      <!-- 未开通 -->
      <div v-if="keyState && !keyState.key" class="st-card pg__enable">
        <div class="pg__title">开通在线体验</div>
        <ul class="pg__rules">
          <li>开通后平台将创建专用 API Key「Playground」，仅供在线体验使用，可在 API Key 页设置额度、限定模型或停用。</li>
          <li>按正常价格计费，赠送余额与体验额度仅限自营挂牌。</li>
          <li>每小时最多 {{ keyState.hourly_limit }} 次（对比模式按栏计），同时最多 {{ keyState.max_parallel }} 个请求。</li>
        </ul>
        <div v-if="keyState.needs_disclosure" class="pg__ack">
          <a-checkbox v-model="ack">
            我已知悉：请求内容会经过所选卖家的接口及其上游。平台不保存请求和响应正文（内容未通过内容安全检查时，加密保存该次内容 6 个月，用于依法处置），但无法保证卖家及其上游不留存；处理敏感数据时可只用官方直连挂牌。
          </a-checkbox>
        </div>
        <a-button type="primary" :loading="enabling" :disabled="keyState.needs_disclosure && !ack" @click="enable()">开通在线体验</a-button>
      </div>

      <template v-else-if="keyState">
        <a-alert v-if="keyState.blocked" type="warning" class="pg__alert">
          {{ blockedText(keyState.blocked) }}
          <template #action><a-button size="mini" @click="router.push('/buy/keys')">API Key 管理</a-button></template>
        </a-alert>

        <div class="pg__layout">
          <!-- 设置 -->
          <aside class="st-card pg__side">
            <div class="pg__row pg__row--between">
              <span class="pg__label">对比模式</span>
              <a-switch :model-value="compare" size="small" :disabled="busy" @change="(v) => setCompare(!!v)" />
            </div>
            <div class="pg__hint">同一问题并行发送至最多 {{ MAX_COLUMNS }} 个模型或挂牌，对比首 Token 延迟、总耗时与费用</div>

            <div class="pg__label pg__mt">系统提示</div>
            <a-textarea v-model="system" :auto-size="{ minRows: 3, maxRows: 8 }" :max-length="20000" placeholder="可选，例如：你是一名简洁的技术助手" />

            <div class="pg__label pg__mt">参数（留空用模型默认值）</div>
            <div class="pg__param">
              <span>temperature</span>
              <a-input-number v-model="params.temperature" :min="0" :max="2" :step="0.1" :precision="2" placeholder="默认" size="small" allow-clear />
            </div>
            <div class="pg__param">
              <span>top_p</span>
              <a-input-number v-model="params.top_p" :min="0.01" :max="1" :step="0.05" :precision="2" placeholder="默认" size="small" allow-clear />
            </div>
            <div class="pg__param">
              <span>max_tokens</span>
              <a-input-number v-model="params.max_tokens" :min="1" :max="MAX_TOKENS_LIMIT" :step="256" :precision="0" placeholder="默认" size="small" allow-clear />
            </div>

            <div class="pg__keyinfo">
              <div>专用 Key <span class="st-num">{{ keyState.key?.key_masked }}</span></div>
              <div v-if="keyState.key?.quota_limit_micros != null">额度 {{ costText(keyState.key.quota_used_micros) }} / {{ costText(keyState.key.quota_limit_micros) }}</div>
              <router-link to="/buy/keys" class="pg__link">额度与模型设置</router-link>
            </div>
            <div class="pg__hint pg__mt">向量、重排模型没有对话输出，不在 Playground 提供，请用模型详情页的调用示例。</div>
          </aside>

          <!-- 对话 -->
          <section class="pg__main">
            <div class="pg__cols" :style="{ gridTemplateColumns: `repeat(${columns.length}, minmax(0, 1fr))` }">
              <div v-for="(col, i) in columns" :key="i" class="st-card pg__col">
                <div class="pg__colhead">
                  <a-select
                    v-model="col.model"
                    :options="modelOptions"
                    allow-search
                    allow-create
                    placeholder="选择模型"
                    size="small"
                    :disabled="busy"
                    class="pg__sel"
                    @change="onModelChange(col)"
                  />
                  <a-select v-model="col.listing" size="small" :disabled="busy || !col.model" :loading="col.quotesLoading" class="pg__sel" placeholder="智能路由">
                    <a-option value="">智能路由（平台选挂牌）</a-option>
                    <a-option v-if="col.listing && !col.quotes.some((q) => q.short_code === col.listing)" :value="col.listing">{{ col.listing }}</a-option>
                    <a-option v-for="q in col.quotes" :key="q.short_code" :value="q.short_code">{{ listingLabel(q) }}</a-option>
                  </a-select>
                  <a-button v-if="compare && columns.length > 1" type="text" size="mini" :disabled="busy" @click="removeColumn(i)">移除</a-button>
                </div>
                <div v-if="embedCodes.has(col.model)" class="pg__warn">这是向量 / 重排模型，不支持 Playground，请换一个对话模型。</div>
                <div class="pg__badges">
                  <a-tag v-if="best.fastest === i" size="small" color="green">首 Token 最快</a-tag>
                  <a-tag v-if="best.cheapest === i" size="small" color="arcoblue">本轮最便宜</a-tag>
                </div>

                <div :ref="(el) => (listRefs[i] = el as HTMLElement | null)" class="pg__msgs">
                  <div v-if="!col.items.length" class="pg__empty">在下方输入问题，Ctrl / ⌘ + Enter 发送</div>
                  <div v-for="(it, j) in col.items" :key="j" class="pg__msg" :class="`pg__msg--${it.role}`">
                    <template v-if="it.role === 'user'">
                      <div class="pg__bubble">{{ it.content }}</div>
                    </template>
                    <template v-else>
                      <details v-if="it.reasoning" class="pg__reason">
                        <summary>思考过程</summary>
                        <div>{{ it.reasoning }}</div>
                      </details>
                      <div v-if="it.blocked" class="pg__bubble pg__blocked">{{ CONTENT_BLOCKED_LABEL }}：{{ it.error }}</div>
                      <div v-else class="pg__bubble">
                        <span v-if="it.content">{{ it.content }}</span>
                        <span v-else-if="it.pending" class="pg__muted">等待响应…</span>
                        <span v-if="it.pending && it.content" class="pg__cursor">▍</span>
                      </div>
                      <!-- 模型输出的显式标识（人工智能生成合成内容标识办法第 4、8、9 条） -->
                      <div v-if="it.content || it.reasoning" class="pg__ai">{{ AI_LABEL }}</div>
                      <div v-if="it.error && !it.blocked" class="pg__err">
                        {{ it.error }}
                        <a-link v-if="helpOf(it)" :hoverable="false" @click="router.push(helpOf(it))">处理</a-link>
                      </div>
                      <div v-if="it.stats?.fallbackFrom" class="pg__fb">
                        <a-tag size="small" color="orange">已切换备用模型 {{ it.stats.model }}</a-tag>
                        <span class="pg__muted">{{ it.stats.fallbackFrom }} 暂不可用，已按备用模型调用并计费</span>
                      </div>
                      <div v-if="it.stats && !it.pending" class="pg__meta">
                        <a-tag v-if="it.stats.listing" size="small" class="st-tag st-tag--gray">{{ it.stats.listing }}<template v-if="sourceText(it.stats.source)"> · {{ sourceText(it.stats.source) }}</template></a-tag>
                        <span v-if="it.stats.ttftMs != null">首 Token {{ msText(it.stats.ttftMs) }}</span>
                        <span v-if="it.stats.totalMs != null">总耗时 {{ msText(it.stats.totalMs) }}</span>
                        <span v-if="it.stats.usage">输入 {{ it.stats.usage.prompt_tokens }}<template v-if="it.stats.usage.cached_tokens">（缓存 {{ it.stats.usage.cached_tokens }}）</template> / 输出 {{ it.stats.usage.completion_tokens }} token</span>
                        <span v-if="it.stats.unbilled">未计费</span>
                        <a-tooltip
                          v-else-if="turnCost(it.stats).micros != null"
                          :content="turnCost(it.stats).actual ? '已入账的实际费用' : '预估费用，以用量明细为准'"
                          mini
                        >
                          <span>
                            {{ turnCost(it.stats).actual ? '费用' : '预估' }} {{ costText(turnCost(it.stats).micros) }}
                            <template v-if="it.stats.giftMicros">（赠送余额 {{ costText(it.stats.giftMicros) }}）</template>
                          </span>
                        </a-tooltip>
                        <span v-if="it.stats.finishReason === 'length'" class="pg__muted">已到 max_tokens 上限</span>
                        <span v-if="it.stats.maxTokensCapped" class="pg__muted">输出上限被压到 {{ it.stats.maxTokensCapped }}（余额较低）</span>
                        <CopyText v-if="it.stats.requestId" :text="it.stats.requestId" success-text="请求 ID 已复制" />
                      </div>
                    </template>
                  </div>
                </div>
                <div v-if="summaries[i].turns > 1 || compare" class="pg__sum">
                  {{ summaries[i].turns }} 轮 · 输入 {{ summaries[i].promptTokens }} / 输出 {{ summaries[i].completionTokens }} token ·
                  {{ summaries[i].allActual ? '合计' : '合计（含预估）' }} {{ costText(summaries[i].costMicros) }}
                  <template v-if="summaries[i].avgTtftMs != null"> · 平均首 Token 延迟 {{ msText(summaries[i].avgTtftMs) }}</template>
                </div>
              </div>
            </div>
            <a-button v-if="compare && columns.length < MAX_COLUMNS" size="small" class="pg__add" :disabled="busy" @click="addColumn">添加对比</a-button>

            <div class="st-card pg__input">
              <a-textarea
                v-model="input"
                :auto-size="{ minRows: 2, maxRows: 8 }"
                :disabled="!keyState.ready"
                placeholder="输入要发送的内容，Ctrl / ⌘ + Enter 发送"
                @keydown="onKeydown"
              />
              <div class="pg__actions">
                <span class="pg__muted">多轮对话将携带历史消息，按输入 Token 计费</span>
                <a-space>
                  <a-button :disabled="busy || !hasHistory" @click="clearAll">清空对话</a-button>
                  <a-button v-if="busy" status="warning" @click="stop">停止生成</a-button>
                  <a-button v-else type="primary" :disabled="!canSend" @click="send">发送</a-button>
                </a-space>
              </div>
            </div>
          </section>
        </div>
      </template>
    </a-spin>
  </div>
</template>

<style scoped>
.pg__spin { display: block; }
.pg__alert { margin-bottom: 12px; }
.pg__enable { max-width: 720px; }
.pg__title { font-size: 15px; font-weight: 600; margin-bottom: 8px; }
.pg__rules { margin: 0 0 12px; padding-left: 18px; font-size: 13px; line-height: 1.8; color: var(--st-text-2, var(--color-text-2)); }
.pg__ack { margin-bottom: 12px; font-size: 13px; }
.pg__layout { display: grid; grid-template-columns: 260px minmax(0, 1fr); gap: 12px; align-items: start; }
.pg__side { display: flex; flex-direction: column; gap: 6px; }
.pg__row { display: flex; align-items: center; gap: 8px; }
.pg__row--between { justify-content: space-between; }
.pg__label { font-size: 13px; font-weight: 600; color: var(--st-text-1, var(--color-text-1)); }
.pg__mt { margin-top: 10px; }
.pg__hint { font-size: 12px; color: var(--st-text-3, var(--color-text-3)); line-height: 1.6; }
.pg__param { display: flex; align-items: center; justify-content: space-between; gap: 8px; font-size: 13px; }
.pg__param :deep(.arco-input-number) { width: 120px; }
.pg__keyinfo { margin-top: 12px; padding-top: 10px; border-top: 1px solid var(--color-border-2); font-size: 12px; color: var(--st-text-2, var(--color-text-2)); line-height: 1.8; }
.pg__link { font-size: 12px; }
.pg__main { min-width: 0; }
.pg__cols { display: grid; gap: 12px; }
.pg__col { display: flex; flex-direction: column; min-width: 0; padding: 12px; }
.pg__colhead { display: flex; flex-wrap: wrap; gap: 6px; align-items: center; }
.pg__sel { flex: 1 1 160px; min-width: 0; }
.pg__warn { margin-top: 6px; font-size: 12px; color: rgb(var(--warning-6)); }
.pg__badges { display: flex; gap: 6px; min-height: 4px; margin-top: 6px; }
.pg__msgs { height: 52vh; min-height: 280px; overflow-y: auto; margin-top: 6px; padding-right: 4px; }
.pg__empty { color: var(--st-text-3, var(--color-text-3)); font-size: 13px; text-align: center; margin-top: 40px; }
.pg__msg { margin: 10px 0; display: flex; flex-direction: column; }
.pg__msg--user { align-items: flex-end; }
.pg__bubble { white-space: pre-wrap; word-break: break-word; font-size: 14px; line-height: 1.7; padding: 8px 12px; border-radius: 8px; max-width: 100%; }
.pg__msg--user .pg__bubble { background: rgb(var(--arcoblue-1)); }
.pg__msg--assistant .pg__bubble { background: var(--color-fill-1); }
.pg__reason { font-size: 12px; color: var(--st-text-3, var(--color-text-3)); margin-bottom: 4px; white-space: pre-wrap; }
.pg__cursor { animation: pg-blink 1s steps(1) infinite; }
@keyframes pg-blink { 50% { opacity: 0; } }
.pg__fb { display: flex; flex-wrap: wrap; gap: 6px; align-items: center; margin-top: 4px; }
.pg__err { margin-top: 4px; font-size: 13px; color: rgb(var(--danger-6)); }
.pg__blocked { color: rgb(var(--warning-6)); border: 1px dashed rgb(var(--warning-4)); }
.pg__meta { display: flex; flex-wrap: wrap; gap: 4px 10px; align-items: center; margin-top: 4px; font-size: 12px; color: var(--st-text-3, var(--color-text-3)); }
.pg__muted { color: var(--st-text-3, var(--color-text-3)); font-size: 12px; }
.pg__sum { margin-top: 8px; padding-top: 8px; border-top: 1px dashed var(--color-border-2); font-size: 12px; color: var(--st-text-2, var(--color-text-2)); }
.pg__add { margin-top: 8px; }
.pg__input { margin-top: 12px; }
.pg__actions { display: flex; justify-content: space-between; align-items: center; gap: 8px; margin-top: 8px; flex-wrap: wrap; }
@media (max-width: 960px) {
  .pg__layout { grid-template-columns: 1fr; }
  .pg__cols { grid-template-columns: 1fr !important; }
  .pg__msgs { height: auto; max-height: 60vh; }
}
.pg__ai { font-size: 12px; color: var(--st-text-3); margin-top: 2px; }
</style>
