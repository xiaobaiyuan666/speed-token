<script setup lang="ts">
/** 接入示例和 Key 测试使用页面同一份选择。指定报价策略的改选仅适用于带回退请求头的示例。 */
import { PER_REQUEST_NOTE } from '@/utils/legal'
import SupplyPreview from '@/components/SupplyPreview.vue'
import { exampleCallType, repeatKeyFor } from '@/components/supplyPreview'
import Term from '@/components/Term.vue'
import { copyToClipboard } from '@/utils/clipboard'
import { computed, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import { useRoute, useRouter } from 'vue-router'
import { IconCopy, IconPlus } from '@arco-design/web-vue/es/icon'
import Money from '@/components/Money.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import SourceTag from '@/components/SourceTag.vue'
import CopyText from '@/components/CopyText.vue'
import {
  createQuickBuyKey,
  getQuickBuy,
  QUICK_BUY_KEY_PLACEHOLDER,
  type QuickBuyExampleKey,
  type QuickBuyPanel,
  type QuickBuyPriceRange,
} from '@/api/console/hall'
import { putRouting } from '@/api/console/routing'
import { updateKey } from '@/api/console/keys'
import { overheadSpan, perRequestText } from '@/utils/overhead'
import type { PriceRange, QuoteRow } from '@/api/market'
import { sellerGroupLabel } from '@/utils/seller-group' // 「卖家 · 分组」
import { isApiError } from '@/api/errors'
import { useSessionStore } from '@/stores/session'
import RechargeModal from '@/views/user/Wallet/RechargeModal.vue'
import KeyTryButton from '@/components/KeyTryButton.vue'
import { SORT_SUFFIXES, supplyModelName, withPriority, type SupplyChoice } from './supply'
import type { EmptyCause, PanelRangeState } from './priceRange'
import { pinConflict, pinConflictText } from './pinConflict'
import { panelIssue } from './record'
import { exampleKeyOf, langFits, RESPONSES_NOTE, type ExampleLang } from '@/utils/apiExamples'
import { embedExampleKey, isEmbedLike, kindBillingNote, kindEndpoints } from '@/utils/model-kind'

const props = defineProps<{
  modelCode: string
  kind?: string | null
  choice: SupplyChoice
  issue: string
  quotes: QuoteRow[]
  /** 游客用：报价表接口给的智能路由区间 */
  guestRange: PriceRange | null
  loggedIn: boolean
  privacyText: string
}>()

const emit = defineEmits<{ 'try-online': []; browse: []; self: []; platform: []; refresh: []; status: [loading: boolean, error: string]; 'range-change': [state: PanelRangeState] }>()

const route = useRoute()
const router = useRouter()
/** 直达实名页签，实名通过后自动回到本页（KycTab 读 redirect） */
function goKyc() {
  void router.push({ path: '/account', query: { tab: 'kyc', redirect: returnToModel() } })
}
const session = useSessionStore()

/* ------------------------------------------------------------ ① 路由方式 */

const pinned = computed(() => props.choice.kind === 'pin' ? props.choice.listing : undefined)
const priority = computed(() => props.choice.kind === 'platform' ? props.choice.priority : '')
const priorityLabel = computed(() => SORT_SUFFIXES.find((v) => v.suffix === priority.value)?.label || '沿用默认')
const fallback = ref<'error' | 'smart' | 'guard'>('error')
// 换账号、改选或原报价失效后，上一条报价的改选授权不延续。
watch([pinned, () => props.issue, () => session.account?.id], () => { fallback.value = 'error' })

const buyable = computed(() => props.quotes.filter((q) => !q.mine && q.can_buy))
// 只剩「附加提示词由买家承担」的挂牌：默认智能路由不选（登录后由 panel.no_clean_warning 提示；未登录时在这里说明原因）
const onlyOverhead = computed(() => buyable.value.length > 0 && buyable.value.every((q) => q.overhead_bearer === 'buyer'))
const pinnedQuote = computed(() => props.quotes.find((q) => q.short_code === pinned.value) ?? null)
const guardedPrice = computed(() => fallback.value === 'guard' ? pinnedQuote.value?.price_id : undefined)

const pinnedLabel = computed(() => {
  const q = pinnedQuote.value
  return q ? sellerGroupLabel(q) : ''
})

/* ------------------------------------------------------------ 面板数据 */

const panel = ref<QuickBuyPanel | null>(null)
/** 所选 Key（默认最近使用的一个） */
const keyId = ref<string | undefined>()
const loading = ref(false)
const loadError = ref('')
let seq = 0

async function load() {
  const my = ++seq
  if (!props.loggedIn || props.issue) {
    panel.value = null
    loading.value = false
    loadError.value = ''
    if (!props.loggedIn) keyId.value = undefined
    return
  }
  loading.value = true
  loadError.value = ''
  const listing = pinned.value
  panel.value = null
  try {
    const r = await getQuickBuy(
      { model: props.modelCode, listing, expected_price_id: guardedPrice.value, fallback: listing && fallback.value === 'smart' ? 'smart' : undefined },
      { silent: true },
    )
    if (my !== seq) return
    if (r.model_code !== props.modelCode || r.model_param !== (listing ? r.model_code + '@' + listing : r.model_code)
      || (listing ? r.mode !== 'pinned' || r.listing?.short_code !== listing : r.mode !== 'smart')) {
      loadError.value = '接入信息与所选报价不一致，请重试或重新选择。'
      return
    }
    if (listing) {
      loadError.value = panelIssue(pinnedQuote.value, r.listing)
      if (loadError.value) return
    }
    panel.value = r
    if (!r.keys.some((k) => k.id === keyId.value)) keyId.value = r.keys.find((k) => k.default)?.id ?? r.keys[0]?.id
  } catch (e) {
    if (my !== seq) return
    loadError.value = isApiError(e)
      ? (listing && e.status === 404 ? `报价 ${listing} 已不在售，请重新选择。` : e.display)
      : '接入面板加载失败'
  } finally {
    if (my === seq) loading.value = false
  }
}

watch([() => props.modelCode, () => props.loggedIn, () => session.account?.id, () => props.issue, pinned, pinnedQuote, fallback],
  () => load(), { immediate: true })

/* ------------------------------------------------------------ 只用官方直连（账号级） */

const selectedKey = computed(() => panel.value?.keys.find((k) => k.id === keyId.value) ?? null)
const keyOfficial = computed(() => selectedKey.value?.route_source === 'official_only')
const accountOfficial = computed(() => !!panel.value?.official_only)
const officialEffective = computed(() => accountOfficial.value || keyOfficial.value)
const savingOfficial = ref(false)

async function setOfficial(v: boolean | (string | number | boolean)[]) {
  const on = !!v
  savingOfficial.value = true
  try {
    await putRouting({ route_source: on ? 'official_only' : 'any' })
    Message.success(on ? '已开启「只用官方直连挂牌」（账号设置）' : '已关闭「只用官方直连挂牌」（账号设置）')
    await load()
  } catch {
    /* http 层已提示 */
  } finally {
    savingOfficial.value = false
  }
}

/** 「只改这把 Key」——改 Key 级来源偏好（PATCH /buy/keys/{id}），不动账号设置、不影响其他 Key */
async function setKeyOfficial(on: boolean) {
  const k = selectedKey.value
  if (!k) return
  savingOfficial.value = true
  try {
    await updateKey(k.id, { route_source: on ? 'official_only' : 'any' })
    Message.success(on ? `已只给 Key「${k.name}」开启「只用官方直连挂牌」` : `已关闭 Key「${k.name}」的「只用官方直连挂牌」`)
    await load()
  } catch {
    /* http 层已提示 */
  } finally {
    savingOfficial.value = false
  }
}

/**
 * 勾「只用官方直连挂牌」：有选中的 Key 时默认只改这把 Key；
 * 改账号设置（影响全部 Key）要先确认。没有 Key 时只能改账号设置，同样先确认。
 */
function confirmAccountOfficial(on: boolean) {
  Modal.confirm({
    title: on ? '改为账号设置：全部 API Key 只用官方直连？' : '关闭账号设置里的「只用官方直连挂牌」？',
    content: on
      ? '将对账号下全部 API Key 生效：无官方直连挂牌的模型将调用失败，不会改用中转。如只需对单个 API Key 生效，请先在下方选择该 API Key。'
      : '关闭后各 API Key 按各自设置路由，可能使用中转挂牌。',
    okText: on ? '改账号设置' : '关闭',
    onOk: () => setOfficial(on),
  })
}
function onOfficialToggle(v: boolean | (string | number | boolean)[]) {
  const on = !!v
  if (on) {
    if (selectedKey.value) void setKeyOfficial(true)
    else confirmAccountOfficial(true)
    return
  }
  if (accountOfficial.value) confirmAccountOfficial(false)
  else if (keyOfficial.value) void setKeyOfficial(false)
}

const range = computed<QuickBuyPriceRange | PriceRange | null>(() => {
  if (!props.loggedIn) return props.guestRange
  if (!panel.value) return null
  return officialEffective.value ? panel.value.smart_range_official : panel.value.smart_range_any
})
const noOfficial = computed(() => {
  if (!props.loggedIn) return false
  if (!panel.value) return false
  return panel.value.no_official_warning || (officialEffective.value && !panel.value.smart_range_official)
})
/** 区间为空的原因，交给页面价格卡给对的说法和去处 */
const emptyCause = computed<EmptyCause>(() => {
  const p = panel.value
  if (!p || range.value) return 'none'
  // 有官方直连挂牌、只是带附加提示词而没允许时，原因是附加提示词，不是「没有官方直连」（审查修正）
  if (p.no_clean_warning || (officialEffective.value && p.official_listings > 0 && !p.allow_overhead)) return 'overhead'
  if (officialEffective.value && p.smart_range_any) return keyOfficial.value && !accountOfficial.value ? 'key_official' : 'account_official'
  return 'none'
})
watch(
  () => [range.value, props.loggedIn && !!panel.value, emptyCause.value] as const,
  ([r, loaded, cause]) => emit('range-change', { loaded, range: r, cause }),
  { immediate: true },
)
/** 指定中转挂牌与「只用官方直连」冲突：按当前 Key 与账号设置分别说清楚，并给出改法 */
const conflict = computed(() =>
  pinConflict({
    pinned: !!pinned.value,
    source: pinnedQuote.value?.source_tag,
    keyOfficial: keyOfficial.value,
    accountOfficial: accountOfficial.value,
  }),
)
const pinnedConflict = computed(() => conflict.value !== null)
const conflictText = computed(() => pinConflictText(conflict.value, selectedKey.value?.name))
// 在线体验用独立 Key，不能把当前 API Key 的限制误报为平台限制。
watch([loading, loadError], ([busy, error]) => emit('status', busy, error), { immediate: true })

/* ------------------------------------------------------------ ② API Key */

const created = ref<{ id: string; secret: string | null; engineReady: boolean } | null>(null)
const creating = ref(false)

const copyText = copyToClipboard

function confirmDisclosure() {
  Modal.confirm({
    title: '创建 Key 前请确认',
    content: props.privacyText,
    okText: '我已了解，创建 Key',
    cancelText: '取消',
    onOk: () => createKey(true),
  })
}

/** 会话里已知没确认过隐私披露时，按钮上方直接放披露文字和勾选框，勾选后才可点（不再点完才弹） */
const needAck = computed(() => session.account?.disclosure_acked === false)
const ackChecked = ref(false)

async function createKey(ack = false) {
  if (creating.value) return
  if (!ack && needAck.value) {
    if (!ackChecked.value) return
    ack = true
  }
  creating.value = true
  try {
    const r = await createQuickBuyKey({ disclosure_ack: ack }, { silent: true })
    created.value = { id: r.id, secret: r.secret, engineReady: r.engine_ready }
    if (session.account) session.account.disclosure_acked = true
    keyId.value = r.id
    if (r.secret && (await copyText(r.secret))) Message.success('Key 已创建并复制到剪贴板')
    else Message.success('Key 已创建')
    await load()
    keyId.value = r.id
  } catch (e) {
    if (isApiError(e) && e.code === 'invalid_request' && e.body?.next === 'disclosure_ack') {
      confirmDisclosure()
    } else if (isApiError(e) && e.code === 'kyc_required') {
      Modal.confirm({
        title: '请先完成实名认证',
        content: '平台要求实名后才能创建 API Key。实名完成后回到本页即可继续。',
        okText: '去实名',
        onOk: () => goKyc(),
      })
    } else if (isApiError(e) && e.status === 409) {
      Message.error(e.serverMessage || e.message)
    } else {
      Message.error(isApiError(e) ? e.display : '创建失败，请稍后再试')
    }
  } finally {
    creating.value = false
  }
}

function goNewKey() {
  router.push({ path: '/buy/keys', query: { action: 'create' } })
}

const repeatKey = computed(() => repeatKeyFor(
  router.options.history.state?.repeatKey, props.modelCode, pinned.value, panel.value?.keys ?? [],
))
const keyOptions = computed(() =>
  (panel.value?.keys ?? []).map((k) => ({
    value: k.id,
    label: `${k.name}（${k.prefix}****${k.tail}）${repeatKey.value?.id === k.id ? ' · 上次使用' : ''}`,
  })),
)

/* ------------------------------------------------------------ ③ 余额 */

const rechargeVisible = ref(false)
const cash = computed(() => panel.value?.cash_balance_micros ?? 0)
const gift = computed(() => panel.value?.gift_balance_micros ?? 0)
const lowBalance = computed(() => !!panel.value && !panel.value.balance_enough)
const suggest = computed(() => {
  const p = panel.value
  if (!p) return null
  return Math.max(p.low_balance_threshold_micros, p.min_balance_micros) - p.cash_balance_micros
})
/** 「充值并创建 Key」：点了先开充值弹窗，到账后自动建 Key（已勾选的隐私披露一起带上） */
const keyAfterPay = ref(false)
const comboMode = computed(() => !!panel.value && !panel.value.has_key && !panel.value.balance_enough)
function rechargeThenKey() {
  if (needAck.value && !ackChecked.value) return
  keyAfterPay.value = true
  rechargeVisible.value = true
}
async function onPaid() {
  const wantKey = keyAfterPay.value // 先记下：弹窗随后会关，关闭时会清掉这个标记
  keyAfterPay.value = false
  await Promise.all([load(), session.refreshWallet()])
  if (wantKey && !panel.value?.has_key) await createKey(needAck.value)
}
watch(rechargeVisible, (v) => {
  // 关掉充值弹窗没付款的，不再自动建 Key
  if (!v) setTimeout(() => (keyAfterPay.value = false), 0)
})

/* ------------------------------------------------------------ ④ 调用示例 */

const protocol = ref<'openai' | 'anthropic'>('openai')
const lang = ref<ExampleLang>('curl')
watch(protocol, (p) => {
  if (!langFits(lang.value, p)) lang.value = 'curl'
})

watch(guardedPrice, (price) => {
  if (price && (lang.value === 'codex' || lang.value === 'claude_code')) lang.value = 'curl'
})

const keyText = computed(() => {
  if (created.value?.secret && created.value.id === keyId.value) return created.value.secret
  if (selectedKey.value) return `${selectedKey.value.prefix}****${selectedKey.value.tail}`
  return 'sk-st-你的API Key'
})
const keyIsPlain = computed(() => !!created.value?.secret && created.value.id === keyId.value)

// 向量 / 重排模型只有 /v1/embeddings、/v1/rerank 的 curl、Python、TS 三种示例
const embedKind = computed(() => isEmbedLike(panel.value?.kind ?? props.kind))
const exampleKey = computed<QuickBuyExampleKey>(() =>
  embedKind.value
    ? (embedExampleKey(panel.value?.kind, lang.value === 'python' || lang.value === 'typescript' ? lang.value : 'curl') as QuickBuyExampleKey)
    : exampleKeyOf(lang.value, protocol.value),
)
const modelName = computed(() => supplyModelName(panel.value?.model_code || props.modelCode, props.choice))
const code = computed(() => {
  if (!panel.value) return ''
  const raw = panel.value.examples[exampleKey.value]
  if (guardedPrice.value && !raw?.includes('X-ST-Expected-Price')) return ''
  if (!raw) return ''
  return withPriority(raw, panel.value.model_code, priority.value).split(QUICK_BUY_KEY_PLACEHOLDER).join(keyText.value)
})

async function copyExample() {
  if (!code.value) return
  if (await copyText(code.value)) {
    if (keyIsPlain.value || !selectedKey.value) Message.success('调用示例已复制')
    else Message.success('已复制。示例里的 Key 是脱敏值，请换成完整 Key（明文只在创建时显示一次）')
  } else Message.error('复制失败，请手动选择复制')
}

/* ------------------------------------------------------------ 对外：买这个、获得焦点 */

const root = ref<HTMLElement | null>(null)
const highlight = ref(false)
function focus() {
  root.value?.scrollIntoView({ behavior: 'smooth', block: 'start' })
  highlight.value = true
  setTimeout(() => (highlight.value = false), 1600)
}
defineExpose({ focus })

function returnToModel() {
  return router.resolve({ path: route.path, query: { ...route.query, buy: '1' }, hash: route.hash }).fullPath
}

function goLogin() {
  router.push({ path: '/login', query: { mode: 'code', redirect: returnToModel() } })
}
</script>

<template>
  <div ref="root" class="qb st-card" :class="{ 'is-focus': highlight }">
    <div class="qb__title">
      接入
      <a-button v-if="!embedKind && !issue && !loadError" class="qb__trial" size="small" :disabled="loading" @click="emit('try-online')">
        {{ pinned ? '试用此报价' : '试用此策略' }}
      </a-button>
    </div>

    <a-alert v-if="issue" :type="choice.kind === 'pick' && buyable.length ? 'info' : 'warning'" class="qb__alert">{{ issue }}</a-alert>
    <div v-else-if="pinnedQuote" class="qb__selection">
      <strong>{{ pinnedLabel }} · {{ pinned }}</strong>
      <SourceTag :source="pinnedQuote.source_tag" :self-operated="pinnedQuote.self_operated" :mine="pinnedQuote.mine" />
      <div class="qb__fixed">
        输入 <UnitPrice :value="pinnedQuote.price_in_micros_per_m" bare primary />
        <template v-if="!embedKind"> · 输出 <UnitPrice :value="pinnedQuote.price_out_micros_per_m" bare primary /></template>
        <span class="qb__unit">¥ / 百万 token</span>
        <div>仅本次指定，仍受账号和 Key 设置限制。</div>
        <div v-if="pinnedQuote.overhead_bearer === 'buyer' && pinnedQuote.overhead_in_tokens" class="qb__warn-text">
          附加提示词由买家承担，每次另计约 {{ overheadSpan(pinnedQuote.overhead_min_tokens, pinnedQuote.overhead_in_tokens) }} 输入 token，
          {{ perRequestText(pinnedQuote.per_request_overhead_micros, pinnedQuote.per_request_overhead_max_micros) }}（{{ PER_REQUEST_NOTE }}）{{ pinnedQuote.overhead_unstable ? '（附加量不固定）' : '' }}。余额不足最高额时请求会被拦下。
        </div>
      </div>
    </div>
    <p v-else class="qb__muted">平台选择 · {{ priorityLabel }}，按实际命中的报价计费。</p>
    <div v-if="choice.kind !== 'platform'" class="qb__conflict-acts">
      <a-link @click="emit('browse')">{{ !buyable.length ? '查看供给' : pinned ? '重选报价' : '去选报价' }}</a-link>
      <a-link @click="emit('platform')">改由平台选择</a-link>
    </div>
    <template v-if="!issue && !loggedIn">
      <div class="qb__addr"><span class="qb__addr-k">模型名</span><CopyText :text="modelName" mono /></div>
      <p class="qb__muted">登录后创建 API Key，获取接入地址与调用示例。</p>
      <a-button type="primary" long size="large" class="qb__cta" @click="goLogin">登录后接入</a-button>
      <p class="qb__muted qb__center">手机号注册即可使用。</p>
      <p v-if="!pinned && onlyOverhead" class="qb__muted">
        该模型仅有「附加提示词由买家承担」的挂牌，智能路由默认不选用；登录后可在「路由配置 › 高级设置」中允许，或在「卖家报价」中指定挂牌。
      </p>
    </template>

    <template v-else-if="!issue">
      <a-alert v-if="loadError" type="error" class="qb__alert">
        {{ loadError }}
        <router-link v-if="pinned" to="/buy/routing">查看路由设置</router-link>
        <template #action>
          <a-button v-if="pinned" size="mini" @click="emit('refresh')">刷新报价</a-button>
          <a-button v-else size="mini" @click="load">重试</a-button>
        </template>
      </a-alert>
      <a-skeleton v-if="loading && !panel" animation><a-skeleton-line :rows="5" /></a-skeleton>

      <template v-if="panel">
        <!-- ① API Key -->
        <section class="qb__sec">
          <div class="qb__step"><span class="qb__no">1</span>API Key</div>
          <a-alert v-if="panel.kyc_required" type="warning" class="qb__alert">
            平台要求实名后才能创建 API Key。
            <template #action><a-button size="mini" type="primary" @click="goKyc">去实名</a-button></template>
          </a-alert>
          <template v-if="panel.has_key">
            <div class="qb__keyrow">
              <a-select v-model="keyId" :options="keyOptions" class="qb__key" placeholder="选择 Key" />
              <a-button @click="goNewKey"><template #icon><IconPlus /></template>新建</a-button>
            </div>
            <p v-if="repeatKey && repeatKey.id !== keyId" class="qb__muted-sm">
              上次扣费用的是 {{ repeatKey.name }}（尾号 {{ repeatKey.tail }}）
              <a-link :hoverable="false" @click="keyId = repeatKey.id">沿用上次 Key</a-link>
            </p>
            <p v-if="selectedKey && selectedKey.quota_limit_micros !== null" class="qb__muted-sm">
              额度 已用 <Money :value="selectedKey.quota_used_micros" /> / <Money :value="selectedKey.quota_limit_micros" />
            </p>
          </template>
          <template v-else>
            <div v-if="needAck" class="qb__ack">
              <a-checkbox v-model="ackChecked">我已知悉：{{ privacyText || '请求内容会经过所选卖家的接口及其上游。平台不保存请求和响应正文（内容未通过内容安全检查时，加密保存该次内容 6 个月，用于依法处置），但无法保证卖家及其上游不留存；处理敏感数据时可只用官方直连挂牌。' }}</a-checkbox>
            </div>
            <a-button
              v-if="comboMode"
              type="primary"
              long
              size="large"
              :loading="creating"
              :disabled="panel.kyc_required || (needAck && !ackChecked)"
              @click="rechargeThenKey"
            >
              充值并创建 Key
            </a-button>
            <a-button v-else type="primary" long :loading="creating" :disabled="panel.kyc_required || (needAck && !ackChecked)" @click="createKey()">创建 Key 并复制</a-button>
            <p v-if="comboMode" class="qb__muted-sm">先充值，到账后自动创建 Key 并显示调用示例（Key 明文只显示这一次）。</p>
            <p class="qb__muted-sm">默认设置：名称「默认 Key」、不限额、全部模型、永不过期。要设额度和范围请
              <a-link :hoverable="false" @click="goNewKey">新建</a-link>。</p>
          </template>
          <div v-if="created && created.id === keyId" class="qb__secret">
            <template v-if="created.secret">
              <CopyText :text="created.secret" class="qb__secret-text" />
              <div class="qb__secret-warn">只显示这一次，请立即保存。</div>
            </template>
            <div v-else class="qb__secret-warn">Key 已创建，但明文已显示过；需要明文请到 API Key 页重置。</div>
            <div v-if="!created.engineReady" class="qb__muted-sm">API Key 正在生效，通常 1 分钟内可用，期间调用可能失败。</div>
          </div>
        </section>

        <!-- ② 接入地址 + 模型名 + 调用示例 + 试调 -->
        <section v-if="!pinnedConflict" class="qb__sec">
          <div class="qb__step"><span class="qb__no">2</span>接入</div>
          <a-radio-group v-if="!embedKind" v-model="protocol" type="button" size="small" class="qb__tabs">
            <a-radio value="openai">OpenAI 格式</a-radio>
            <a-radio value="anthropic">Claude 格式</a-radio>
          </a-radio-group>
          <div class="qb__addr">
            <span class="qb__addr-k">接入地址</span>
            <CopyText :text="protocol === 'openai' || embedKind ? panel.base_url : panel.anthropic_base_url" />
          </div>
          <div class="qb__addr">
            <span class="qb__addr-k">模型名</span>
            <CopyText :text="modelName" />
          </div>
          <div v-if="pinned" class="qb__selection">
            <span class="qb__label">指定报价失败时</span>
            <a-radio-group v-model="fallback" size="small">
              <a-radio value="error">失败报错</a-radio>
              <a-radio v-if="pinnedQuote?.price_id" value="guard">变价停止</a-radio>
              <a-radio value="smart">平台另选一次</a-radio>
            </a-radio-group>
            <p v-if="guardedPrice" class="qb__muted-sm">
              示例和测试调用会核对当前价格版本。变价后返回 409，不扣费。自行接入时请保留 <code>X-ST-Expected-Price</code> 请求头。
            </p>
            <p v-else-if="fallback === 'smart'" class="qb__warn-text">
              仅带 <code>X-ST-Fallback: smart</code> 的请求允许另选，卖家和价格可能变化。在线体验和测试调用不带此请求头。
              <template v-if="!code.includes('X-ST-Fallback')">当前示例未启用另选。</template>
            </p>
          </div>
          <SupplyPreview
            v-if="keyId && modelName && !loading && !loadError && !issue"
            :key-id="keyId" :model="modelName" :call-type="exampleCallType(panel.kind, protocol, lang)"
            :smart="!!pinned && fallback === 'smart' && code.includes('X-ST-Fallback')"
          />
          <p v-if="!guardedPrice" class="qb__muted-sm">在 Cherry Studio、Cursor 等工具里填这两项和上面的 Key 即可。</p>
          <a-radio-group v-model="lang" type="button" size="small" class="qb__tabs">
            <a-radio value="curl">curl</a-radio>
            <a-radio value="python">Python</a-radio>
            <a-radio value="typescript">TS</a-radio>
            <a-radio v-if="!guardedPrice && !embedKind && protocol === 'anthropic'" value="claude_code">Claude Code</a-radio>
            <a-radio v-if="!embedKind && protocol === 'openai'" value="responses">Responses</a-radio>
            <a-radio v-if="!guardedPrice && !embedKind && protocol === 'openai'" value="codex">Codex</a-radio>
          </a-radio-group>
          <div class="qb__code">
            <a-button size="mini" type="text" class="qb__code-copy" aria-label="复制" @click="copyExample"><template #icon><IconCopy /></template></a-button>
            <pre>{{ code || '暂无示例' }}</pre>
          </div>
          <p class="qb__muted-sm">
            model 写 <span class="st-num">{{ modelName }}</span>。
            <template v-if="embedKind">接口 {{ kindEndpoints(panel.kind).join('、') }}，鉴权 Authorization: Bearer；{{ kindBillingNote(panel.kind) }}。</template>
            <template v-else-if="lang === 'codex' || lang === 'responses'">{{ RESPONSES_NOTE }}</template>
            <template v-else-if="protocol === 'openai'">接口 /v1/chat/completions，鉴权 Authorization: Bearer。</template>
            <template v-else-if="lang === 'claude_code'">model 写平台统一模型名；也可在 Claude Code 里用 /model 切换。</template>
            <template v-else>接口 /v1/messages，x-api-key 或 Authorization: Bearer 均可，两者不一致时以 Authorization 为准；/v1/messages/count_tokens 由平台本地计数，不转发、不计费。</template>
          </p>
          <p v-if="!embedKind && protocol === 'anthropic' && !panel.messages_native" class="qb__warn-text">
            该模型当前没有可命中的 Anthropic 原生协议挂牌，/v1/messages 请求会由平台转换格式（响应头 X-ST-Protocol-Converted: 1）。
          </p>
          <a-button type="primary" long size="large" class="qb__cta" :disabled="!code" @click="copyExample">复制调用示例</a-button>
          <!-- 与快速开始页一致，没有明文时按 Key ID 由平台代为试调，不再要求先重置 Key -->
          <KeyTryButton :key="modelName + ':new'" v-if="!embedKind && keyIsPlain && created?.secret" :secret="created.secret" :model="modelName" :expected-price="guardedPrice" />
          <KeyTryButton :key="modelName + ':' + keyId" v-else-if="!embedKind && panel.has_key && keyId" :key-id="keyId" :model="modelName" :expected-price="guardedPrice" />
        </section>

        <!-- ③ 余额 / 充值 -->
        <section class="qb__sec">
          <div class="qb__step qb__step--row">
            <span><span class="qb__no">3</span>余额</span>
            <span class="qb__balance" :class="{ low: lowBalance }"><Money :value="cash + gift" /></span>
            <a-button size="small" @click="rechargeVisible = true">充值</a-button>
          </div>
          <p v-if="gift > 0" class="qb__muted-sm">
            充值余额 <Money :value="cash" /> · 赠送余额 <Money :value="gift" />
          </p>
          <a-button v-if="lowBalance" type="primary" long status="danger" class="qb__low" @click="rechargeVisible = true">
            余额不足，去充值
          </a-button>
          <p v-if="panel.gift_only_warning" class="qb__warn-text">赠送余额只能用于平台自营报价，当前选择可能使用第三方报价。
            <a-link v-if="quotes.some(q => q.self_operated && q.can_buy && !q.mine)" @click="emit('self')">筛选平台自营</a-link>
            <template v-else>当前暂无可选自营报价。</template>
          </p>
        </section>
      </template>
    </template>

    <!-- ④ 常驻：中转披露短句 +「只用官方直连挂牌」（披露位置；不收进「高级」） -->
    <section v-if="!issue && !loadError" class="qb__sec qb__disclose">
      <p v-if="pinnedQuote?.source_tag === 'relay'" class="qb__privacy">
        该挂牌是中转来源，请求内容会经过卖家的中转站及其上游。
      </p>
      <p v-else-if="!pinned && !officialEffective" class="qb__privacy"><Term k="智能路由" />可能选中<Term k="中转" /><Term k="挂牌" />，请求内容会经过卖家的中转站及其上游。</p>
      <div v-if="loggedIn" class="qb__official-wrap">
        <div class="qb__official">
          <a-checkbox :model-value="officialEffective" :disabled="savingOfficial || !panel" @change="onOfficialToggle">
            只用官方直连挂牌
          </a-checkbox>
          <router-link to="/buy/routing" class="qb__muted-sm qb__link">全部路由设置</router-link>
        </div>
        <p class="qb__muted-sm">
          <template v-if="accountOfficial">账号设置已开启，对全部 API Key 生效。</template>
          <template v-else-if="keyOfficial">仅对 API Key「{{ selectedKey?.name }}」生效。</template>
          <template v-else-if="selectedKey">仅对 API Key「{{ selectedKey.name }}」生效。</template>
          <template v-else>尚未创建 API Key，勾选后将修改账号设置（对全部 API Key 生效），需确认。</template>
          <a-link v-if="selectedKey && !accountOfficial" size="mini" :disabled="savingOfficial" @click="confirmAccountOfficial(true)">改为账号设置</a-link>
        </p>
      </div>
      <p v-else class="qb__muted-sm">登录后可设「只用官方直连挂牌」，只走模型厂商官方接口。</p>
      <a-alert v-if="noOfficial" type="warning" class="qb__alert">该模型暂无官方直连挂牌，按当前设置无法调用，不会改用中转挂牌。</a-alert>
      <a-alert v-if="pinnedConflict" type="warning" class="qb__alert">
        {{ conflictText }}
        <div class="qb__conflict-acts">
          <a-link size="mini" @click="emit('browse')">重新选择报价</a-link>
          <a-link v-if="conflict === 'key' || conflict === 'both'" size="mini" :disabled="savingOfficial" @click="setKeyOfficial(false)">关闭该 API Key 的「只用官方直连」</a-link>
          <a-link v-if="conflict === 'account' || conflict === 'both'" size="mini" :disabled="savingOfficial" @click="confirmAccountOfficial(false)">关闭账号设置</a-link>
        </div>
      </a-alert>
      <a-alert v-if="!pinned && loggedIn && panel?.no_clean_warning" type="warning" class="qb__alert">
        该模型仅有「附加提示词由买家承担」的挂牌，按当前设置无法调用。可在 <router-link to="/buy/routing?adv=1">路由配置 › 高级设置</router-link>中允许此类挂牌，或指定挂牌。
      </a-alert>
    </section>

    <a-collapse v-if="!issue && !loadError" :bordered="false" class="qb__adv">
      <a-collapse-item key="adv" header="开发者用法">
        <div class="qb__adv-body">
          <p class="qb__muted-sm">
            指定挂牌时 model 写「模型名@短码」。响应头 <code>X-ST-Request-Id</code> 是请求 ID（出错时拿它在「用量明细」查原因），<code>X-ST-Listing</code>
            是实际命中的挂牌短码，<code>X-ST-Source</code> 是该挂牌的来源（official 官方直连 / relay 中转）。出错时错误体里的 <code>help</code> 是控制台里去哪改的页面路径。
          </p>
        </div>
      </a-collapse-item>
    </a-collapse>

    <RechargeModal v-model:visible="rechargeVisible" entry="quick_buy" :suggest-micros="suggest" @paid="onPaid" />
  </div>
</template>

<style scoped>
.qb { scroll-margin-top: 76px; min-width: 0; padding: 16px 18px; display: flex; flex-direction: column; gap: 4px; transition: box-shadow 0.3s; }
.qb.is-focus { box-shadow: 0 0 0 2px var(--st-primary-fill); }
.qb__title { display: flex; align-items: center; justify-content: space-between; gap: 8px; font-size: 16px; font-weight: 600; margin-bottom: 4px; }
@media (min-width: 1101px) { .qb__trial { display: none; } }
.qb__sec { min-width: 0; padding: 10px 0; border-top: 1px solid var(--st-table-line); display: flex; flex-direction: column; gap: 6px; }
.qb__sec:first-of-type { border-top: none; }
.qb__step { font-size: 14px; font-weight: 600; display: flex; align-items: center; gap: 8px; }
.qb__step--row { justify-content: space-between; }
.qb__no {
  display: inline-flex;
  width: 18px;
  height: 18px;
  border-radius: 50%;
  background: var(--st-primary-fill);
  color: var(--st-bg-card);
  font-size: 12px;
  align-items: center;
  justify-content: center;
  margin-right: 6px;
}
.qb__muted { font-size: 12px; color: var(--st-text-3); margin: 0; line-height: 18px; }
.qb__muted-sm { font-size: 12px; color: var(--st-text-3); margin: 0; line-height: 18px; }
.qb__addr { display: flex; align-items: center; gap: 8px; font-size: 13px; min-width: 0; }
.qb__addr-k { flex: none; width: 56px; color: var(--st-text-3); font-size: 12px; }
.qb__addr :deep(*) { min-width: 0; word-break: break-all; }
.qb__center { text-align: center; }
.qb__link { text-decoration: none; }
.qb__selection { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 10px; font-size: 13px; overflow-wrap: anywhere; }
.qb__fixed { font-size: 13px; }
.qb__unit { font-size: 11px; color: var(--st-text-3); margin-left: 4px; }
.qb__label { font-size: 12px; color: var(--st-text-3); }
.qb__official { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.qb__official-wrap { display: flex; flex-direction: column; gap: 2px; }
.qb__conflict-acts { display: flex; flex-wrap: wrap; gap: 4px 12px; margin-top: 4px; }
.qb__alert { margin: 2px 0; }
.qb__privacy { font-size: 12px; color: var(--st-warning); margin: 0; line-height: 18px; }
.qb__keyrow { display: flex; gap: 8px; }
:deep(.qb__key) { flex: 1; min-width: 0; }
.qb__secret { background: var(--st-success-light); border: 1px solid var(--st-success); border-radius: 4px; padding: 8px 10px; }
.qb__secret-text { width: 100%; font-size: 12px; word-break: break-all; }
.qb__secret-warn { font-size: 12px; color: var(--st-danger); }
.qb__balance { font-size: 18px; margin-left: auto; margin-right: 8px; }
.qb__balance.low { color: var(--st-danger); }
.qb__low { margin-top: 4px; }
.qb__warn-text { font-size: 12px; color: var(--st-warning); margin: 0; line-height: 18px; }
.qb__tabs { margin-bottom: 2px; display: flex; flex-wrap: wrap; row-gap: 4px; }
.qb__code { position: relative; background: var(--st-ink); border-radius: 4px; }
.qb__code pre {
  margin: 0;
  padding: 10px 12px;
  color: var(--st-topbar-text);
  font-family: var(--st-mono);
  font-size: 12px;
  line-height: 18px;
  white-space: pre-wrap;
  word-break: break-all;
  max-height: 260px;
  overflow: auto;
}
.qb__code-copy { position: absolute; right: 4px; top: 4px; color: var(--st-text-4); }
.qb__cta { margin-top: 6px; }
.qb__adv { border-top: 1px solid var(--st-table-line); }
.qb__adv :deep(.arco-collapse-item-header) { font-size: 13px; font-weight: 600; padding-left: 20px; }
.qb__adv :deep(.arco-collapse-item-content) { padding: 0 4px; }
.qb__adv-body { display: flex; flex-direction: column; gap: 6px; padding-bottom: 6px; }
.qb__disclose { gap: 4px; }
.qb__ack { background: var(--st-warning-light); border-radius: 4px; padding: 6px 10px; font-size: 12px; line-height: 18px; }
.qb__ack :deep(.arco-checkbox-label) { font-size: 12px; line-height: 18px; }
code { font-family: var(--st-mono); font-size: 11px; }
</style>
