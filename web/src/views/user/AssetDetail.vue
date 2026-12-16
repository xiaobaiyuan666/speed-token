<script setup lang="ts">
/**
 * 资产详情：资产配置、挂牌、验真报告、审核记录、版本历史；暂停、恢复、下架、更换 Key、改价、修改配置。
 * 页面结构（功能一个不少、地址不变）：
 * - 页头：添加模型（主按钮）、批量改价；「更多」里上面是更换 Key、修改配置，下面是全部挂牌的暂停 / 恢复 / 撤回审核 / 下架。
 * - 3 个页签：挂牌与价格（原「挂牌」页签原样）；运行记录（原验真报告 / 审核记录 / 版本历史三个页签，用分段按钮切换，各列表内容不变）；
 *   接入配置（原页签上方的「接入配置」卡片，每行旁边「修改」直接打开修改配置弹窗的对应分栏，Key 尾号旁「更换 Key」，
 *   Responses API 开关照旧；底部「按挂牌修改」链到限速、上游模型名与附加提示词、数据政策两栏，另有名称与超时；
 *   代理近 24 小时有失败或最近检测连通失败时页签名打红点）。
 * - 挂牌价格旁只显示一个「定价方式」（手动 / 跟随上游成本 / 跟随本站最低价 / 跟随指导价，platform-utils.pricingMode）与「由 xx 自动维护」，
 *   剩余改价次数注明系统用掉的（price_changes_system）；原「自动调价」按钮改为「定价方式」弹窗（PricingModeModal），跟随上游成本也在这里切换。
 * - 页签写在地址栏：?tab=listings|records|settings，运行记录再带 ?log=reports|reviews|versions；老值 ?tab=reports 等照旧可用（AssetDetail/tabs.ts）。
 * 出站代理：接入配置显示代理与近 24 小时代理失败；「修改配置 → 出站代理」配置、更换或去掉（PUT /sell/assets/{id}/proxy）——
 * 草稿资产直接生效并重新检测；有在售挂牌的走快速验真，验真流量走新代理、正式流量照旧，通过后切换（待生效横幅显示新代理）。
 */
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import CaseBanner from './SellCases/CaseBanner.vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import StatusTag from '@/components/StatusTag.vue'
import SourceTag from '@/components/SourceTag.vue'
import Money from '@/components/Money.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import CopyText from '@/components/CopyText.vue'
import Term from '@/components/Term.vue'
import { isApiError } from '@/api/errors'
import { getEligibility, type SellEligibility } from '@/api/console/sell-onboarding'
import { getSellHint } from '@/api/console/hall'
import {
  changeAssetBaseUrl,
  changeAssetProxy,
  delistListing,
  getAsset,
  getAssetVersions,
  listAssetReviews,
  listListingVerifications,
  patchAsset,
  patchListing,
  pauseListing,
  resumeListing,
  rotateAssetKey,
  withdrawListingReview,
  type AssetDetail,
  type AssetVersion,
  type AssetVersionsResp,
  type ListingPatch,
  type SellerListing,
  type SellerReviewRecord,
  type VerificationList,
  type VerificationReport,
} from '@/api/console/sell-listings'
import { useSessionStore } from '@/stores/session'
import { formatLatency, formatNumber, formatPercent, formatTime, formatTokens } from '@/utils/format'
import { cacheHitText, formatOverheadDist, formatPerRequest, OVERHEAD_BEARER_HELP, overheadSpan, pendingBearerText, perRequestText } from '@/utils/overhead'
import type { OverheadBearer } from '@/api/types'
import {
  checkProxyForm,
  dropsSavedAuth,
  emptyProxyForm,
  PROXY_DROP_AUTH_CONFIRM,
  PROXY_UNCHANGED_TEXT,
  proxyFailureSummary,
  proxyText,
  sameAsSaved,
  toProxyInput,
  type ProxyForm,
} from '@/utils/proxy'
import ProxyFields from './AssetDetail/ProxyFields.vue'
import DataPolicyFields from '@/components/DataPolicyFields.vue'
import { DATA_POLICY_HELP, checkPolicyForm, formToPolicy, pendingPolicyText, policyBrief, policyToForm, samePolicy, emptyPolicyForm, type DataPolicyForm } from '@/utils/datapolicy'
import PriceChangeForm from './AssetDetail/PriceChangeForm.vue'
import UpstreamCostPanel from './AssetDetail/UpstreamCostPanel.vue'
import { getAssetCost, listPlatforms, type AssetPlatformFields, type SyncMode } from '@/api/console/sell-platforms'
import { changesLeftText, pricingMode } from './PlatformDetail/platform-utils'
import BatchPriceModal from './AssetDetail/BatchPriceModal.vue'
import PricingModeModal from './AssetDetail/PricingModeModal.vue'
import { listPriceRules, PRICE_RULE_OUTCOME, priceToCap, type PriceRule } from '@/api/console/sell-pricing'
import SelfTestModal from './AssetDetail/SelfTestModal.vue'
import CapsModal from './AssetDetail/CapsModal.vue'
import CapBadges from '@/components/CapBadges.vue'
import { isEmbedLike as kindEmbed, kindLabel as kindName, kindTagColor as kindColor } from '@/utils/model-kind'
import { formatTokenCount, type CapsView } from '@/utils/caps'
import StatementModal from './AssetDetail/StatementModal.vue'
import ReportGroups from './AssetDetail/ReportGroups.vue'
import { runResume } from './AssetDetail/resume-flow'
import { recoverySummary } from './MyListings/recovery-result'
import { recoveryGuide } from '@/utils/todo-view'
import { requestRecheck } from './AssetDetail/recheck'
import PauseNoteModal from './AssetDetail/PauseNoteModal.vue'
import { confirmAssetBulk } from './AssetDetail/bulk-flow'
import type { AssetBulkKind } from './AssetDetail/asset-bulk'
import { parseTabQuery, resolveTab, tabQuery, type ConfigTab, type LogKind, type TabState, type TabTarget } from './AssetDetail/tabs'
import {
  canReverify,
  canSellerResume,
  checkDisplayNote,
  errText,
  isSystemPaused,
  pauseText,
  ppm,
  PROTOCOL_TEXT,
  REVIEW_STATUS_TEXT,
  REVIEW_TYPE_TEXT,
  showErr,
  triggerText,
  up,
  verdictColor,
  VERSION_CHANGE_TEXT,
} from './AssetDetail/sell-utils'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const id = computed(() => String(route.params.id))

const asset = ref<AssetDetail | null>(null)
const loading = ref(true)
const notFound = ref(false)
const loadError = ref('')
const elig = ref<SellEligibility | null>(null)
const frozen = computed(() => session.sellFrozen || !!elig.value?.frozen)
const noteTarget = ref<SellerListing | null>(null)
function guideOf(l: SellerListing) { return recoveryGuide(l, frozen.value) }
const listings = computed(() => asset.value?.listings ?? [])
const focusId = computed(() => typeof route.query.listing_id === 'string' ? route.query.listing_id : '')
const focused = computed(() => focusId.value ? listings.value.find((l) => l.id === focusId.value) : undefined)
const focusQuality = computed(() => !!focusId.value && route.query.action === 'quality')
function clearFocus() {
  void router.replace({ query: { ...route.query, listing_id: undefined, action: undefined } })
}

/** 上游平台的分组资产：资产 DTO 追加的平台字段 */
const platformInfo = computed(() => (asset.value as (AssetDetail & AssetPlatformFields) | null) ?? null)
const platformId = computed(() => platformInfo.value?.platform_id ?? null)

/* ---------------- 页签：挂牌与价格 / 运行记录 / 接入配置，状态写在地址栏 ---------------- */
const view = reactive<TabState>(parseTabQuery(route.query))
/** 跳到某个页签；老页签名（reports / reviews / versions）落到运行记录的对应列表 */
function goTab(t: TabTarget) {
  Object.assign(view, resolveTab(t, view.log))
}
/** 当前打开的运行记录列表；不在运行记录页签时为 null */
const activeLog = computed<LogKind | null>(() => (view.tab === 'records' ? view.log : null))
const onThisPage = () => route.path === `/sell/assets/${route.params.id}`
// 页签变了写回地址栏（router.replace，不加历史记录，其他参数保留）。
// 全局 scrollBehavior 每次导航都回到顶部，这里只换参数，切页签不该跳到顶：记下滚动位置，导航完成后放回
watch(
  () => [view.tab, view.log] as const,
  () => {
    if (!onThisPage()) return
    const q = tabQuery(view, route.query)
    if (route.query.tab === q.tab && route.query.log === q.log) return
    const y = window.scrollY
    void router
      .replace({ query: q as Record<string, string> })
      .then(() => nextTick())
      .then(() => requestAnimationFrame(() => window.scrollTo({ top: y })))
  },
)
/** 接入配置有问题（代理近 24 小时失败、最近检测连通失败）时在页签名上打红点，免得收进第三个页签后看不到 */
const settingsAlert = computed(() => {
  const a = asset.value
  return !!a && (!!proxyFailureSummary(a.proxy) || a.latest_probe?.connectivity === 'fail')
})
// 地址栏变了（前进后退、站内链接带参数）同步页签
watch(
  () => [route.query.tab, route.query.log],
  () => {
    if (!onThisPage()) return
    const s = parseTabQuery(route.query)
    if (s.tab !== view.tab || s.log !== view.log) Object.assign(view, s)
  },
)

let logLoadedFor = ''
async function load() {
  loadError.value = ''
  try {
    asset.value = await getAsset(id.value, { silent: true })
    notFound.value = false
    // 成本与同步页签只给上游平台的分组资产；不是平台资产却带了 ?tab=cost 时落回挂牌与价格
    if (view.tab === 'cost' && !platformId.value) view.tab = 'listings'
    loadLatestReports()
    void loadRules()
    void loadFollow()
    // 直接带 ?tab=records 打开时，资产读到后再拉当前列表（每个资产只拉一次，之后由页签切换触发）
    if (logLoadedFor !== id.value) {
      logLoadedFor = id.value
      if (activeLog.value === 'reports' && focused.value) reportListing.value = focused.value.id
      else openLog(activeLog.value)
      // 仅在本人的目标挂牌仍符合条件时打开操作，不自动提交。
      const target = focused.value
      if (target && route.query.action === 'replace_key' && !asset.value.pending_change && !frozen.value) {
        const action = guideOf(target).action
        if (action === 'replace_key' || (action === 'resume' && recoverySummary(target)?.replaceKey)) rotate.visible = true
      }
      if (target && route.query.action === 'reprice' && guideOf(target).action === 'reprice') repriceBySuggest(target)
    }
  } catch (e) {
    if (isApiError(e) && e.status === 404) notFound.value = true
    else loadError.value = errText(e)
  } finally {
    loading.value = false
  }
}

onMounted(async () => {
  load()
  try {
    elig.value = await getEligibility()
  } catch {
    elig.value = null
  }
})
watch(id, () => {
  loading.value = true
  reports.value = {}
  versions.value = null
  reportListing.value = ''
  load()
})

/* ---------------- 横幅：驳回、系统 / 运营暂停 ---------------- */
const latestReport = ref<Record<string, VerificationReport | undefined>>({})
async function loadLatestReports() {
  // 人工驳回的原因已在 reject_reason 里；验真未通过的还要读报告拿失败组的修复建议
  const need = listings.value.filter(
    (l) => (l.status === 'rejected' && l.reject_source !== 'review') || isSystemPaused(l) || l.sub_status === 'need_more',
  )
  await Promise.all(
    need.map(async (l) => {
      try {
        const r = await listListingVerifications(l.id, { page: 1, page_size: 1 }, { silent: true })
        latestReport.value[l.id] = r.items[0]
      } catch {
        /* 横幅只少一句原因 */
      }
    }),
  )
}
/** 平台采购预留（卖家视角，后端 asset.POReservation） */
const poReservations = computed(() => asset.value?.po_reservations ?? [])

const banners = computed(() =>
  listings.value
    .filter(l => !focusId.value || l.id === focusId.value)
    .filter((l) => l.status === 'rejected' || isSystemPaused(l) || l.sub_status === 'need_more')
    .map((l) => {
      const rep = latestReport.value[l.id]
      let text = ''
      let kind: 'error' | 'warning' = 'error'
      if (l.status === 'rejected') {
        const why =
          l.reject_reason || (l.latest_review?.status === 'rejected' && l.latest_review.opinion ? l.latest_review.opinion : rep?.conclusion || '审核未通过')
        text = `${l.model_code} 已驳回：${why}（${formatTime(l.status_changed_at, 'MM-DD HH:mm')}）`
      } else if (l.sub_status === 'need_more') {
        kind = 'warning'
        text = `${l.model_code} 被要求补充：${l.latest_review?.opinion || '请按运营意见修改后重新提交'}`
      } else {
        kind = ['operator', 'fingerprint', 'metering', 'overhead', 'po_exclusive', 'upstream_cost'].includes(l.pause_reason ?? '') ? 'warning' : 'error'
        const guide = guideOf(l)
        const reason = pauseText(l.pause_reason)
        text = `${l.model_code} · ${reason}（${formatTime(l.paused_at, 'MM-DD HH:mm')}）`
        if (l.pause_note) text += ` · ${l.pause_note}`
        if (l.pause_reason === 'overhead') {
          text += `。每次附加提示词${l.overhead_baseline_tokens !== null ? `由约 ${formatTokens(l.overhead_baseline_tokens)}` : ''}增至约 ${formatTokens(l.overhead_last_tokens)} token`
        }
        text += `。${guide.text}${guide.next ? ' · ' + formatTime(guide.next, 'MM-DD HH:mm') : ''}`
      }
      return { l, text, kind, rep }
    }),
)

/* ---------------- 挂牌操作 ---------------- */
const busy = ref<Record<string, boolean>>({})
/** 亏损暂停（upstream_cost）：平台分组资产到「成本与同步」按建议价改价；其他情况打开改价 */
function repriceBySuggest(l: SellerListing) {
  if (platformId.value) view.tab = 'cost'
  else openPrice(l)
}
async function act(l: SellerListing, fn: () => Promise<unknown>, ok: string) {
  busy.value[l.id] = true
  try {
    await fn()
    Message.success(ok)
    await load()
  } catch (e) {
    showErr(e)
  } finally {
    busy.value[l.id] = false
  }
}

function confirmPause(l: SellerListing) {
  Modal.confirm({
    title: `暂停 ${l.model_code}？`,
    content: '暂停后该挂牌不再接收新请求，进行中的请求照常完成并计费。',
    okText: '暂停',
    onOk: () => act(l, () => pauseListing(l.id, { silent: true }), '已暂停'),
  })
}
// 恢复前先跑一次上游连通检测，通过才恢复、未通过保持暂停并提示原因
let resumeAlive = true
onBeforeUnmount(() => (resumeAlive = false))
async function resume(l: SellerListing) {
  busy.value[l.id] = true
  try {
    await runResume(() => resumeListing(l.id, { silent: true }), () => resumeAlive)
    if (resumeAlive) await load()
  } catch (e) {
    showErr(e)
  } finally {
    busy.value[l.id] = false
  }
}
function confirmWithdraw(l: SellerListing) {
  Modal.confirm({
    title: `撤回 ${l.model_code} 的审核？`,
    content: '撤回后挂牌回到草稿，可以修改后重新提交（重新提交会再次验真）。',
    okText: '撤回',
    onOk: () => act(l, () => withdrawListingReview(l.id, { silent: true }), '已撤回，挂牌回到草稿'),
  })
}

// 下架：需输入模型名确认
const delist = reactive({ visible: false, target: null as SellerListing | null, input: '', saving: false })
function openDelist(l: SellerListing) {
  Object.assign(delist, { visible: true, target: l, input: '', saving: false })
}
async function doDelist(): Promise<boolean> {
  const l = delist.target
  if (!l || delist.input.trim() !== l.model_code) {
    Message.warning(`请输入模型名「${l?.model_code}」确认`)
    return false
  }
  delist.saving = true
  try {
    await delistListing(l.id, { silent: true })
    Message.success('已下架')
    load()
    return true
  } catch (e) {
    showErr(e)
    return false
  } finally {
    delist.saving = false
  }
}

// 自动调价规则、批量改价、降到上限
const rules = ref<Record<string, PriceRule>>({})
async function loadRules() {
  try {
    const r = await listPriceRules(id.value, { silent: true })
    rules.value = Object.fromEntries(r.rules.map((x) => [x.listing_id, x]))
  } catch {
    rules.value = {}
  }
}
const ruleModal = reactive({ visible: false, target: null as SellerListing | null })
const batchVisible = ref(false)
const canBatch = computed(() => listings.value.some((l) => l.status === 'listed' || l.status === 'paused'))
function ruleText(r: PriceRule) {
  const pct = `${r.ratio_ppm / 10_000}%`
  return r.mode === 'market' ? `跟本站当前最低价减 ${pct}` : `指导价的 ${pct}`
}
const ruleNeedsYou = (r?: PriceRule) => !!r && r.enabled && (r.last_outcome === 'need_seller' || r.last_outcome === 'repeat')

/**
 * 每条挂牌只显示一个「定价方式」。上游平台的分组资产另读各挂牌的「跟随上游成本」开关与平台的成本同步方式；
 * 不是平台资产时 follows 为空（定价方式里不出现「跟随上游成本」）。读失败按读不到处理，不影响页面。
 */
const follows = ref<Record<string, boolean> | null>(null)
const syncMode = ref<SyncMode | null>(null)
async function loadFollow() {
  const pid = platformId.value
  if (!pid) {
    follows.value = null
    return
  }
  try {
    const [c, ps] = await Promise.all([getAssetCost(id.value, { silent: true }), listPlatforms({ silent: true }).catch(() => null)])
    follows.value = Object.fromEntries(c.listings.map((x) => [x.listing_id, x.follow]))
    syncMode.value = ps?.items?.find((p) => p.id === pid)?.sync_mode ?? null
  } catch {
    follows.value = null
  }
}
const followOf = (l: SellerListing): boolean | null => (follows.value ? follows.value[l.id] ?? false : null)
const modeOf = (l: SellerListing) => pricingMode({ rule: rules.value[l.id] ?? null, follow: followOf(l), syncMode: syncMode.value })
function onModeDone() {
  void loadRules()
  void loadFollow()
}
async function toCap(l: SellerListing) {
  busy.value[l.id] = true
  try {
    const r = await priceToCap(l.id, { silent: true })
    Message.success(`已降到上限，${formatTime(r.version.effective_from, 'HH:mm')} 生效；今天还能改价 ${r.changes_left} 次`)
    load()
  } catch (e) {
    showErr(e)
  } finally {
    busy.value[l.id] = false
  }
}

// 改价
const price = reactive({ visible: false, target: null as SellerListing | null })
function openPrice(l: SellerListing) {
  Object.assign(price, { visible: true, target: l })
}
function onPriceDone() {
  price.visible = false
  load()
}

// 自测、说明材料
const selfTest = reactive({ visible: false, target: null as SellerListing | null })
/** 能力声明 */
const capsEdit = reactive({ visible: false, target: null as SellerListing | null })
function openCaps(l: SellerListing) {
  capsEdit.target = l
  capsEdit.visible = true
}
function onCapsSaved(id: string, caps: CapsView) {
  const l = listings.value.find((x) => x.id === id)
  if (l) l.capabilities = caps
}
function promiseLine(l: SellerListing): string {
  const d = l.capabilities?.declared
  if (!d) return ''
  const parts: string[] = []
  if (d.context_length) parts.push(`上下文 ${formatTokenCount(d.context_length)}`)
  if (d.max_output) parts.push(`最大输出 ${formatTokenCount(d.max_output)}`)
  if (d.ttft_p50_ms) parts.push(`首字 P50 ≤ ${d.ttft_p50_ms} ms`)
  return parts.length ? `承诺：${parts.join(' · ')}` : ''
}
const statement = reactive({ visible: false, target: null as SellerListing | null })

// 申请重新验真
async function confirmReverify(l: SellerListing) {
  const owner = session.account?.id
  const assetId = id.value
  if (busy.value[l.id]) return
  busy.value[l.id] = true
  try {
    await requestRecheck(l, () => {
      viewReport(l)
      void load()
      void loadReports()
    }, () => resumeAlive && id.value === assetId && owner === session.account?.id && !frozen.value)
  } finally {
    busy.value[l.id] = false
  }
}

function goResubmit() {
  router.push({ path: `/sell/assets/${id.value}/edit`, query: { step: '2' } })
}
function goAddModel() {
  router.push({ path: `/sell/assets/${id.value}/edit`, query: { step: '2' } })
}
function viewReport(l: SellerListing) {
  goTab('reports')
  reportListing.value = l.id
}

/* ---------------- 资产级批量（与上游平台详情分组表共用 bulk-flow） ---------------- */
function bulk(kind: AssetBulkKind) {
  const a = asset.value
  if (!a) return
  confirmAssetBulk(kind, a.id, { alive: () => resumeAlive, reload: load, onError: showErr })
}

/* ---------------- 更换 Key ---------------- */
const rotate = reactive({ visible: false, key: '', saving: false })
async function doRotate(): Promise<boolean> {
  const k = rotate.key.trim()
  if (!k) {
    Message.warning('请输入新的 API Key')
    return false
  }
  if (/\s/.test(k)) {
    Message.warning('API Key 不能包含空白字符')
    return false
  }
  rotate.saving = true
  try {
    const r = await rotateAssetKey(id.value, { api_key: k }, { silent: true })
    Message.success(r.mode === 'pending' ? `新 Key ${r.key_masked} 已保存，正在快速验真；通过后生效，期间旧 Key 继续服务` : `新 Key ${r.key_masked} 已保存，正在重新检测`)
    rotate.key = ''
    load()
    return true
  } catch (e) {
    showErr(e)
    return false
  } finally {
    rotate.saving = false
  }
}

/* ---------------- 修改配置 ---------------- */
const cfg = reactive({
  visible: false,
  tab: 'basic' as ConfigTab,
  saving: false,
  name: '',
  summary: '',
  stream: 60,
  total: 600,
  url: '',
  listingId: '',
  rpm: 60,
  tpm: 200000,
  upstream: '',
  bearer: 'seller' as OverheadBearer,
  /** 数据政策页签：单独选挂牌（已下架以外都能改） */
  policyListingId: '',
  policy: emptyPolicyForm() as DataPolicyForm,
})
// 须在 bearerNeedsNotice 的 watch 之前声明（watch 建立时就会读它，放在后面会因暂时性死区报错、整页空白）
const cfgListing = computed(() => listings.value.find((x) => x.id === cfg.listingId))
/** 数据政策可改的挂牌：已下架以外（草稿、驳回、验真中、待审核直接改；在售、暂停对买家更不利的改动公示后生效） */
const policyListings = computed(() => listings.value.filter((l) => l.status !== 'delisted'))
const policyListing = computed(() => listings.value.find((x) => x.id === cfg.policyListingId))
function pickPolicyListing(lid: string) {
  cfg.policyListingId = lid
  const l = listings.value.find((x) => x.id === lid)
  cfg.policy = policyToForm(l ? (l.data_policy_pending ?? l.data_policy) : null)
}
/** 修改配置 → 出站代理 的表单（凭证只在内存里，关闭弹窗即清空） */
const proxyForm = reactive<ProxyForm>(emptyProxyForm())
/** 有在售 / 暂停的挂牌：换代理走快速验真，否则直接生效并重新检测 */
const hasLive = computed(() => listings.value.some((l) => l.status === 'listed' || l.status === 'paused'))
const editableListings = computed(() => listings.value.filter((l) => ['listed', 'paused', 'draft', 'rejected'].includes(l.status)))
/** 打开修改配置弹窗；接入配置页签各行的「修改」直接打开到对应分栏，默认名称与超时 */
function openConfig(tab: ConfigTab = 'basic') {
  const a = asset.value!
  Object.assign(cfg, {
    visible: true,
    tab,
    saving: false,
    name: a.name,
    summary: a.summary ?? '',
    stream: a.stream_timeout_sec,
    total: a.timeout_sec,
    url: '',
  })
  Object.assign(proxyForm, emptyProxyForm(), a.proxy ? { scheme: a.proxy.scheme, host: a.proxy.host, port: a.proxy.port } : {})
  pickListing(editableListings.value[0]?.id ?? '')
  pickPolicyListing(policyListings.value[0]?.id ?? '')
}
function pickListing(lid: string) {
  cfg.listingId = lid
  const l = listings.value.find((x) => x.id === lid)
  if (l) Object.assign(cfg, { rpm: l.rpm_limit, tpm: l.tpm_limit, upstream: l.upstream_model, bearer: l.overhead_bearer_pending ?? l.overhead_bearer })
}
/** 承担方式目标值相对现状（含公示中的切换）是否变化 */
function bearerChanged(l: SellerListing): boolean {
  return cfg.bearer !== (l.overhead_bearer_pending ?? l.overhead_bearer)
}
/** 在售 / 暂停挂牌改为买家承担：要公示，先二次确认 */
const bearerNeedsNotice = computed(() => {
  const l = cfgListing.value
  return !!l && ['listed', 'paused'].includes(l.status) && cfg.bearer === 'buyer' && l.overhead_bearer !== 'buyer' && bearerChanged(l)
})
// 承担方式 seller→buyer 的公示时长沿用系统设置 price_raise_notice_hours（与涨价公示期相同），从卖家价格参考接口读；
// 读不到时文案不写具体时长
const bearerNoticeHours = ref<number | null>(null)
const bearerNoticeText = computed(() => (bearerNoticeHours.value ? `公示 ${bearerNoticeHours.value} 小时` : '公示期（与涨价公示期相同）'))
watch(bearerNeedsNotice, async (need) => {
  const code = cfgListing.value?.model_code
  if (!need || !code || bearerNoticeHours.value) return
  try {
    bearerNoticeHours.value = (await getSellHint(code, { silent: true })).price_raise_notice_hours || null
  } catch {
    bearerNoticeHours.value = null
  }
})
/** 确认弹窗第一句：「平台实测该挂牌每次附加约 4,100～22,860 输入 token（附加量不固定）。买家每次约 ¥0.005，最高 ¥0.046；买家余额按最高额预检。」 */
function bearerConfirmLead(l: SellerListing): string {
  const max = l.overhead_tokens
  if (max === null || max === undefined) return '平台还没有实测该挂牌的附加提示词。'
  if (max === 0) return '平台实测该挂牌没有附加提示词。'
  const span = `平台实测该挂牌每次附加约 ${overheadSpan(l.overhead_min_tokens, max)} 输入 token${l.overhead_unstable ? '（附加量不固定）' : ''}。`
  const exp = l.overhead_cost_micros
  if (exp === null || exp === undefined) return span
  const hi = l.overhead_cost_max_micros
  const cost = hi === null || hi === undefined || String(hi) === String(exp)
    ? `买家每次约 ${formatPerRequest(exp)}`
    : `买家每次约 ${formatPerRequest(exp)}，最高 ${formatPerRequest(hi)}`
  return `${span}${cost}；买家余额按最高额预检。`
}
function confirmBuyerBearer(l: SellerListing): Promise<boolean> {
  return new Promise((resolve) => {
    Modal.warning({
      title: '改为「附加提示词由买家承担」？',
      content:
        `${bearerConfirmLead(l)}` +
        `变更${bearerNoticeText.value}后生效，公示期内报价表提示买家；生效后，未打开「允许附加提示词的挂牌」的买家的智能路由不再选中该挂牌，每次多出的输入也会占用你声明的 TPM。公示期内可改回纯净计费撤销。`,
      hideCancel: false,
      okText: '确认变更',
      onOk: () => resolve(true),
      onCancel: () => resolve(false),
    })
  })
}
const urlHostChanged = computed(() => {
  try {
    return !!cfg.url && new URL(cfg.url.trim()).hostname !== asset.value?.base_host
  } catch {
    return false
  }
})
// 声明上游原生支持 Responses API：直接生效，不进审核
const rspSaving = ref(false)
async function setResponsesNative(v: boolean) {
  const a = asset.value
  if (!a) return
  rspSaving.value = true
  try {
    await patchAsset(a.id, { responses_native: v }, { silent: true })
    a.responses_native = v
    Message.success(v ? '已声明原生支持 Responses API' : '已关闭，Responses API 请求由平台兼容处理')
  } catch (e) {
    showErr(e)
  } finally {
    rspSaving.value = false
  }
}

async function saveConfig(): Promise<boolean> {
  const a = asset.value!
  cfg.saving = true
  try {
    if (cfg.tab === 'basic') {
      const noteErr = checkDisplayNote(cfg.summary)
      if (!cfg.name.trim()) throw new Error('资产名称必填')
      if (noteErr) throw new Error(`展示说明${noteErr}`)
      if (cfg.stream > cfg.total) throw new Error('首字超时不能大于总超时')
      await patchAsset(a.id, { name: cfg.name.trim(), summary: cfg.summary.trim(), timeout_sec: cfg.total, stream_timeout_sec: cfg.stream }, { silent: true })
      Message.success('已保存')
    } else if (cfg.tab === 'url') {
      const u = cfg.url.trim()
      if (!/^https:\/\//i.test(u)) throw new Error('接口地址必须以 https:// 开头')
      const r = await changeAssetBaseUrl(a.id, { base_url: u }, { silent: true })
      Message.success(
        r.mode === 'direct'
          ? '接口地址已更新，正在重新检测'
          : r.full_review
            ? '主机名已变更，需完整验真并人工审核，通过前原配置继续服务'
            : '已提交，快速验真通过后切换，通过前旧版本继续服务',
      )
    } else if (cfg.tab === 'proxy') {
      if (!(await saveProxy())) return false
    } else if (cfg.tab === 'policy') {
      const l = policyListing.value
      if (!l) throw new Error('请选择挂牌')
      const err = checkPolicyForm(cfg.policy)
      if (err) throw new Error(err)
      const next = formToPolicy(cfg.policy)
      if (samePolicy(next, l.data_policy_pending ?? l.data_policy)) throw new Error('数据政策没有变化')
      const r = await patchListing(l.id, { data_policy: next }, { silent: true })
      Message.success(
        r.data_policy_mode === 'scheduled'
          ? `这次改动对买家更不利，将于 ${formatTime(r.data_policy_effective_at, 'MM-DD HH:mm')} 起生效，公示期内报价表提示买家；改回原值可撤销。`
          : r.data_policy_mode === 'cancelled'
            ? '已撤销公示中的数据政策变更。'
            : '数据政策已更新。',
      )
    } else {
      const l = cfgListing.value
      if (!l) throw new Error('请选择挂牌')
      const body: ListingPatch = {}
      if (cfg.rpm !== l.rpm_limit) body.rpm_limit = cfg.rpm
      if (cfg.tpm !== l.tpm_limit) body.tpm_limit = cfg.tpm
      if (cfg.upstream.trim() !== l.upstream_model) body.upstream_model = cfg.upstream.trim()
      if (bearerChanged(l)) body.overhead_bearer = cfg.bearer
      if (!Object.keys(body).length) throw new Error('配置没有变化')
      if (bearerNeedsNotice.value && !(await confirmBuyerBearer(l))) return false
      const r = await patchListing(l.id, body, { silent: true })
      const bearerText =
        r.overhead_bearer_mode === 'scheduled'
          ? `附加提示词承担方式将于 ${formatTime(r.overhead_bearer_effective_at, 'MM-DD HH:mm')} 起改为买家承担。`
          : r.overhead_bearer_mode === 'cancelled'
            ? '已撤销公示中的承担方式变更。'
            : r.overhead_bearer_mode === 'direct'
              ? '承担方式已更新。'
              : ''
      const configChanged = body.rpm_limit !== undefined || body.tpm_limit !== undefined || body.upstream_model !== undefined
      Message.success(
        !configChanged
          ? bearerText
          : (r.mode === 'direct'
              ? '已保存'
              : r.model_identity_check
                ? '已提交：快速验真并检测模型身份，通过后切换；结果存疑时转人工复核'
                : '已提交：快速验真通过后切换，通过前旧配置继续服务') + (bearerText ? `；${bearerText}` : ''),
      )
    }
    load()
    return true
  } catch (e) {
    if (isApiError(e)) showErr(e)
    else Message.warning((e as Error).message)
    return false
  } finally {
    cfg.saving = false
  }
}

function confirmBox(o: { title: string; content: string; okText: string }): Promise<boolean> {
  return new Promise<boolean>((resolve) => Modal.confirm({ ...o, onOk: () => resolve(true), onCancel: () => resolve(false) }))
}

/** 修改配置 → 出站代理：校验、二次确认后提交；返回 false 表示用户取消 */
async function saveProxy(): Promise<boolean> {
  const a = asset.value!
  const input = toProxyInput(proxyForm)
  if (!input && !a.proxy) throw new Error('当前没有配置出站代理')
  const pe = checkProxyForm(proxyForm)
  if (pe) throw new Error(pe)
  // 打开表单时预填了类型、主机、端口但没有账号：原样提交会把已配置的账号去掉，拦下（审查问题 4）
  if (input && sameAsSaved(proxyForm, a.proxy)) throw new Error(PROXY_UNCHANGED_TEXT)
  if (dropsSavedAuth(proxyForm, a.proxy) && !(await confirmBox(PROXY_DROP_AUTH_CONFIRM))) return false
  const what = input
    ? `${a.proxy ? '更换为' : '配置'} ${proxyText({ ...input, scheme: input.scheme!, host: input.host!, port: input.port!, auth_configured: !!input.username })}${input.username ? '' : '（不带账号）'}`
    : '去掉出站代理（改回经平台出口直连上游）'
  const ok = await new Promise<boolean>((resolve) =>
    Modal.confirm({
      title: `${what}？`,
      content: hasLive.value
        ? '提交后用新的出站方式做一次快速验真（地址安全、连通性、流式输出、计量与计费）。验真期间买家请求仍走原出站方式，不受影响；通过后切换，未通过则保留原配置并通知你。'
        : '该资产没有在售挂牌，提交后直接生效并重新检测连通性。',
      okText: '提交',
      onOk: () => resolve(true),
      onCancel: () => resolve(false),
    }),
  )
  if (!ok) return false
  const r = await changeAssetProxy(a.id, { proxy: input }, { silent: true })
  Message.success(r.mode === 'pending' ? '已提交，快速验真通过后切换到新的出站方式，期间原配置继续服务' : '出站代理已更新，正在重新检测')
  return true
}

/* ---------------- 验真报告页签 ---------------- */
const reportListing = ref('')
const reports = ref<Record<string, VerificationList | undefined>>({})
const reportsLoading = ref(false)
const reportPage = ref(1)
async function loadReports() {
  const lid = reportListing.value
  if (!lid) return
  reportsLoading.value = true
  try {
    reports.value[lid] = await listListingVerifications(lid, { page: reportPage.value, page_size: 10 }, { silent: true })
  } catch (e) {
    showErr(e)
  } finally {
    reportsLoading.value = false
  }
}
watch([activeLog, reportListing, reportPage], () => {
  if (activeLog.value === 'reports') {
    if (!reportListing.value) reportListing.value = listings.value[0]?.id ?? ''
    loadReports()
  }
})
watch(reportListing, () => (reportPage.value = 1))
const curReports = computed(() => reports.value[reportListing.value])
const reportListingObj = computed(() => listings.value.find((l) => l.id === reportListing.value))

/* ---------------- 版本历史、审核记录 ---------------- */
const versions = ref<AssetVersionsResp | null>(null)
const versionsLoading = ref(false)
async function loadVersions() {
  versionsLoading.value = true
  try {
    versions.value = await getAssetVersions(id.value, { page: 1, page_size: 50 }, { silent: true })
  } catch (e) {
    showErr(e)
  } finally {
    versionsLoading.value = false
  }
}
const timelineReports = ref<VerificationReport[]>([])
/** 逐条审核单（GET /sell/assets/{id}/reviews）；读不到时退回各挂牌的 latest_review */
const reviewRecords = ref<SellerReviewRecord[] | null>(null)
async function loadTimeline() {
  if (!versions.value) await loadVersions()
  const all: VerificationReport[] = []
  await Promise.all([
    listAssetReviews(id.value, { silent: true })
      .then((r) => (reviewRecords.value = r.items ?? []))
      .catch(() => (reviewRecords.value = null)),
    ...listings.value.map(async (l) => {
      try {
        const r = await listListingVerifications(l.id, { page: 1, page_size: 20 }, { silent: true })
        all.push(...r.items.filter((x) => x.trigger !== 'sample'))
      } catch {
        /* 单个挂牌读取失败不影响其他 */
      }
    }),
  ])
  timelineReports.value = all
}
watch(activeLog, (k) => {
  if (k === 'versions' && !versions.value) loadVersions()
  if (k === 'reviews') loadTimeline()
})
/** 首次读到资产时拉当前列表（页签切换时由上面两个 watch 负责） */
function openLog(k: LogKind | null) {
  if (k === 'reports') {
    if (!reportListing.value) reportListing.value = listings.value[0]?.id ?? ''
    else loadReports()
  } else if (k === 'versions') {
    if (!versions.value) loadVersions()
  } else if (k === 'reviews') loadTimeline()
}
const modelOf = (lid: string) => listings.value.find((l) => l.id === lid)?.model_code ?? ''
const timeline = computed(() => {
  type Ev = { at: string; text: string; color: string }
  const ev: Ev[] = []
  for (const v of versions.value?.items ?? []) {
    ev.push({ at: v.created_at, text: `${VERSION_CHANGE_TEXT[v.change] ?? v.change}（版本 ${v.version_no}）`, color: 'blue' })
  }
  for (const r of timelineReports.value) {
    const m = modelOf(r.listing_id)
    if (r.finished_at) ev.push({ at: r.finished_at, text: `${m} 验真${r.conclusion ? '：' + r.conclusion : ''}`, color: verdictColor(r.verdict) })
    if (r.decided_at) ev.push({ at: r.decided_at, text: `${m} 人工复核：${r.decision === 'approved' ? '通过' : '不通过'}${r.decision_note ? '，' + r.decision_note : ''}`, color: r.decision === 'approved' ? 'green' : 'red' })
  }
  const reviewColor = (st: string) => (st === 'approved' ? 'green' : st === 'rejected' ? 'red' : 'orange')
  if (reviewRecords.value) {
    for (const rv of reviewRecords.value) {
      const kind = REVIEW_TYPE_TEXT[rv.type] ?? ''
      ev.push({ at: rv.submitted_at, text: `${rv.model_code} ${kind}已提交${rv.reused_report ? '（沿用上次验真报告）' : ''}`, color: 'blue' })
      if (rv.decided_at) {
        const by = rv.decided_by === 'system' ? '（系统）' : ''
        ev.push({
          at: rv.decided_at,
          text: `${rv.model_code} ${kind}${REVIEW_STATUS_TEXT[rv.status] ?? rv.status}${by}${rv.opinion ? '：' + rv.opinion : ''}`,
          color: reviewColor(rv.status),
        })
      }
    }
    return ev.sort((a, b) => (a.at < b.at ? 1 : -1))
  }
  for (const l of listings.value) {
    const rv = l.latest_review
    if (rv?.decided_at) {
      ev.push({
        at: rv.decided_at,
        text: `${l.model_code} ${REVIEW_TYPE_TEXT[rv.type] ?? ''}${REVIEW_STATUS_TEXT[rv.status] ?? rv.status}${rv.opinion ? '：' + rv.opinion : ''}`,
        color: rv.status === 'approved' ? 'green' : rv.status === 'rejected' ? 'red' : 'orange',
      })
    } else if (rv) {
      ev.push({ at: rv.submitted_at, text: `${l.model_code} ${REVIEW_TYPE_TEXT[rv.type] ?? ''}已提交，${REVIEW_STATUS_TEXT[rv.status] ?? rv.status}`, color: 'orange' })
    }
  }
  return ev.sort((a, b) => (a.at < b.at ? 1 : -1))
})
function snapSummary(v: AssetVersion): string {
  const ls = (v.snapshot.listings ?? []).map((x) => `${x.model_code}→${x.upstream_model} RPM ${x.rpm_limit}`).join('；') || '无挂牌'
  return [v.snapshot.base_host, v.snapshot.key_masked, ls].filter(Boolean).join(' · ')
}
const isMe = (uid: string | null) => !!uid && uid === session.account?.id

/* ---------------- 展示 ---------------- */
const hasActiveReview = computed(() => listings.value.some((l) => l.status === 'verifying' || l.status === 'pending_review'))
const rpmShort = (l: SellerListing) => l.pending_change?.rpm_limit
function successText(m: SellerListing['metrics_1h']) {
  const v = ppm(m.success_rate_ppm)
  return v === null ? '—' : formatPercent(v)
}

/** 验真结论标签文字；报告的 conclusion 与它相同时不再重复显示 */
const verdictText = (r: { verdict?: string | null; conclusion?: string | null }) =>
  r.verdict === 'pass' ? '通过' : r.verdict === 'fail' ? '未通过' : r.verdict === 'gray' ? '存疑' : (r.conclusion ?? '')
</script>

<template>
  <div class="st-page">
    <a-spin v-if="loading" :loading="true" style="min-height: 240px; width: 100%" />
    <template v-else-if="notFound">
      <PageHeader title="资产详情" />
      <div class="st-card">
        <EmptyState title="资产不存在" description="可能已被删除，或不属于当前账号。">
          <a-button type="primary" @click="router.push('/sell/listings')">返回我的挂牌</a-button>
        </EmptyState>
      </div>
    </template>
    <template v-else-if="loadError || !asset">
      <PageHeader title="资产详情" />
      <a-alert type="error">加载失败：{{ loadError }} <a-link @click="load">重试</a-link></a-alert>
    </template>
    <template v-else>
      <PageHeader :title="asset.name" :breadcrumb="['卖家中心', '我的挂牌', asset.name]">
        <template #title-extra><SourceTag :source="asset.source_tag" /></template>
        <template #extra>
          <!-- 页头只留添加模型、批量改价；更换 Key、修改配置收进「更多」上半部分（接入配置页签各行也能直接改） -->
          <a-space>
            <a-button :disabled="frozen || !canBatch" @click="batchVisible = true">批量改价</a-button>
            <a-button type="primary" :disabled="frozen" @click="goAddModel">添加模型</a-button>
            <a-dropdown trigger="click">
              <a-button :disabled="frozen">更多<icon-down /></a-button>
              <template #content>
                <a-dgroup title="接入配置">
                  <a-doption :disabled="frozen" @click="rotate.visible = true">更换 Key</a-doption>
                  <a-doption :disabled="frozen" @click="openConfig()">修改配置</a-doption>
                </a-dgroup>
                <a-dgroup title="全部挂牌">
                  <a-doption @click="bulk('pause')">暂停全部在售挂牌</a-doption>
                  <a-doption @click="bulk('resume')">恢复全部卖家暂停的挂牌</a-doption>
                  <a-doption v-if="hasActiveReview" @click="bulk('withdraw')">撤回全部审核</a-doption>
                  <a-doption class="is-danger" @click="bulk('delist')">下架全部挂牌</a-doption>
                </a-dgroup>
              </template>
            </a-dropdown>
          </a-space>
        </template>
      </PageHeader>

      <!-- 卖出能力冻结的红色横幅由卖家中心布局统一显示（UserLayout） -->
      <!-- 该资产下的挂牌有进行中的认定程序：申诉截止提示 -->
      <CaseBanner :listing-ids="listings.map((l) => l.id)" />

      <a-alert v-for="b in banners" :key="b.l.id" :type="b.kind" :show-icon="true">
        {{ b.text }}
        <template v-if="b.rep?.groups?.some((g) => g.status === 'fail' && g.suggestion)">
          修复建议：{{ b.rep.groups.find((g) => g.status === 'fail' && g.suggestion)?.suggestion }}
        </template>
        <template #action>
          <a-space>
            <a-button size="mini" @click="viewReport(b.l)">查看验真报告</a-button>
            <a-button v-if="b.l.status === 'rejected' || b.l.sub_status === 'need_more'" size="mini" type="primary" :disabled="frozen" @click="goResubmit">修改并重新提交</a-button>
            <a-button v-else-if="guideOf(b.l).action === 'replace_key'" size="mini" @click="rotate.visible = true">更换 Key</a-button>
            <a-button v-else-if="guideOf(b.l).action === 'reprice'" size="mini" type="primary" :disabled="frozen" @click="repriceBySuggest(b.l)">按建议价改价</a-button>
            <a-button v-else-if="!focusQuality && canReverify(b.l)" size="mini" type="primary" :disabled="frozen" @click="confirmReverify(b.l)">申请重新验真</a-button>
            <a-button v-if="guideOf(b.l).action === 'explain'" size="mini" @click="noteTarget = b.l">{{ guideOf(b.l).label }}</a-button>
            <a-button v-if="b.l.sub_status === 'need_more'" size="mini" @click="Object.assign(statement, { visible: true, target: b.l })">提交说明材料</a-button>
          </a-space>
        </template>
      </a-alert>

      <a-alert v-if="asset.pending_change?.kind === 'proxy_change'" type="warning" :show-icon="true">
        更换出站代理验真中（{{ asset.pending_change.proxy_cleared || !asset.pending_change.proxy ? '去掉出站代理，改回经平台出口' : `新代理 ${proxyText(asset.pending_change.proxy)}` }}）：验真流量走新的出站方式，买家请求仍走原出站方式、不受影响；通过后切换，未通过则保留原配置并通知你。
      </a-alert>
      <a-alert v-else-if="asset.pending_change" type="warning" :show-icon="true">
        {{ REVIEW_TYPE_TEXT[asset.pending_change.kind] }}验真中{{ asset.pending_change.key_masked ? `（新 Key ${asset.pending_change.key_masked}）` : '' }}{{
          asset.pending_change.base_host ? `（新地址 ${asset.pending_change.base_host}）` : ''
        }}：通过后切换，期间旧配置继续服务；失败则保留旧配置并通知你。{{ asset.pending_change.full_review ? '主机名已变更，需完整验真并人工审核。' : '' }}
      </a-alert>
      <a-alert v-if="asset.key_destroyed" type="error">该资产的 Key 已按保留期销毁，请先更换 Key。</a-alert>
      <!-- 平台采购预留：预留容量从本资产开放挂牌划出，挂牌表里仍显示你声明的数值 -->
      <a-alert v-if="poReservations.length" type="info" :show-icon="true">
        该资产有生效的平台采购单：
        <template v-for="(r, i) in poReservations" :key="r.purchase_order_id + r.model_code">
          <template v-if="i">；</template>
          <router-link :to="`/sell/purchase-orders/${r.purchase_order_id}`" class="st-num">{{ r.po_no }}</router-link>
          {{ r.model_code }} 预留 RPM {{ formatNumber(r.reserved_rpm) }} / TPM {{ formatNumber(r.reserved_tpm) }}{{ r.exclusive ? '（独家）' : '' }}
        </template>
        。预留部分从本资产的开放挂牌里划给平台采购挂牌{{ poReservations.some((r) => r.exclusive) ? '；独家期间同模型的开放挂牌暂停，采购单结束后自动恢复' : '' }}。
      </a-alert>

      <div class="st-card">
        <a-tabs v-model:active-key="view.tab">
          <!-- 挂牌与价格（原「挂牌」页签，内容不变） -->
          <a-tab-pane key="listings" :title="`挂牌与价格 ${listings.length}`">
            <div v-if="focusId" class="ad__focus">
              <template v-if="focused">
                <strong>{{ focused.model_code }}</strong>
                <span class="ad__muted">{{ focused.upstream_model }}</span>
                <template v-if="route.query.action === 'price' && focused.status === 'listed'">
                  <a-button type="primary" size="small" :disabled="frozen" @click="openPrice(focused)">改价</a-button>
                  <a-button size="small" :disabled="frozen" @click="Object.assign(ruleModal, { visible: true, target: focused })">定价方式</a-button>
                </template>
                <template v-else-if="focusQuality">
                  <span class="ad__muted">@{{ focused.short_code }}</span>
                  <a-button v-if="focused.status === 'listed'" size="small" type="primary" :disabled="frozen || focused.engine_state !== 'active'" @click="Object.assign(selfTest, { visible: true, target: focused })">自测</a-button>
                  <a-button v-else-if="canReverify(focused)" size="small" type="primary" :disabled="frozen" :loading="busy[focused.id]" @click="confirmReverify(focused)">申请重新验真</a-button>
                </template>
              </template>
              <span v-else>该挂牌已不在此资产中</span>
              <a-link @click="clearFocus">查看全部挂牌</a-link>
            </div>
            <EmptyState v-if="!listings.length" compact title="还没有挂牌" description="选择要卖的模型并定价后提交验真。">
              <a-button type="primary" :disabled="frozen" @click="goAddModel">添加模型</a-button>
            </EmptyState>
            <a-table v-else-if="!focusId || focused" row-key="id" :data="focused ? [focused] : listings" :pagination="false" :scroll="{ x: 1820 }">
              <template #columns>
                <a-table-column title="模型 / 上游模型名" :width="190" fixed="left">
                  <template #cell="{ record: l }">
                    <div>{{ l.model_display_name || l.model_code }}<a-tag v-if="kindEmbed(l.model_kind)" size="small" :color="kindColor(l.model_kind)" class="ad__kind">{{ kindName(l.model_kind) }}</a-tag></div>
                    <div class="ad__muted st-num">{{ l.upstream_model }}</div>
                    <div v-if="l.pending_change?.upstream_model" class="ad__warn">待切换为 {{ l.pending_change.upstream_model }}</div>
                    <div v-if="l.capabilities" class="ad__caps">
                      <CapBadges :view="l.capabilities" with-unsupported />
                      <a-link v-if="l.status !== 'delisted' && !frozen" size="small" @click="openCaps(l)">能力声明</a-link>
                    </div>
                    <div v-if="promiseLine(l)" class="ad__muted">{{ promiseLine(l) }}</div>
                  </template>
                </a-table-column>
                <a-table-column title="短码" :width="110">
                  <template #cell="{ record: l }"><CopyText v-if="l.short_code" :text="l.short_code" /><span v-else class="ad__muted">—</span></template>
                </a-table-column>
                <a-table-column title="状态" :width="210">
                  <template #cell="{ record: l }">
                    <StatusTag kind="listing" :value="up(l.status)" :pause-reason="l.pause_reason" :need-more="l.sub_status === 'need_more'" />
                    <div v-if="l.recovery_result" class="ad__muted">{{ recoverySummary(l)?.text }}</div>
                    <a-tag v-if="l.sub_status === 'activating'" size="small" class="st-tag st-tag--blue">上架生效中</a-tag>
                    <a-tag v-if="l.active_review && l.active_review.type !== 'new'" size="small" class="st-tag st-tag--orange">{{ REVIEW_TYPE_TEXT[l.active_review.type] }}验真中</a-tag>
                    <div v-if="l.below_floor" class="ad__warn">低于限价下限，低价观察期内抽检更密</div>
                    <div v-if="l.above_cap" class="ad__danger">
                      挂牌价高于限价上限，请尽快改价
                      <a-link v-if="!frozen" class="ad__mini-link" :loading="busy[l.id]" @click="toCap(l)">降到上限</a-link>
                    </div>
                  </template>
                </a-table-column>
                <a-table-column title="输入 / 输出" :width="200">
                  <template #cell="{ record: l }">
                    <template v-if="l.price"><UnitPrice :value="l.price.price_in_micros_per_m" bare /> / <span v-if="kindEmbed(l.model_kind)" class="ad__muted">不计费</span><UnitPrice v-else :value="l.price.price_out_micros_per_m" bare /></template>
                    <span v-else>—</span>
                    <div v-if="l.scheduled_price" class="ad__muted">
                      {{ formatTime(l.scheduled_price.effective_from, 'MM-DD HH:mm') }} 起 <UnitPrice :value="l.scheduled_price.price_in_micros_per_m" bare /> / <UnitPrice :value="l.scheduled_price.price_out_micros_per_m" bare />
                    </div>
                    <!-- 一个「定价方式」，写明由谁维护；规则的比例在悬停里；剩余改价次数区分系统用掉的 -->
                    <div v-if="l.status === 'listed' || l.status === 'paused'" class="ad__muted">
                      <a-tooltip :content="rules[l.id] ? `自动调价规则：${ruleText(rules[l.id])}${rules[l.id].enabled ? '' : '（已暂停）'}` : ''" :disabled="!rules[l.id]">
                        <span><Term k="定价方式" audience="seller" />：<a-tag size="small" class="st-tag" :class="modeOf(l).key === 'manual' ? 'st-tag--gray' : 'st-tag--blue'">{{ modeOf(l).label }}</a-tag></span>
                      </a-tooltip>
                      <div v-if="modeOf(l).by">{{ modeOf(l).by }}</div>
                      <div v-if="modeOf(l).note" class="ad__warn">{{ modeOf(l).note }}</div>
                      <div>{{ changesLeftText(l.price_changes_left, l.price_changes_system) }}</div>
                    </div>
                    <div v-if="ruleNeedsYou(rules[l.id])" class="ad__warn">
                      {{ PRICE_RULE_OUTCOME[rules[l.id].last_outcome!] }}：{{ rules[l.id].last_note }}
                    </div>
                  </template>
                </a-table-column>
                <a-table-column title="缓存读 / 写" :width="120">
                  <template #cell="{ record: l }">
                    <template v-if="l.price && l.price.cache_supported"><UnitPrice :value="l.price.price_cache_read_micros_per_m" bare /> / <UnitPrice :value="l.price.price_cache_write_micros_per_m" bare /></template>
                    <span v-else class="ad__muted">—（不支持缓存）</span>
                  </template>
                </a-table-column>
                <a-table-column title="上游自带提示词" :width="200">
                  <template #cell="{ record: l }">
                    <a-tag v-if="l.overhead_bearer === 'buyer'" size="small" class="st-tag st-tag--orange">买家承担</a-tag>
                    <a-tag v-else size="small" class="st-tag st-tag--green">纯净计费</a-tag>
                    <div class="ad__muted">实测 {{ formatOverheadDist(l.overhead_min_tokens, l.overhead_tokens, l.overhead_unstable) }}</div>
                    <div v-if="l.overhead_bearer === 'buyer' && l.overhead_tokens" class="ad__muted">{{ perRequestText(l.overhead_cost_micros, l.overhead_cost_max_micros) }}</div>
                    <div v-if="l.overhead_tokens && cacheHitText(l.overhead_cache_hit_ppm, l.overhead_cache_source)" class="ad__muted">
                      {{ cacheHitText(l.overhead_cache_hit_ppm, l.overhead_cache_source) }}
                    </div>
                    <div v-if="l.overhead_bearer_pending" class="ad__warn">{{ pendingBearerText(l.overhead_bearer_pending, l.overhead_bearer_effective_at) }}</div>
                  </template>
                </a-table-column>
                <a-table-column title="数据政策" :width="150">
                  <template #cell="{ record: l }">
                    <div class="ad__muted">{{ policyBrief(l.data_policy) }}</div>
                    <div v-if="l.data_policy_pending" class="ad__warn">{{ pendingPolicyText(l.data_policy_pending, l.data_policy_effective_at) }}</div>
                  </template>
                </a-table-column>
                <a-table-column title="每分钟请求 / token（RPM / TPM）" :width="160">
                  <template #cell="{ record: l }">
                    <span class="st-num">{{ l.rpm_limit }} / {{ l.tpm_limit.toLocaleString('en-US') }}</span>
                    <div v-if="rpmShort(l)" class="ad__warn">待切换 RPM {{ rpmShort(l) }}</div>
                  </template>
                </a-table-column>
                <a-table-column title="成功率 1h / 24h" :width="130">
                  <template #cell="{ record: l }">{{ successText(l.metrics_1h) }} / {{ successText(l.metrics_24h) }}</template>
                </a-table-column>
                <a-table-column title="首字延迟 1h / 24h" :width="140">
                  <template #cell="{ record: l }">{{ formatLatency(l.metrics_1h.ttft_p50_ms) }} / {{ formatLatency(l.metrics_24h.ttft_p50_ms) }}</template>
                </a-table-column>
                <a-table-column title="操作" :width="230" fixed="right">
                  <template #cell="{ record: l }">
                    <a-space :size="2" wrap>
                      <template v-if="l.status === 'listed'">
                        <a-button type="text" size="mini" :disabled="frozen" :loading="busy[l.id]" @click="confirmPause(l)">暂停</a-button>
                        <template v-if="!focused || route.query.action !== 'price'">
                          <a-button type="text" size="mini" :disabled="frozen" @click="openPrice(l)">改价</a-button>
                          <a-button type="text" size="mini" :disabled="frozen" @click="Object.assign(ruleModal, { visible: true, target: l })">定价方式</a-button>
                        </template>
                        <a-button v-if="!focusQuality" type="text" size="mini" :disabled="frozen || l.engine_state !== 'active'" @click="Object.assign(selfTest, { visible: true, target: l })">自测</a-button>
                        <a-button type="text" size="mini" status="danger" :disabled="frozen" @click="openDelist(l)">下架</a-button>
                      </template>
                      <template v-else-if="l.status === 'paused'">
                        <a-button v-if="canSellerResume(l)" type="text" size="mini" :disabled="frozen" :loading="busy[l.id]" @click="resume(l)">恢复</a-button>
                        <a-button v-else-if="guideOf(l).action === 'lower_price'" type="text" size="mini" :disabled="frozen" :loading="busy[l.id]" @click="toCap(l)">降到上限</a-button>
                        <template v-else-if="guideOf(l).action === 'reprice'">
                          <a-button type="text" size="mini" :disabled="frozen" @click="repriceBySuggest(l)">按建议价改价</a-button>
                          <a-button type="text" size="mini" :disabled="frozen" :loading="busy[l.id]" @click="resume(l)">恢复</a-button>
                        </template>
                        <a-button v-else-if="!focusQuality && canReverify(l)" type="text" size="mini" :disabled="frozen" :loading="busy[l.id]" @click="confirmReverify(l)">申请重新验真</a-button>
                        <a-button type="text" size="mini" status="danger" :disabled="frozen" @click="openDelist(l)">下架</a-button>
                      </template>
                      <template v-else-if="l.status === 'rejected' || (l.status === 'draft' && l.sub_status === 'need_more')">
                        <a-button type="text" size="mini" :disabled="frozen" @click="goResubmit">修改并重新提交</a-button>
                      </template>
                      <template v-else-if="l.status === 'verifying' || l.status === 'pending_review'">
                        <a-button type="text" size="mini" :disabled="frozen" :loading="busy[l.id]" @click="confirmWithdraw(l)">撤回</a-button>
                        <a-button v-if="l.status === 'pending_review'" type="text" size="mini" :disabled="frozen" @click="Object.assign(statement, { visible: true, target: l })">补充说明</a-button>
                      </template>
                      <template v-else-if="l.status === 'draft'">
                        <a-button type="text" size="mini" :disabled="frozen" @click="goResubmit">继续编辑</a-button>
                      </template>
                      <a-button v-if="l.last_report_id" type="text" size="mini" @click="viewReport(l)">验真报告</a-button>
                    </a-space>
                  </template>
                </a-table-column>
              </template>
            </a-table>
            <p class="ad__muted ad__foot">暂停、下架立即生效。系统暂停仅影响相关挂牌，同一资产下的其他挂牌不受影响。</p>
          </a-tab-pane>

          <!-- 运行记录：原验真报告 / 审核记录 / 版本历史三个页签，分段按钮切换，各列表内容不变 -->
          <a-tab-pane key="records" title="运行记录">
            <a-radio-group v-model="view.log" type="button" size="small" class="ad__seg">
              <a-radio value="reports">验真报告</a-radio>
              <a-radio value="reviews">审核记录</a-radio>
              <a-radio value="versions">版本历史</a-radio>
            </a-radio-group>
            <!-- 版本历史下方已有说明，不再加提示 -->
            <p v-if="view.log !== 'versions'" class="ad__seg-hint">
              <template v-if="view.log === 'reports'">按挂牌查看每次<Term k="验真" audience="seller" />与<Term k="抽检" audience="seller" />的结论。</template>
              <template v-else-if="view.log === 'reviews'">每次提交、验真与审核的结论，按时间倒序。</template>
            </p>
            <!-- 验真报告 -->
            <div v-if="view.log === 'reports'">
              <p class="ad__fixed">验真与抽检请求经你的上游发出，上游费用由你承担，不向买家收费；平台对用量设有上限。</p>
              <div class="ad__bar">
                <a-select v-model="reportListing" style="width: 260px" placeholder="选择挂牌">
                  <a-option v-for="l in listings" :key="l.id" :value="l.id">{{ l.model_display_name || l.model_code }}（{{ l.upstream_model }}）</a-option>
                </a-select>
                <span v-if="curReports" class="ad__muted">
                  24 小时内已申请 {{ curReports.quota.used }} / {{ curReports.quota.daily_max }} 次
                  <template v-if="curReports.quota.next_available_at">，下次可申请 {{ formatTime(curReports.quota.next_available_at, 'MM-DD HH:mm') }}</template>
                </span>
                <a-button
                  v-if="reportListingObj && canReverify(reportListingObj)"
                  size="small"
                  :disabled="frozen || (!!curReports && curReports.quota.used >= curReports.quota.daily_max)"
                  @click="confirmReverify(reportListingObj)"
                  >申请重新验真</a-button
                >
              </div>
              <a-table
                row-key="id"
                :data="curReports?.items ?? []"
                :loading="reportsLoading"
                :expandable="{ width: 36 }"
                :pagination="curReports && curReports.total > 10 ? { current: reportPage, pageSize: 10, total: curReports.total } : false"
                @page-change="(p: number) => (reportPage = p)"
              >
                <template #columns>
                  <a-table-column title="时间" :width="170"><template #cell="{ record: r }">{{ formatTime(r.created_at, 'MM-DD HH:mm:ss') }}</template></a-table-column>
                  <a-table-column title="触发方式" :width="140"><template #cell="{ record: r }">{{ triggerText(r) }}</template></a-table-column>
                  <a-table-column title="结论">
                    <template #cell="{ record: r }">
                      <a-tag size="small" class="st-tag" :class="`st-tag--${verdictColor(r.verdict)}`">{{ verdictText(r) }}</a-tag>
                      <span v-if="!r.verdict" class="ad__muted"> {{ r.progress.done }} / {{ r.progress.total }}</span>
                      <span v-else-if="r.conclusion && r.conclusion !== verdictText(r)" class="ad__muted"> {{ r.conclusion }}</span>
                      <div v-if="r.decision" class="ad__muted">人工复核：{{ r.decision === 'approved' ? '通过' : '不通过' }}{{ r.decision_note ? `，${r.decision_note}` : '' }}</div>
                    </template>
                  </a-table-column>
                  <a-table-column title="耗时" :width="100">
                    <template #cell="{ record: r }">{{ r.duration_ms ? `${(r.duration_ms / 1000).toFixed(1)}s` : '—' }}</template>
                  </a-table-column>
                </template>
                <template #expand-row="{ record: r }">
                  <div class="ad__report">
                    <ReportGroups :groups="r.groups" />
                    <p v-for="n in r.notes" :key="n" class="ad__muted">{{ n }}</p>
                    <p class="ad__muted">模型真实性检测仅展示结论与置信说明。</p>
                  </div>
                </template>
                <template #empty><EmptyState compact title="还没有验真报告" /></template>
              </a-table>
            </div>

            <!-- 审核记录 -->
            <div v-else-if="view.log === 'reviews'">
              <a-spin :loading="versionsLoading" style="width: 100%">
                <EmptyState v-if="!timeline.length" compact title="还没有审核记录" />
                <a-timeline v-else class="ad__timeline">
                  <a-timeline-item v-for="(e, i) in timeline" :key="i" :dot-color="`var(--st-${e.color === 'green' ? 'success' : e.color === 'red' ? 'danger' : e.color === 'orange' ? 'warning' : 'primary'})`">
                    <span class="st-num ad__muted">{{ formatTime(e.at, 'MM-DD HH:mm') }}</span>
                    <span class="ad__tl-text">{{ e.text }}</span>
                  </a-timeline-item>
                </a-timeline>
              </a-spin>
            </div>

            <!-- 版本历史 -->
            <div v-else>
              <p class="ad__muted">每次提交、更换 Key、修改地址或配置都会生成一个版本；改价记录见下方。</p>
              <a-table row-key="id" :data="versions?.items ?? []" :loading="versionsLoading" :pagination="false">
                <template #columns>
                  <a-table-column title="版本号" :width="90"><template #cell="{ record: v }">v{{ v.version_no }}</template></a-table-column>
                  <a-table-column title="变更项">
                    <template #cell="{ record: v }">
                      {{ VERSION_CHANGE_TEXT[v.change] ?? v.change }}
                      <a-tag v-if="v.current" size="small" class="st-tag st-tag--green">当前</a-tag>
                      <a-tag v-if="v.pending" size="small" class="st-tag st-tag--orange">待生效</a-tag>
                      <div class="ad__muted">
                        {{ snapSummary(v) }}
                      </div>
                    </template>
                  </a-table-column>
                  <a-table-column title="生成时间" :width="170"><template #cell="{ record: v }">{{ formatTime(v.created_at) }}</template></a-table-column>
                  <a-table-column title="操作人" :width="120"><template #cell="{ record: v }">{{ isMe(v.created_by) ? '本人' : v.created_by ? '平台' : '系统' }}</template></a-table-column>
                </template>
                <template #empty><EmptyState compact title="还没有版本" description="提交验真后生成第一个版本。" /></template>
              </a-table>
              <div class="st-section-title ad__pc-title">改价记录</div>
              <a-table row-key="version.id" :data="versions?.price_changes ?? []" :pagination="false" size="small">
                <template #columns>
                  <a-table-column title="模型" :width="160" data-index="model_code" />
                  <a-table-column title="新价（输入 / 输出 / 缓存读 / 缓存写）">
                    <template #cell="{ record: p }">
                      <UnitPrice :value="p.version.price_in_micros_per_m" bare /> / <UnitPrice :value="p.version.price_out_micros_per_m" bare /> /
                      <template v-if="p.version.cache_supported"><UnitPrice :value="p.version.price_cache_read_micros_per_m" bare /> / <UnitPrice :value="p.version.price_cache_write_micros_per_m" bare /></template>
                      <template v-else>— / —</template>
                    </template>
                  </a-table-column>
                  <a-table-column title="类型" :width="90">
                    <template #cell="{ record: p }">{{ p.version.change_kind === 'increase' ? '涨价' : '降价' }}<span v-if="p.version.canceled" class="ad__muted">（已作废）</span></template>
                  </a-table-column>
                  <a-table-column title="生效时间" :width="170"><template #cell="{ record: p }">{{ formatTime(p.version.effective_from) }}</template></a-table-column>
                </template>
                <template #empty><span class="ad__muted">还没有改价</span></template>
              </a-table>
            </div>
          </a-tab-pane>

          <!-- 接入配置：原页签上方「接入配置」卡片的内容，每行旁「修改」打开修改配置弹窗的对应分栏 -->
          <!-- 成本与同步：只在资产属于上游平台时显示 -->
          <a-tab-pane v-if="platformId" key="cost" title="成本与同步">
            <div class="ad__muted ad__cost-head">
              上游平台 <router-link :to="`/sell/platforms/${platformId}`">{{ platformInfo?.platform_name || '平台详情' }}</router-link>
              <template v-if="platformInfo?.group_name"> · 分组 {{ platformInfo.group_name }}</template>。成本、倍率与利润只有你能看到。
            </div>
            <UpstreamCostPanel v-if="view.tab === 'cost'" :asset-id="asset.id" :frozen="frozen" :rules="rules" :sync-mode="syncMode" @changed="load" />
          </a-tab-pane>

          <a-tab-pane key="settings">
            <template #title>接入配置<span v-if="settingsAlert" class="ad__tab-dot" role="img" aria-label="配置异常" /></template>
            <a-descriptions :column="{ xs: 1, md: 2 }" size="medium" :label-style="{ width: '110px', color: 'var(--st-text-3)' }">
              <a-descriptions-item label="接口地址">
                <span class="st-num">{{ asset.endpoint_vendor ? `${asset.endpoint_vendor}（${asset.base_host}）` : asset.base_host }}</span>
                <a-link class="ad__edit" :disabled="frozen" @click="openConfig('url')">修改</a-link>
              </a-descriptions-item>
              <a-descriptions-item label="上游协议">{{ PROTOCOL_TEXT[asset.protocol] ?? asset.protocol }}</a-descriptions-item>
              <a-descriptions-item v-if="asset.protocol === 'openai'" label="Responses API">
                <template v-if="asset.responses_native_auto">原生支持<span class="ad__muted">（官方直连 OpenAI，自动识别）</span></template>
                <template v-else>
                  <a-switch size="small" :model-value="!!asset.responses_native" :loading="rspSaving" @change="(v) => setResponsesNative(!!v)" />
                  <span class="ad__muted">上游支持 Responses API 时开启；关闭时由平台兼容转换</span>
                </template>
              </a-descriptions-item>
              <a-descriptions-item label="Key 尾号">
                <span class="st-num">{{ asset.key_masked }}</span><span class="ad__muted">（加密存储，任何人都无法查看明文）</span>
                <a-link class="ad__edit" :disabled="frozen" @click="rotate.visible = true">更换 Key</a-link>
              </a-descriptions-item>
              <a-descriptions-item label="来源标签"><SourceTag :source="asset.source_tag" /><span class="ad__muted">按接口地址自动判定</span></a-descriptions-item>
              <a-descriptions-item label="出站代理">
                <span :class="{ 'st-num': !!asset.proxy }">{{ proxyText(asset.proxy) }}</span>
                <a-link class="ad__edit" :disabled="frozen" @click="openConfig('proxy')">修改</a-link>
                <div v-if="proxyFailureSummary(asset.proxy)" class="ad__danger">{{ proxyFailureSummary(asset.proxy) }}</div>
              </a-descriptions-item>
              <a-descriptions-item label="超时">
                首字 {{ asset.stream_timeout_sec }}s / 总 {{ asset.timeout_sec }}s
                <a-link class="ad__edit" :disabled="frozen" @click="openConfig('basic')">修改</a-link>
              </a-descriptions-item>
              <a-descriptions-item label="近 24h 成交额"><Money :value="asset.gross_24h_micros" /></a-descriptions-item>
              <a-descriptions-item label="展示说明">
                {{ asset.summary || '—' }}
                <a-link class="ad__edit" :disabled="frozen" @click="openConfig('basic')">修改</a-link>
              </a-descriptions-item>
              <a-descriptions-item label="最近检测">
                <template v-if="asset.latest_probe">
                  {{ asset.latest_probe.connectivity === 'pass' ? '连通' : asset.latest_probe.connectivity === 'fail' ? '连通失败' : '检测中' }} · {{ formatTime(asset.latest_probe.finished_at, 'MM-DD HH:mm') }}
                </template>
                <span v-else>—</span>
              </a-descriptions-item>
            </a-descriptions>
            <div class="ad__more-cfg">
              <span class="ad__more-label">按挂牌修改：</span>
              <a-link :disabled="frozen" @click="openConfig('listing')">限速、上游模型名与附加提示词</a-link>
              <a-link :disabled="frozen" @click="openConfig('policy')">数据政策</a-link>
              <!-- 名称与超时是资产级设置，不归「按挂牌修改」，单独一组，文字同弹窗分栏名 -->
              <span class="ad__more-sep" />
              <a-link :disabled="frozen" @click="openConfig('basic')">名称与超时</a-link>
            </div>
          </a-tab-pane>
        </a-tabs>
      </div>
    </template>

    <!-- 更换 Key -->
    <a-modal v-model:visible="rotate.visible" title="更换 Key" :ok-loading="rotate.saving" ok-text="保存并验真" :on-before-ok="doRotate" unmount-on-close @close="rotate.key = ''">
      <a-input-password v-model="rotate.key" placeholder="新的 API Key" allow-clear autocomplete="new-password" />
      <p class="ad__tip">保存后立即触发快速验真（地址安全、连通性、流式输出、计量与计费），通过后新 Key 生效，期间旧 Key 继续服务；失败则保留旧 Key。资产下有审核中的挂牌时需先撤回或等审核结束。</p>
    </a-modal>

    <!-- 修改配置 -->
    <a-modal v-model:visible="cfg.visible" title="修改配置" width="600px" :ok-loading="cfg.saving" ok-text="保存" :on-before-ok="saveConfig" unmount-on-close>
      <a-tabs v-model:active-key="cfg.tab" size="small">
        <a-tab-pane key="basic" title="名称与超时">
          <a-form :model="cfg" layout="vertical">
            <a-form-item label="资产名称（仅自己可见）"><a-input v-model="cfg.name" :max-length="40" /></a-form-item>
            <a-form-item label="对买家展示的一句话说明" :help="checkDisplayNote(cfg.summary) || '不能包含手机号、邮箱、微信号、网址'" :validate-status="checkDisplayNote(cfg.summary) ? 'error' : undefined">
              <a-input v-model="cfg.summary" :max-length="200" />
            </a-form-item>
            <a-space>
              <a-form-item label="首字超时（秒）" tooltip="开始返回内容前的最长等待时间"><a-input-number v-model="cfg.stream" :min="1" :max="600" /></a-form-item>
              <a-form-item label="总超时（秒）"><a-input-number v-model="cfg.total" :min="1" :max="600" /></a-form-item>
            </a-space>
          </a-form>
          <p class="ad__tip">保存后立即生效。</p>
        </a-tab-pane>
        <a-tab-pane key="url" title="接口地址">
          <a-form :model="cfg" layout="vertical">
            <a-form-item label="新的接口地址" :help="`当前：${asset?.base_host}；只支持 https`">
              <a-input v-model="cfg.url" placeholder="https://api.example.com/v1" />
            </a-form-item>
          </a-form>
          <a-alert v-if="urlHostChanged" type="warning">更换主机名需重新完整验真并人工审核，来源标签按新地址重新判定；通过前原配置继续服务。</a-alert>
          <p v-else class="ad__tip">主机名不变、只改路径的，走快速验真，通过后切换。挂牌保持「已上架」，失败则保留旧版本并通知你。</p>
        </a-tab-pane>
        <a-tab-pane key="proxy" title="出站代理">
          <p class="ad__fixed">当前：<span :class="{ 'st-num': !!asset?.proxy }">{{ proxyText(asset?.proxy) }}</span></p>
          <a-form :model="proxyForm" layout="vertical">
            <ProxyFields :model-value="proxyForm" @update:model-value="Object.assign(proxyForm, $event)" :none-label="asset?.proxy ? '不使用（去掉代理）' : '不使用'">
              <template #extra>直挂官方 Key、或上游只允许境外 / 指定 IP 访问时使用。平台仍先经自己的出站代理把关，再经你的代理访问上游。</template>
            </ProxyFields>
          </a-form>
          <a-alert v-if="asset?.pending_change" type="warning">该资产已有待生效的变更，等它验真结束后再改出站代理。</a-alert>
          <p v-else class="ad__tip">
            {{
              hasLive
                ? '有在售挂牌：提交后走快速验真，验真期间买家请求仍走原出站方式、不受影响，通过后切换；未通过则保留原配置。资产下有审核中的挂牌时需先撤回或等审核结束。'
                : '没有在售挂牌：提交后直接生效并重新检测。'
            }}
            更换代理每次都要重新填写账号密码。
          </p>
        </a-tab-pane>
        <a-tab-pane key="listing" title="限速、上游模型名与附加提示词">
          <EmptyState v-if="!editableListings.length" compact title="没有可修改的挂牌" description="审核中或已下架的挂牌不能修改配置。" />
          <a-form v-else :model="cfg" layout="vertical">
            <a-form-item label="挂牌">
              <a-select :model-value="cfg.listingId" @change="(v) => pickListing(String(v))">
                <a-option v-for="l in editableListings" :key="l.id" :value="l.id">{{ l.model_code }}（{{ l.upstream_model }}）</a-option>
              </a-select>
            </a-form-item>
            <a-space>
              <a-form-item label="每分钟最多请求数（RPM）"><a-input-number v-model="cfg.rpm" :min="1" :max="1000000" /></a-form-item>
              <a-form-item label="每分钟最多 token 数（TPM）"><a-input-number v-model="cfg.tpm" :min="1" :max="1000000000" :step="10000" /></a-form-item>
            </a-space>
            <a-form-item label="上游模型名"><a-input v-model="cfg.upstream" /></a-form-item>
            <a-form-item label="上游自带提示词（附加提示词）由谁承担">
              <a-radio-group v-model="cfg.bearer">
                <a-radio value="seller">纯净计费（推荐）</a-radio>
                <a-radio value="buyer">附加提示词由买家承担</a-radio>
              </a-radio-group>
              <template #extra>
                <div>平台实测：{{ formatOverheadDist(cfgListing?.overhead_min_tokens, cfgListing?.overhead_tokens, cfgListing?.overhead_unstable) }}{{ cfgListing?.overhead_measured_at ? `（${formatTime(cfgListing.overhead_measured_at, 'MM-DD HH:mm')}）` : '' }}。{{ OVERHEAD_BEARER_HELP[cfg.bearer] }}</div>
                <div v-if="cfgListing?.overhead_bearer_pending">{{ pendingBearerText(cfgListing.overhead_bearer_pending, cfgListing.overhead_bearer_effective_at) }}，生效前改回「纯净计费」即撤销。</div>
              </template>
            </a-form-item>
            <a-alert v-if="bearerNeedsNotice" type="warning">改为买家承担对买家不利：需平台已实测出附加量，{{ bearerNoticeText }}后生效，保存时会再确认一次。改回纯净计费立即生效。</a-alert>
          </a-form>
          <p class="ad__tip">
            修改限速或上游模型名需重新验真，通过后生效，期间原配置继续服务；修改承担方式无需验真。
          </p>
        </a-tab-pane>
        <a-tab-pane key="policy" title="数据政策">
          <EmptyState v-if="!policyListings.length" compact title="没有可修改的挂牌" description="已下架的挂牌不能修改数据政策。" />
          <a-form v-else :model="cfg" layout="vertical">
            <a-form-item label="挂牌">
              <a-select :model-value="cfg.policyListingId" @change="(v) => pickPolicyListing(String(v))">
                <a-option v-for="l in policyListings" :key="l.id" :value="l.id">{{ l.model_code }}（{{ l.upstream_model }}）</a-option>
              </a-select>
              <template #extra>
                <div>当前对买家展示：{{ policyBrief(policyListing?.data_policy) }}</div>
                <div v-if="policyListing?.data_policy_pending" class="ad__warn">公示中：{{ pendingPolicyText(policyListing.data_policy_pending, policyListing.data_policy_effective_at) }}</div>
              </template>
            </a-form-item>
            <DataPolicyFields v-model="cfg.policy" />
          </a-form>
          <p class="ad__tip">{{ DATA_POLICY_HELP }}改数据政策不触发验真、不进人工审核。</p>
        </a-tab-pane>
      </a-tabs>
    </a-modal>

    <!-- 下架 -->
    <a-modal v-model:visible="delist.visible" :title="`下架 ${delist.target?.model_code ?? ''}`" ok-text="确认下架" :ok-button-props="{ status: 'danger' }" :ok-loading="delist.saving" :on-before-ok="doDelist" unmount-on-close>
      <p>下架后短码失效，已指定该挂牌的买家会收到通知。已产生的卖出收入照常结算。</p>
      <p class="ad__tip">请输入模型名 <b class="st-num">{{ delist.target?.model_code }}</b> 确认：</p>
      <a-input v-model="delist.input" :placeholder="delist.target?.model_code" />
    </a-modal>

    <BatchPriceModal v-if="asset" v-model:visible="batchVisible" :asset-id="asset.id" @done="load" />
    <PricingModeModal
      v-model:visible="ruleModal.visible"
      :listing="ruleModal.target"
      :rule="ruleModal.target ? rules[ruleModal.target.id] ?? null : null"
      :follow="ruleModal.target ? followOf(ruleModal.target) : null"
      :sync-mode="syncMode"
      :platform-link="platformId ? `/sell/platforms/${platformId}` : null"
      @done="onModeDone"
    />
    <!-- 改价 -->
    <a-modal v-model:visible="price.visible" :footer="false" title="改价" width="440px" unmount-on-close>
      <PriceChangeForm v-if="price.target" :listing="price.target" @done="onPriceDone" @cancel="price.visible = false" />
    </a-modal>

    <SelfTestModal v-model:visible="selfTest.visible" :listing="selfTest.target" />
    <CapsModal v-model:visible="capsEdit.visible" :listing="capsEdit.target" @saved="onCapsSaved" />
    <PauseNoteModal v-model="noteTarget" @done="load" />
    <StatementModal v-model:visible="statement.visible" :listing="statement.target" @done="load" />
  </div>
</template>

<style scoped>
.ad__focus { display: flex; align-items: center; gap: 8px 14px; flex-wrap: wrap; margin-bottom: 12px; }
.ad__mini-link { font-size: 12px; padding: 0 2px; }
.ad__muted { color: var(--st-text-3); font-size: 12px; margin-left: 4px; }
.ad__warn { color: var(--st-warning); font-size: 11px; }
.ad__danger { color: var(--st-danger); font-size: 11px; }
.ad__foot { margin: 10px 0 0; }
.ad__fixed { margin: 0 0 10px; color: var(--st-text-2); font-size: 13px; }
.ad__bar { display: flex; align-items: center; gap: 12px; margin-bottom: 12px; flex-wrap: wrap; }
.ad__report { padding: 4px 12px 8px; }
.ad__timeline { padding: 8px 4px; }
.ad__tl-text { margin-left: 10px; }
.ad__tip { font-size: 12px; color: var(--st-text-3); margin: 8px 0 0; line-height: 1.6; }
.ad__pc-title { margin-top: 20px; }
.is-danger { color: var(--st-danger); }
.ad__kind { margin-left: 4px; }
.ad__seg { margin-bottom: 6px; }
.ad__seg-hint { margin: 0 0 12px; font-size: 12px; color: var(--st-text-3); }
.ad__edit { font-size: 12px; margin-left: 8px; padding: 0 2px; }
.ad__more-cfg { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 12px; margin-top: 14px; padding-top: 12px; border-top: 1px solid var(--st-table-line); font-size: 13px; }
.ad__more-label { color: var(--st-text-3); }
.ad__more-sep { width: 1px; height: 12px; background: var(--st-table-line); margin: 0 4px; }
.ad__tab-dot { display: inline-block; width: 6px; height: 6px; border-radius: 50%; background: var(--st-danger); margin-left: 5px; vertical-align: super; }
.ad__cost-head { margin-bottom: 12px; }
.ad__caps { display: flex; flex-wrap: wrap; gap: 4px; align-items: center; margin-top: 4px; }
</style>
