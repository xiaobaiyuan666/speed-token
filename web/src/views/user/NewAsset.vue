<script setup lang="ts">
/**
 * 上架资产 / 编辑资产（/sell/new 与 /sell/assets/:id/edit 共用，标题取路由 meta）。
 * 三步：接口地址和 Key → 模型与定价 → 自动验真。
 * - 未开通卖出能力：表单照常显示，「检测并下一步」置灰；草稿只存浏览器本地、不含 Key。
 * - 第 1 步底部只有一个主按钮「检测并下一步」（没检测或改了表单先检测，通过直接进第 2 步）；失败项和改法写在对应输入框下（fieldErrors）。
 * - 编辑：/sell/assets/:id/edit；?step=2 直接进第 2 步（「添加模型」「修改并重新提交」），第 1 步的内容沿用。
 * - ?model=<平台模型>（「我要卖」带过来）：第一次进第 2 步时预选该模型——已有这一行就勾上；否则在第 1 步拉到的、
 *   没匹配上目录的上游模型里按名称相近度挑一行填上（preselectModel）；都没有就加一行、上游模型名留空让卖家填。
 * - 平台模型下拉（modelOptions）：模型目录 GET /api/console/models 的可上架模型为主，检测结果、资产已有挂牌补充，
 *   按 model_code（去空白、小写）去重；目录接口失败时退回行情表。选项先于各行的取值准备好，并补上各行已选但各来源都没有的模型。下拉允许手填（allow-create），Arco 会把选项里
 *   找不到的输入另列成一项且不和已有选项去重——输入「GPT-4o」时会出现「GPT-4o（gpt-4o）」和「GPT-4o」两项；
 *   所以输入与已有选项的代码或名称相同时不再允许新建（canCreate），选中时也按名称换回 model_code（toModelCode）。
 * - 出站代理（可选）：第 1 步填写，随「检测」一起提交（新资产 / 换地址和 Key 时放进 probe 请求；草稿只改代理时调
 *   PUT /sell/assets/{id}/proxy，后端直接生效并重新检测）。已配置的代理只显示「类型 · 主机:端口 · 已配置账号」，
 *   「更换」要重填账号密码（凭证封装存库、看不到旧值），「不再使用」= 检测时去掉代理。本地草稿只存类型、主机、端口。
 */
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { onBeforeRouteLeave, useRoute, useRouter } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import StatusTag from '@/components/StatusTag.vue'
import SourceTag from '@/components/SourceTag.vue'
import ListingEstimate from './SellEntry/ListingEstimate.vue'
import { useMarketTrial } from './SellEntry/useMarketTrial'
import Term from '@/components/Term.vue'
import { isApiError } from '@/api/errors'
import { getSellHint, type SellHint } from '@/api/console/hall'
import { getTicker } from '@/api/market'
import { listCatalogModels, matchCatalogModel, type MatchCandidate, type MatchedBy } from '@/api/console/models'
import { getEligibility, signSellerAgreement, type SellEligibility } from '@/api/console/sell-onboarding'
import AgreementSummary from '@/components/AgreementSummary.vue'
import { AGREEMENT_SUMMARY_VERSION } from '@/utils/legal'
import { changeAssetBaseUrl, changeAssetProxy, getAsset, patchAsset, rotateAssetKey, type AssetDetail, type ListingStatusCode } from '@/api/console/sell-listings'
import {
  getProbeResult,
  getVerificationProgress,
  putAssetListings,
  patchAssetListings,
  startProbe,
  submitAsset,
  type ListingDraftRow,
  type ProbeTask,
  type VerificationProgress,
} from '@/api/console/sell-quick'
import type { OverheadBearer, Protocol, ProxyInput, ProxyScheme, ProxyView, SourceTag as SourceTagCode } from '@/api/types'
import { useSessionStore } from '@/stores/session'
import { formatNumber } from '@/utils/format'
import { OVERHEAD_BEARER_HELP } from '@/utils/overhead'
import { checkProxyForm, dropsSavedAuth, emptyProxyForm, PROXY_DROP_AUTH_CONFIRM, proxyText, sameAsSaved, toProxyInput, type ProxyForm } from '@/utils/proxy'
import ProxyFields from './AssetDetail/ProxyFields.vue'
import { focusOpportunity } from './SellerOverview/opportunities'
import DataPolicyFields from '@/components/DataPolicyFields.vue'
import CapsFields from '@/components/CapsFields.vue'
import { CAPS_HELP, capsToForm, checkCapsForm, declCount, emptyCapsForm, formToDecl, sameDecl, type CapsForm } from '@/utils/caps'
import { putListingCapabilities } from '@/api/console/sell-listings'
import { DATA_POLICY_HELP, checkPolicyForm, emptyPolicyForm, formToPolicy, policyToForm, type DataPolicyForm } from '@/utils/datapolicy'
import ReportGroups from './AssetDetail/ReportGroups.vue'
import StatementModal from './AssetDetail/StatementModal.vue'
import { checkDisplayNote, checkPrice, errText, mpmToYuan, pctOf, PRICE_PATTERN, showErr, up, yuanToMpm } from './AssetDetail/sell-utils'
import { requestModel } from '@/api/console/sell-pricing'
import { checkInputOnlyPrice, isEmbedLike, kindBillingNote, kindLabel, kindTagColor, type ModelKind } from '@/utils/model-kind'
import { openContact } from '@/composables/contact'
import { useKycEta } from '@/composables/kyc-eta'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const editId = computed(() => (route.params.id ? String(route.params.id) : ''))
const isEdit = computed(() => !!editId.value)
// 保存方式与本次载入的表单绑定，防止编辑过程中查询参数变化导致全量覆盖。
const fromOpportunity = isEdit.value && route.query.source === 'opportunity'
const trial = useMarketTrial()
function importPlatform() {
  const saved = trial.value
  router.push({ path: '/sell/platforms/import', query: saved ? { model: saved.model, trial: saved.id } : {} })
}

const DRAFT_KEY = 'st-sell-new-draft'
const URL_RE = import.meta.env.DEV ? /^https?:\/\/[^\s/]+/i : /^https:\/\/[^\s/]+/i // 开发环境的假上游走 http（后端 ST_DEV_UPSTREAM_HOSTS 白名单）

/* ====================== 前置检查 ====================== */
const elig = ref<SellEligibility | null>(null)
const eligLoading = ref(true)
const kyc = computed(() => String(elig.value?.kyc_status ?? 'none').toLowerCase())
const canSell = computed(() => !!elig.value?.can_sell)
const frozen = computed(() => !!elig.value?.frozen)
/** 「检测并拉取模型」不可用的原因（冻结优先于未开通，冻结时 can_sell 也为 false） */
const detectBlock = computed(() => (frozen.value ? '卖出能力已冻结，暂不能检测' : canSell.value ? '' : '开通卖出能力后可检测'))
const needSign = computed(() => !canSell.value && kyc.value === 'approved' && !elig.value?.agreement_signed)
const signVisible = ref(false)
const signing = ref(false)

async function loadElig() {
  eligLoading.value = true
  try {
    elig.value = await getEligibility()
  } catch {
    elig.value = null
  } finally {
    eligLoading.value = false
  }
}

async function doSign(): Promise<boolean> {
  const aid = elig.value?.agreement_id
  if (!aid) {
    Message.error('暂时取不到《卖家服务协议》，请稍后再试')
    return false
  }
  signing.value = true
  try {
    // 签署记录存展示过的重点条款摘要版本（与 KycTab、AgreementModal 一致）
    elig.value = await signSellerAgreement({ agreement_id: aid, summary_version: AGREEMENT_SUMMARY_VERSION }, { silent: true })
    await loadElig()
    session.refreshAccount()
    Message.success('已签署《卖家服务协议》' + (canSell.value ? '，卖出能力已开通' : ''))
    return true
  } catch (e) {
    showErr(e)
    return false
  } finally {
    signing.value = false
  }
}

const { individualAuto } = useKycEta()
function goKyc() {
  saveLocalDraft(true)
  router.push({ path: '/account', query: { tab: 'kyc', redirect: route.fullPath } })
}

/* ====================== 步骤 ====================== */
const step = ref(1)
const pageLoading = ref(false)
const asset = ref<AssetDetail | null>(null)
const assetId = ref('')
const dirty = ref(false)
const submitted = ref(false)
/** 程序写入表单后等侦听器跑完再清除「有未保存修改」 */
function markClean() {
  nextTick(() => (dirty.value = false))
}

/** 资产下已有审核中或在售的挂牌：第 1 步只读（改 Key、改地址到资产详情） */
const step1Locked = computed(() => !!asset.value?.listings.some((l) => !['draft', 'rejected', 'delisted'].includes(l.status)))

/* ====================== 第 1 步 ====================== */
const form = reactive({
  base_url: '',
  api_key: '',
  protocol: 'openai' as Protocol,
  name: '',
  stream_timeout_sec: 60,
  timeout_sec: 600,
})
const keyMasked = ref('')
const changingKey = ref(true)
const protocolLocked = ref(false)
const endpointVendor = ref<string | null>(null)
const sourceTag = ref<SourceTagCode | null>(null)
const savedUrlHost = ref('')
const probing = ref(false)
const addrError = ref('')
const task = ref<ProbeTask | null>(null)
/** 检测结果对应的「地址 + 协议」；表单改了就要重新检测 */
const probedSig = ref('')
/** 最近一次提交检测的地址（编辑已有资产时为空：后端只回显主机名） */
const lastUrl = ref('')
const moreOpen = ref<string[]>([])

/* 出站代理：savedProxy = 资产当前的正式代理；proxyEditing = 本次检测要改代理（新资产恒为 true） */
const proxyForm = reactive<ProxyForm>(emptyProxyForm())
const savedProxy = ref<ProxyView | null>(null)
const proxyEditing = ref(true)
/** 代理部分的检测签名：没在改代理时固定为 saved；在改时按表单取值（凭证只在内存里） */
const proxySig = () =>
  proxyEditing.value ? [proxyForm.scheme, proxyForm.host.trim(), proxyForm.port ?? '', proxyForm.username, proxyForm.password].join('\u0001') : 'saved'
const sig = () => `${form.base_url.trim()}|${form.protocol}|${proxySig()}`
/** 本次检测对代理的操作：undefined 不改；null 去掉；对象 配置 / 更换 */
function proxyOp(): ProxyInput | null | undefined {
  if (!proxyEditing.value) return undefined
  // 点了「更换」但类型、主机、端口都没改、也没填账号：当作不改（已配置的账号密码继续沿用），不把账号静默去掉（审查问题 4）
  if (savedProxy.value && sameAsSaved(proxyForm, savedProxy.value)) return undefined
  const input = toProxyInput(proxyForm)
  if (!input) return savedProxy.value ? null : undefined
  return input
}
function editProxy() {
  const v = savedProxy.value
  Object.assign(proxyForm, emptyProxyForm(), v ? { scheme: v.scheme, host: v.host, port: v.port } : {})
  proxyEditing.value = true
}
function dropProxy() {
  Object.assign(proxyForm, emptyProxyForm())
  proxyEditing.value = true
}
function cancelProxyEdit() {
  Object.assign(proxyForm, emptyProxyForm())
  proxyEditing.value = !savedProxy.value
}
/** 代理改动已被后端接受：记下新的正式代理，清掉内存里的凭证 */
function proxySaved(v: ProxyView | null) {
  savedProxy.value = v
  Object.assign(proxyForm, emptyProxyForm(), v ? { scheme: v.scheme, host: v.host, port: v.port } : {})
  proxyEditing.value = !v
}

const urlError = computed(() => {
  const u = form.base_url.trim()
  if (!u) return ''
  if (!/^https:\/\//i.test(u) && !(import.meta.env.DEV && /^http:\/\//i.test(u))) return '只支持 https 地址'
  if (!URL_RE.test(u)) return '地址格式不对'
  return ''
})
const result = computed(() => task.value?.result ?? null)
const probeDone = computed(() => task.value?.status === 'done' || task.value?.status === 'failed')
const probeOk = computed(() => !!result.value && result.value.address === 'pass' && result.value.connectivity === 'pass')
const probeStale = computed(() => !!probedSig.value && probedSig.value !== sig())
const canNext1 = computed(() => canSell.value && probeOk.value && !probeStale.value && !probing.value)
/** 底部主按钮「检测并下一步」——没检测过或表单改了就先检测，通过后直接进第 2 步；已检测通过的就是「下一步」 */
const needDetect = computed(() => !probeOk.value || probeStale.value || !task.value)
const canDetectNext = computed(() => canSell.value && !frozen.value && !step1Locked.value && !probing.value)
async function detectAndNext() {
  if (!needDetect.value) return next1()
  await detect()
  if (canNext1.value) await next1()
}

/**
 * 失败项和改法写在对应输入框下（不再只在表单下方一条红框）。
 * 按错误文字和检测结果的 error_category 分到「接口地址」「API Key」「出站代理」三处；分不出来的仍显示在表单下方。
 */
const CAT_FIX: Record<string, { field: 'url' | 'key' | 'proxy'; fix: string }> = {
  auth_failed: { field: 'key', fix: '上游拒绝了这个 Key（401 / 403）：检查 Key 是否写全、是否已停用、额度是否用完' },
  key_unavailable: { field: 'key', fix: 'Key 已失效，请重新填写' },
  timeout: { field: 'url', fix: '上游响应超时：确认地址能从公网访问；上游慢的可在「更多设置」调大超时' },
  tls_error: { field: 'url', fix: '证书无效：上游要用受信任的 https 证书（不能是自签名）' },
  redirect: { field: 'url', fix: '地址返回了跳转：填跳转后的最终地址，通常以 /v1 结尾' },
  unreachable: { field: 'url', fix: '无法连接上游：检查域名拼写、端口，上游只允许指定 IP 访问的请配置出站代理' },
  address_forbidden: { field: 'url', fix: '地址解析到内网或保留地址，不能上架，请用公网地址' },
  not_found: { field: 'url', fix: '接口不存在（404）：OpenAI 兼容的地址一般要带 /v1，如 https://example.com/v1' },
  upstream_error: { field: 'url', fix: '上游返回了错误：先在自己的网关上确认这个 Key 能正常调用' },
  proxy_failed: { field: 'proxy', fix: '无法通过出站代理连接上游：检查代理地址、端口和账号密码' },
}
const fieldErrors = computed<{ url: string; key: string; proxy: string; other: string }>(() => {
  const out = { url: '', key: '', proxy: '', other: '' }
  const r = result.value
  if (r && !probeStale.value && !probing.value && !(r.address === 'pass' && r.connectivity === 'pass')) {
    const hit = r.error_category ? CAT_FIX[r.error_category] : undefined
    const msg = `${r.error_message || '检测未通过'}${hit ? `。改法：${hit.fix}` : ''}`
    out[hit?.field ?? (r.address !== 'pass' ? 'url' : 'other')] = msg
  }
  const e = addrError.value
  if (e) {
    if (/出站代理|代理/.test(e)) out.proxy = e
    else if (/Key/.test(e) && !/地址/.test(e)) out.key = e
    else if (/地址|https|域名/.test(e)) out.url = e
    else out.other = e
  }
  return out
})
const hasClaude = computed(() => (result.value?.models ?? []).some((m) => (m.model_code ?? m.upstream_model).toLowerCase().includes('claude')))

watch(
  () => [form.base_url, form.api_key, form.protocol, form.name, form.stream_timeout_sec, form.timeout_sec, proxySig()],
  () => (dirty.value = true),
)

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms))
let alive = true
onBeforeUnmount(() => {
  alive = false
  stopPoll()
})

async function pollTask(taskId: string) {
  for (let i = 0; i < 80 && alive; i++) {
    const t = await getProbeResult(taskId, { silent: true })
    task.value = t
    if (t.status === 'done' || t.status === 'failed') return t
    await sleep(1500)
  }
  throw new Error('检测超时，请稍后重试')
}

async function detect() {
  addrError.value = ''
  const newUrl = form.base_url.trim()
  const newKey = form.api_key.trim()
  if (!assetId.value && !newUrl) return (addrError.value = '请填写接口地址')
  if (newUrl && urlError.value) return (addrError.value = urlError.value)
  if (!assetId.value && !newKey) return (addrError.value = '请填写 API Key')
  if (/\s/.test(newKey)) return (addrError.value = 'API Key 不能包含空白字符')
  if (form.stream_timeout_sec > form.timeout_sec) return (addrError.value = '首字超时不能大于总超时')
  if (proxyEditing.value) {
    const pe = checkProxyForm(proxyForm)
    if (pe) return (addrError.value = `出站代理：${pe}`)
    if (dropsSavedAuth(proxyForm, savedProxy.value)) {
      const ok = await new Promise<boolean>((resolve) =>
        Modal.confirm({ ...PROXY_DROP_AUTH_CONFIRM, onOk: () => resolve(true), onCancel: () => resolve(false) }),
      )
      if (!ok) return
    }
  }
  const pop = proxyOp()
  const protoChanged = !!asset.value && form.protocol !== asset.value.protocol
  const urlChanged = !!newUrl && newUrl !== lastUrl.value
  probing.value = true
  task.value = null
  try {
    let taskId = ''
    // 已有草稿资产改协议、或什么都没改直接「重新检测」：地址、Key 不填即沿用已保存的（后端不解密，交给检测进程）
    const keepReprobe = !!assetId.value && (protoChanged || (!newKey && !urlChanged && pop === undefined))
    if (!assetId.value || (newUrl && newKey) || keepReprobe) {
      if (newUrl) lastUrl.value = newUrl
      const r = await startProbe(
        {
          base_url: newUrl || undefined,
          api_key: newKey || undefined,
          protocol: form.protocol,
          asset_id: assetId.value || undefined,
          name: form.name.trim() || undefined,
          timeout_sec: form.timeout_sec,
          stream_timeout_sec: form.stream_timeout_sec,
          proxy: pop,
        },
        { silent: true },
      )
      if (pop !== undefined) proxySaved(r.proxy)
      assetId.value = r.asset_id
      keyMasked.value = r.key_masked
      protocolLocked.value = r.protocol_locked
      endpointVendor.value = r.endpoint_vendor
      sourceTag.value = r.source_tag
      savedUrlHost.value = r.base_host
      if (r.protocol_locked) form.protocol = r.protocol
      taskId = r.task_id
    } else if (newKey) {
      // 草稿资产只换 Key：直接替换并重新检测（同时改了代理的，先改代理，Key 的检测任务就会经新代理）
      if (pop !== undefined) proxySaved((await changeAssetProxy(assetId.value, { proxy: pop }, { silent: true })).proxy)
      const r = await rotateAssetKey(assetId.value, { api_key: newKey }, { silent: true })
      keyMasked.value = r.key_masked
      taskId = r.task_id ?? ''
    } else if (urlChanged) {
      // 草稿资产只换地址：直接生效并重新检测（同时改了代理的，先改代理）
      if (pop !== undefined) proxySaved((await changeAssetProxy(assetId.value, { proxy: pop }, { silent: true })).proxy)
      const r = await changeAssetBaseUrl(assetId.value, { base_url: newUrl }, { silent: true })
      lastUrl.value = newUrl
      savedUrlHost.value = r.base_host
      taskId = r.task_id ?? ''
    } else if (pop !== undefined) {
      // 草稿资产只改出站代理：直接生效并重新检测（经新代理）
      const r = await changeAssetProxy(assetId.value, { proxy: pop }, { silent: true })
      proxySaved(r.proxy)
      taskId = r.task_id ?? ''
    }
    form.api_key = ''
    changingKey.value = false
    if (!taskId) throw new Error('没有检测任务，请重新填写接口地址和 Key 检测')
    const t = await pollTask(taskId)
    sourceTag.value = t.source_tag
    savedUrlHost.value = t.base_host
    probedSig.value = sig()
    if (t.result?.connectivity === 'pass') {
      clearLocalDraft()
      markClean()
    }
    await refreshAsset()
  } catch (e) {
    if (isApiError(e)) {
      addrError.value = errText(e)
      if (e.code === 'kyc_required' || e.code === 'seller_agreement_required') loadElig()
    } else addrError.value = (e as Error).message
  } finally {
    probing.value = false
  }
}

async function refreshAsset() {
  if (!assetId.value) return
  try {
    asset.value = await getAsset(assetId.value, { silent: true })
  } catch {
    /* 下一步会再读 */
  }
}

async function saveStep1Extras() {
  const a = asset.value
  if (!a) return
  const body: { name?: string; timeout_sec?: number; stream_timeout_sec?: number } = {}
  if (form.name.trim() && form.name.trim() !== a.name) body.name = form.name.trim()
  if (form.timeout_sec !== a.timeout_sec) body.timeout_sec = form.timeout_sec
  if (form.stream_timeout_sec !== a.stream_timeout_sec) body.stream_timeout_sec = form.stream_timeout_sec
  if (Object.keys(body).length) asset.value = await patchAsset(a.id, body, { silent: true })
}

async function next1() {
  if (!canNext1.value) return
  try {
    await saveStep1Extras()
    await enterStep2()
  } catch (e) {
    showErr(e)
  }
}

/* ====================== 本地草稿（未开通卖出时） ====================== */
interface LocalDraft {
  base_url: string
  protocol: Protocol
  /** 出站代理只存类型、主机、端口，不存账号密码 */
  proxy_scheme?: ProxyScheme | 'none'
  proxy_host?: string
  proxy_port?: number
  name: string
  stream_timeout_sec: number
  timeout_sec: number
  saved_at: number
}
function saveLocalDraft(silent = false) {
  try {
    const d: LocalDraft = {
      base_url: form.base_url,
      protocol: form.protocol,
      proxy_scheme: proxyForm.scheme,
      proxy_host: proxyForm.host,
      proxy_port: proxyForm.port,
      name: form.name,
      stream_timeout_sec: form.stream_timeout_sec,
      timeout_sec: form.timeout_sec,
      saved_at: Date.now(),
    }
    localStorage.setItem(DRAFT_KEY, JSON.stringify(d))
    markClean()
    if (!silent) Message.success('草稿已保存在本浏览器（不含 Key）')
  } catch {
    if (!silent) Message.warning('浏览器不允许本地存储，草稿未保存')
  }
}
function loadLocalDraft() {
  try {
    const raw = localStorage.getItem(DRAFT_KEY)
    if (!raw) return
    const d = JSON.parse(raw) as LocalDraft
    Object.assign(form, { base_url: d.base_url ?? '', protocol: d.protocol ?? 'openai', name: d.name ?? '', stream_timeout_sec: d.stream_timeout_sec ?? 60, timeout_sec: d.timeout_sec ?? 600 })
    if (d.proxy_scheme && ['http', 'https', 'socks5'].includes(d.proxy_scheme)) {
      Object.assign(proxyForm, emptyProxyForm(), { scheme: d.proxy_scheme, host: d.proxy_host ?? '', port: d.proxy_port })
    }
  } catch {
    /* 忽略损坏的草稿 */
  }
}
function clearLocalDraft() {
  try {
    localStorage.removeItem(DRAFT_KEY)
  } catch {
    /* ignore */
  }
}

/* ====================== 第 2 步 ====================== */
interface Row {
  key: string
  checked: boolean
  /** 进入第 2 步时系统替卖家默认勾上的（能对上目录的新模型）；定价提示表明不能上架时自动取消 */
  autoChecked?: boolean
  upstream_model: string
  model_code: string
  /** 平台统一名是按名称推断的（上游写法不同）：提示卖家核对 */
  matchedBy?: MatchedBy
  /** 没对上时的候选，一键选用 */
  suggestions?: MatchCandidate[]
  listingId?: string
  status?: ListingStatusCode
  needMore?: boolean
  /** 审核中、在售、暂停：只读，不随本次提交 */
  locked: boolean
  manual: boolean
  in: string
  out: string
  cr: string
  cw: string
  noCache: boolean
  rpm: number
  tpm: number
  /** 附加提示词由谁承担，默认 seller 纯净计费 */
  bearer: OverheadBearer
  /** 数据政策（选填；下拉 '' = 未声明）；policyOwn = false 时用全局设置 */
  policy: DataPolicyForm
  policyOwn: boolean
  /** 能力声明（选填）：工具调用、图片输入、JSON 模式与上下文 / 最大输出 / 目标首字延迟承诺 */
  caps: CapsForm
  /** 价格是系统预填的（guide 平台指导价 / ref80 参考价 8 折），卖家改过后清掉 */
  prefilled?: 'guide' | 'ref80'
}
type HintState = SellHint | 'loading' | 'missing' | 'error'
const rows = ref<Row[]>([])
const hints = reactive<Record<string, HintState>>({})
const modelOptions = ref<{ value: string; label: string; name: string }[]>([])
/** 各行下拉里正在输入的搜索词（判断要不要允许新建） */
const modelSearch = reactive<Record<string, string>>({})
/** ?model= 只在第一次进第 2 步时预选（之后卖家删掉那一行不再加回来） */
let modelPreselected = false
const opportunityMissing = ref(false)
const pct = ref(70)
const advOpen = ref<string[]>([])
const displayNote = ref('')
/** 卖家保证条款摘要：开通卖出时已随《卖家服务协议》签署，提交时在确认框里再写一遍，不再每次单独勾选 */
const WARRANTY_TEXT = '对所提供接口的货源合法性和模型真实性负责，按所声明的数据政策处理买家数据、不超出声明留存或使用，不篡改响应内容。'
const saving = ref(false)
let rowSeq = 0

function hintOf(code: string): SellHint | null {
  const h = hints[code]
  return h && typeof h === 'object' ? h : null
}
/** 输入框下方的参考价「输入 / 输出」，没有时「暂无」 */
function pairText(p: { price_in_micros_per_m: number; price_out_micros_per_m: number } | null | undefined): string {
  return p ? `${mpmToYuan(p.price_in_micros_per_m)} / ${mpmToYuan(p.price_out_micros_per_m)}` : '暂无'
}

/** 目录模型类型（向量 / 重排只按输入价计费：输出价不填、提交 0，只能纯净计费） */
const modelKinds = reactive<Record<string, ModelKind>>({})
function embedRow(r: { model_code: string }): boolean {
  return isEmbedLike(modelKinds[r.model_code])
}

async function ensureHint(code: string) {
  const c = code.trim().toLowerCase()
  if (!c || hints[c]) return
  hints[c] = 'loading'
  try {
    hints[c] = await getSellHint(c, { silent: true })
  } catch (e) {
    hints[c] = isApiError(e) && e.status === 404 ? 'missing' : 'error'
  }
  const wasDirty = dirty.value
  for (const r of rows.value) if (normCode(r.model_code) === c) prefillPrice(r)
  if (!wasDirty) markClean()
}

/** 价格还空着的行预填平台指导价，没有指导价按官方参考价的 80%（卖家可以改） */
function prefillPrice(r: Row) {
  if (r.locked || r.in || r.out) return
  const h = hintOf(r.model_code)
  if (!h) return
  if (h.guide) {
    r.in = mpmToYuan(h.guide.price_in_micros_per_m)
    r.out = mpmToYuan(h.guide.price_out_micros_per_m)
    r.prefilled = 'guide'
  } else if (h.ref.price_in_micros_per_m > 0 && h.ref.price_out_micros_per_m > 0) {
    r.in = mpmToYuan(pctOf(h.ref.price_in_micros_per_m, 80))
    r.out = mpmToYuan(pctOf(h.ref.price_out_micros_per_m, 80))
    r.prefilled = 'ref80'
  }
}

/* ---------------- 目录里没有的模型：申请加入目录、联系平台 ---------------- */
const requested = reactive<Record<string, boolean>>({})
async function askCatalog(r: Row) {
  const name = (r.upstream_model || r.model_code).trim()
  if (!name) return
  try {
    const res = await requestModel({ model_name: name }, { silent: true })
    requested[name] = true
    Message.success(res.message)
  } catch (e) {
    showErr(e)
  }
}

/** 平台模型代码的规范形式（去空白、小写），下拉去重和比较都用它 */
const normCode = (v: unknown) => String(v ?? '').trim().toLowerCase()

/**
 * 平台模型下拉：检测结果、资产已有挂牌、行情表三个来源按 model_code 去重（先到的名称为准，没有名称的用后来的补），
 * extraCodes 是各行已选的模型（保证每个取值都有选项，Arco 就不会再另列一项）。
 */
async function loadModelOptions(extraCodes: string[] = []) {
  const m = new Map<string, string>()
  const add = (code: unknown, name: unknown) => {
    const c = normCode(code)
    if (!c) return
    const n = String(name ?? '').trim()
    const old = m.get(c)
    if (old === undefined || (old === c && n && n !== c)) m.set(c, n || c)
  }
  for (const d of result.value?.models ?? []) add(d.model_code, d.display_name)
  for (const l of asset.value?.listings ?? []) add(l.model_code, l.model_display_name)
  try {
    const c = await listCatalogModels({ listable: true }, { silent: true })
    for (const r of c.items ?? []) {
      add(r.model_code, r.display_name)
      if (r.kind) modelKinds[r.model_code] = r.kind
    }
  } catch {
    try {
      const t = await getTicker(undefined, { silent: true })
      for (const r of t.data?.items ?? []) add(r.model_code, r.display_name)
    } catch {
      /* 下拉少几个选项，可以手填 */
    }
  }
  for (const c of extraCodes) add(c, '')
  modelOptions.value = [...m].map(([value, name]) => ({ value, name, label: name === value ? value : `${name}（${value}）` }))
}

/** 输入（或选中）的是已有选项的代码或名称时，换成那个选项的 model_code；否则原样规范化 */
function toModelCode(v: unknown): string {
  const c = normCode(v)
  if (!c) return ''
  const hit = modelOptions.value.find((o) => o.value === c || o.name.toLowerCase() === c || o.label.toLowerCase() === c)
  return hit ? hit.value : c
}
/** 下拉里能不能把输入新建成一项：输入和已有选项的代码或名称相同就不能（否则同一个模型出现两次） */
function canCreate(r: Row): boolean {
  const q = normCode(modelSearch[r.key])
  return !q || !modelOptions.value.some((o) => o.value === q || o.name.toLowerCase() === q || o.label.toLowerCase() === q)
}

/** 上游模型名的词（去掉「厂商/」前缀，按 - _ . : 空白切开） */
function nameTokens(v: string): string[] {
  const s = v.trim().toLowerCase()
  return s.slice(s.lastIndexOf('/') + 1).split(/[-_.:\s]+/).filter(Boolean)
}
/**
 * 上游模型名与平台模型的相近度：0 不像；3 去掉厂商前缀后相同；2 以平台模型结尾（如 mock-gpt-4o、azure-gpt-4o）；
 * 1 以平台模型开头且后面只有日期 / 版本数字（如 gpt-4o-0806）。gpt-4o-mini 这类后面接别的词的不算（是另一个模型）。
 */
function nameScore(upstream: string, code: string): number {
  const u = nameTokens(upstream)
  const c = nameTokens(code)
  if (!u.length || !c.length || u.length < c.length) return 0
  const same = (a: string[], b: string[]) => a.length === b.length && a.every((x, i) => x === b[i])
  if (same(u, c)) return 3
  if (same(u.slice(u.length - c.length), c)) return 2
  if (same(u.slice(0, c.length), c) && u.slice(c.length).every((x) => /^\d+$/.test(x))) return 1
  return 0
}

/** ?model= 预选（见文件头）。返回预选到的那一行 */
function preselectModel(list: Row[], code: string): Row | null {
  const has = list.find((r) => r.model_code === code)
  if (has) {
    if (!has.locked && has.status !== 'delisted') has.checked = true
    return has
  }
  let best: Row | null = null
  let bestScore = 0
  for (const r of list) {
    if (r.model_code || r.listingId || r.locked || !r.upstream_model) continue
    const sc = nameScore(r.upstream_model, code)
    // 同分取名字更短的（多出的前后缀更少）
    if (sc > bestScore || (sc && sc === bestScore && best && r.upstream_model.length < best.upstream_model.length)) {
      best = r
      bestScore = sc
    }
  }
  const row = best ?? newRow({ manual: true })
  row.model_code = code
  row.checked = true
  const i = list.indexOf(row)
  if (i >= 0) list.splice(i, 1)
  list.unshift(row)
  return row
}

function newRow(p: Partial<Row>): Row {
  return {
    key: `r${++rowSeq}`,
    checked: false,
    upstream_model: '',
    model_code: '',
    locked: false,
    manual: false,
    in: '',
    out: '',
    cr: '',
    cw: '',
    noCache: false,
    rpm: 60,
    tpm: 200000,
    bearer: 'seller',
    policy: emptyPolicyForm(),
    policyOwn: false,
    caps: emptyCapsForm(),
    ...p,
  }
}

async function enterStep2() {
  pageLoading.value = true
  try {
    if (assetId.value) asset.value = await getAsset(assetId.value, { silent: true })
    if (!task.value && asset.value?.latest_probe?.task_id) {
      try {
        task.value = await getProbeResult(asset.value.latest_probe.task_id, { silent: true })
      } catch {
        /* 没有检测结果时手动添加 */
      }
    }
    displayNote.value = asset.value?.summary ?? ''
    const list: Row[] = []
    const byCode = new Map<string, Row>()
    for (const l of asset.value?.listings ?? []) {
      const editable = ['draft', 'rejected', 'delisted'].includes(l.status) && !l.delist_violation
      const p = l.price
      const r = newRow({
        checked: editable && l.status !== 'delisted',
        upstream_model: l.upstream_model,
        model_code: l.model_code,
        listingId: l.id,
        status: l.status,
        needMore: l.sub_status === 'need_more',
        locked: !editable,
        in: mpmToYuan(p?.price_in_micros_per_m),
        out: mpmToYuan(p?.price_out_micros_per_m),
        cr: p && p.cache_supported && p.price_cache_read_micros_per_m !== p.price_in_micros_per_m ? mpmToYuan(p.price_cache_read_micros_per_m) : '',
        cw: p && p.cache_supported && p.price_cache_write_micros_per_m !== p.price_in_micros_per_m ? mpmToYuan(p.price_cache_write_micros_per_m) : '',
        noCache: p ? !p.cache_supported : false,
        rpm: l.rpm_limit,
        tpm: l.tpm_limit,
        bearer: l.overhead_bearer ?? 'seller',
        policy: policyToForm(l.data_policy_pending ?? l.data_policy),
        caps: capsToForm(l.capabilities),
      })
      list.push(r)
      byCode.set(l.model_code, r)
    }
    // 数据政策一组全局设置，与全局不同的行标「单独设置」
    const firstEditable = list.find((r) => !r.locked)
    globalPolicy.value = firstEditable ? { ...firstEditable.policy } : emptyPolicyForm()
    for (const r of list) r.policyOwn = !r.locked && JSON.stringify(r.policy) !== JSON.stringify(globalPolicy.value)
    const seenUpstream = new Set(list.map((r) => r.upstream_model))
    for (const d of result.value?.models ?? []) {
      if (d.model_code && byCode.has(d.model_code)) continue
      if (!d.model_code && seenUpstream.has(d.upstream_model)) continue
      list.push(newRow({ upstream_model: d.upstream_model, model_code: d.model_code ?? '', checked: false, matchedBy: d.matched_by, suggestions: d.suggestions }))
    }
    const want = normCode(route.query.model)
    // 能对上目录的新模型默认勾上（不超过剩余挂牌名额；从模型页带 ?model= 进来的只勾那一个）
    if (!want && !list.some((r) => r.checked)) {
      const fresh = list.filter((r) => !r.locked && !r.listingId && r.model_code)
      const slots = (elig.value?.listing_limit ?? 5) - (elig.value?.listed_count ?? 0)
      if (fresh.length && fresh.length <= slots) for (const r of fresh) Object.assign(r, { checked: true, autoChecked: true })
    }
    if (fromOpportunity) {
      const listing = typeof route.query.listing_id === 'string' ? route.query.listing_id : undefined
      opportunityMissing.value = !focusOpportunity(list, want, listing)
    } else if (want && !modelPreselected) {
      modelPreselected = true
      preselectModel(list, want)
    }
    if (!list.length) list.push(newRow({ manual: true }))
    // 选项先于各行的取值准备好（每个已选的模型都有选项），下拉里不会因为异步加载另列一项
    await loadModelOptions([...list.map((r) => r.model_code), ...list.flatMap((r) => (r.suggestions ?? []).map((s) => s.model_code))])
    rows.value = list
    for (const r of list) if (r.model_code) ensureHint(r.model_code)
    step.value = 2
    markClean()
  } catch (e) {
    showErr(e)
  } finally {
    pageLoading.value = false
  }
}

/** 全部模型共用的数据政策（同一资产各模型通常是同一套处理方式），个别模型可以「单独设置」 */
const globalPolicy = ref<DataPolicyForm>(emptyPolicyForm())
const policyOf = (r: Row) => (r.policyOwn ? r.policy : globalPolicy.value)
function toggleOwnPolicy(r: Row, own: boolean) {
  r.policyOwn = own
  if (own) r.policy = { ...globalPolicy.value }
}

/**
 * 手填上游模型名后（失焦）还没选平台模型的：按平台统一名匹配（catalog/match.go）。唯一对上的直接填上并标「按名称推断」，
 * 对不上的给最多 3 个候选一键选用。平台目录只用统一标准名，上游怎么叫都对应到它。
 */
async function onUpstreamBlur(r: Row) {
  const name = r.upstream_model.trim()
  if (!name || r.model_code || r.locked) return
  try {
    const m = await matchCatalogModel(name, { silent: true })
    if (r.model_code || r.upstream_model.trim() !== name) return
    if (m.model_code) {
      ensureOption(m.model_code, '')
      onModelChange(r, m.model_code)
      r.matchedBy = m.matched_by ?? undefined
    } else {
      r.suggestions = m.suggestions
      for (const x of m.suggestions) ensureOption(x.model_code, x.display_name)
    }
  } catch {
    /* 匹配是辅助：失败不打扰，卖家照常手选 */
  }
}
/** 下拉里没有这个模型时补一项（不重读目录，免得冲掉其他行的选项） */
function ensureOption(code: string, name: string) {
  const c = normCode(code)
  if (!c || modelOptions.value.some((o) => o.value === c)) return
  const n = name.trim() || c
  modelOptions.value = [...modelOptions.value, { value: c, name: n, label: n === c ? c : `${n}（${c}）` }]
}
function pickSuggestion(r: Row, code: string) {
  onModelChange(r, code)
  r.suggestions = undefined
}
function addRow() {
  rows.value.push(newRow({ manual: true, checked: true }))
}
function removeRow(r: Row) {
  rows.value = rows.value.filter((x) => x !== r)
}
function onModelChange(r: Row, v: unknown) {
  r.model_code = toModelCode(v)
  r.matchedBy = undefined
  modelSearch[r.key] = ''
  if (r.prefilled) {
    r.in = ''
    r.out = ''
    r.prefilled = undefined
  }
  if (r.model_code) {
    ensureHint(r.model_code)
    prefillPrice(r)
    // 选了平台模型就是要卖，自动勾上（不能卖的行由下面的 watch 在 blockReason 出现时取消 autoChecked）
    if (!r.checked && !r.locked && !blockReason(r)) Object.assign(r, { checked: true, autoChecked: true })
  }
  dirty.value = true
}

watch(rows, () => (dirty.value = true), { deep: true })

/** 一行为什么不能勾选（空字符串 = 可以） */
/** 模型还没有验真基线，本次上架走「首个上架采集」（提示，不拦） */
function firstListing(r: Row): boolean {
  const h = r.model_code ? hints[r.model_code] : undefined
  return typeof h === 'object' && !!h.baseline_pending
}
function blockReason(r: Row): string {
  if (r.locked) return ''
  if (!r.model_code) return '请选择平台模型'
  const h = hints[r.model_code]
  if (h === 'loading' || h === undefined) return ''
  if (h === 'missing') return '目录里没有的模型暂不能上架，可以申请加入目录'
  if (h === 'error') return '定价提示加载失败，请稍后重试'
  if (!h.listable) return '该模型暂未开放上架，可联系平台'
  if (form.protocol === 'anthropic' && !(h.vendor.toLowerCase() === 'anthropic' || h.model_code.startsWith('claude'))) return 'Anthropic 原生协议的资产只能挂 Claude 系列模型'
  return ''
}

// 默认勾上的行，定价提示回来后发现不能上架的（目录缺、缺验真基线等）自动取消，不让卖家一进来就看到报错
watch(
  () => rows.value.map((r) => (r.autoChecked ? blockReason(r) : '')).join('|'),
  () => {
    for (const r of rows.value) if (r.autoChecked && r.checked && blockReason(r)) Object.assign(r, { checked: false, autoChecked: false })
  },
)
const policyOpen = ref(false)
/** 能力声明：默认收起，填了的显示「已声明」 */
const capsOpen = ref(false)
const capsFilled = computed(() => editableChecked.value.some((r) => declCount(r.caps ?? emptyCapsForm()) > 0))
const policyFilled = computed(() => JSON.stringify(globalPolicy.value) !== JSON.stringify(emptyPolicyForm()) || rows.value.some((r) => r.policyOwn))
const selectable = computed(() => rows.value.filter((r) => !r.locked && (r.checked || !blockReason(r))))
const allChecked = computed(() => selectable.value.length > 0 && selectable.value.every((r) => r.checked))
const someChecked = computed(() => selectable.value.some((r) => r.checked) && !allChecked.value)
function toggleAll(v: boolean | (string | number | boolean)[]) {
  for (const r of selectable.value) r.checked = !!v
}

function invalidCachePrice(r: Row) {
  return !r.noCache && [r.cr, r.cw].some(price => !!price && !PRICE_PATTERN.test(price))
}

function rowErrors(r: Row): string[] {
  if (!r.checked || r.locked) return []
  const errs: string[] = []
  const b = blockReason(r)
  if (b) errs.push(b)
  if (!r.upstream_model.trim()) errs.push('上游模型名必填')
  else if (/\s/.test(r.upstream_model.trim())) errs.push('上游模型名不能包含空白')
  const c = rowCheck(r)
  if (c.error) errs.push(c.error)
  if (embedRow(r) && r.bearer === 'buyer') errs.push('向量、重排模型没有附加提示词，只能选纯净计费')
  if (invalidCachePrice(r)) errs.push('缓存价最多 4 位小数')
  if (!(r.rpm >= 1) || !(r.tpm >= 1)) errs.push('每分钟请求数（RPM）、每分钟 token 数（TPM）必须是正整数')
  const pe = checkPolicyForm(policyOf(r))
  if (pe) errs.push(`数据政策：${pe}`)
  const ce = checkCapsForm(r.caps ?? emptyCapsForm(), { embed: embedRow(r) })
  if (ce) errs.push(`能力声明：${ce}`)
  const dup = rows.value.filter((x) => x.model_code && x.model_code === r.model_code && (x.checked || x.locked))
  if (dup.length > 1) errs.push('同一资产对同一平台模型只能有一个挂牌')
  return errs
}
function rowCheck(r: Row) {
  if (embedRow(r)) return checkInputOnlyPrice(hintOf(r.model_code), yuanToMpm(r.in))
  return checkPrice(hintOf(r.model_code), yuanToMpm(r.in), yuanToMpm(r.out))
}

const editableChecked = computed(() => rows.value.filter((r) => r.checked && !r.locked))
const lockedRows = computed(() => rows.value.filter((r) => r.locked))
const allErrors = computed(() => editableChecked.value.flatMap((r) => rowErrors(r).map((e) => `${r.model_code || r.upstream_model || '新行'}：${e}`)))
const noteError = computed(() => checkDisplayNote(displayNote.value))
const estimatedOffers = computed(() => editableChecked.value.map((r) => {
  const caps = r.caps && formToDecl(r.caps)
  const inputOnly = embedRow(r)
  return {
    key: JSON.stringify([r.key, r.model_code, r.upstream_model]),
    name: r.model_code || r.upstream_model || '待定模型',
    model: r.model_code,
    input: yuanToMpm(r.in),
    output: inputOnly ? 0 : yuanToMpm(r.out),
    cacheRead: r.noCache ? null : yuanToMpm(r.cr),
    cacheWrite: r.noCache ? null : yuanToMpm(r.cw),
    context: caps?.context_length,
    maxOutput: caps?.max_output,
    invalidPrice: !!rowCheck(r).error || invalidCachePrice(r),
    inputOnly,
    buyerOverhead: r.bearer === 'buyer',
    fee: hintOf(r.model_code)?.fee_rate_ppm ?? elig.value?.service_fee_ppm ?? null,
  }
}))
const canSubmit = computed(() => canSell.value && !frozen.value && editableChecked.value.length > 0 && !allErrors.value.length && !noteError.value && !saving.value)
const submitBlock = computed(() => {
  if (!editableChecked.value.length) return '请至少勾选一个模型'
  if (allErrors.value.length) return allErrors.value[0]
  if (noteError.value) return `展示说明${noteError.value}`
  return ''
})

function fill(kind: 'market' | 'guide' | 'pct') {
  let skipped = 0
  for (const r of editableChecked.value) {
    const h = hintOf(r.model_code)
    if (!h) {
      skipped++
      continue
    }
    const pair = kind === 'market' ? h.market_min : kind === 'guide' ? h.guide : null
    if (kind === 'pct') {
      r.in = mpmToYuan(pctOf(h.ref.price_in_micros_per_m, pct.value))
      r.out = mpmToYuan(pctOf(h.ref.price_out_micros_per_m, pct.value))
    } else if (pair) {
      r.in = mpmToYuan(pair.price_in_micros_per_m)
      r.out = mpmToYuan(pair.price_out_micros_per_m)
    } else skipped++
    r.prefilled = undefined
  }
  if (!editableChecked.value.length) Message.info('请先勾选要卖的模型')
  else if (skipped) Message.info(`${skipped} 个模型暂无${kind === 'market' ? '本站当前最低价' : kind === 'guide' ? '平台指导价' : '参考价'}，未填入`)
}

function payloadRows(): ListingDraftRow[] {
  return editableChecked.value.map((r) => {
    const base: ListingDraftRow = {
      model_code: r.model_code,
      upstream_model: r.upstream_model.trim(),
      price_in_micros_per_m: yuanToMpm(r.in)!,
      price_out_micros_per_m: embedRow(r) ? 0 : yuanToMpm(r.out)!,
      rpm_limit: r.rpm,
      tpm_limit: r.tpm,
      cache_supported: !r.noCache,
      overhead_bearer: r.bearer,
      data_policy: formToPolicy(policyOf(r)),
    }
    if (!r.noCache) {
      if (r.cr) base.price_cache_read_micros_per_m = yuanToMpm(r.cr)!
      if (r.cw) base.price_cache_write_micros_per_m = yuanToMpm(r.cw)!
    }
    return base
  })
}

/** 挂牌行保存后逐个写能力声明（与已存的相同就不发）；返回的 detail 里同步更新 capabilities */
async function saveCaps(detail: AssetDetail): Promise<void> {
  for (const r of editableChecked.value) {
    const l = detail.listings.find((x) => x.model_code === r.model_code)
    if (!l) continue
    const want = formToDecl(r.caps ?? emptyCapsForm())
    if (sameDecl(want, l.capabilities?.declared)) continue
    const res = await putListingCapabilities(l.id, want, { silent: true })
    l.capabilities = res.capabilities
  }
}

async function saveRows(): Promise<AssetDetail> {
  const save = fromOpportunity ? patchAssetListings : putAssetListings
  const detail = await save(assetId.value, payloadRows(), { silent: true })
  await saveCaps(detail)
  if ((displayNote.value.trim() || '') !== (detail.summary ?? '')) {
    return await patchAsset(assetId.value, { summary: displayNote.value.trim() }, { silent: true })
  }
  return detail
}

async function saveDraft() {
  if (!canSell.value || !assetId.value) {
    saveLocalDraft()
    return
  }
  if (step.value !== 2) {
    try {
      await saveStep1Extras()
      markClean()
      Message.success(assetId.value ? '草稿已保存（Key 已加密存储）' : '草稿已保存')
    } catch (e) {
      showErr(e)
    }
    return
  }
  if (!editableChecked.value.length) {
    Message.info('还没有勾选模型，接口地址和 Key 已保存')
    markClean()
    return
  }
  if (allErrors.value.length) {
    Message.warning(allErrors.value[0])
    return
  }
  saving.value = true
  try {
    asset.value = await saveRows()
    markClean()
    Message.success('草稿已保存')
  } catch (e) {
    showErr(e)
  } finally {
    saving.value = false
  }
}

function confirmSubmit() {
  if (!canSubmit.value) {
    if (submitBlock.value) Message.warning(submitBlock.value)
    return
  }
  const items = editableChecked.value
  Modal.confirm({
    title: `提交验真：将生成 ${items.length} 个挂牌`,
    content: items
        .map((r) => `${r.model_code}（${r.upstream_model}）：输入 ¥${r.in}${embedRow(r) ? '（只按输入计费）' : ` / 输出 ¥${r.out}`} 每百万 token${rowCheck(r).warn ? '，低于限价下限将转人工审核' : ''}`)
        .join('\n') + `\n\n验真与抽检产生的上游费用由你承担。提交即表示你按《卖家服务协议》保证：${WARRANTY_TEXT}`,
    okText: '提交验真',
    modalClass: 'na-confirm',
    onBeforeOk: async () => doSubmit(),
  })
}

const submittedIds = ref<string[]>([])
async function doSubmit(): Promise<boolean> {
  saving.value = true
  try {
    const codes = new Set(editableChecked.value.map((r) => r.model_code))
    const detail = await saveRows()
    asset.value = detail
    const ids = detail.listings.filter((l) => l.status === 'draft' && codes.has(l.model_code)).map((l) => l.id)
    // 空数组的服务端语义是提交全部草稿，目标发生变化时必须停止。
    if (!ids.length || ids.length !== codes.size) {
      Message.warning('所选挂牌状态已变化，请刷新后重新确认')
      return false
    }
    const r = await submitAsset(assetId.value, { accept_terms: true, terms_version: elig.value?.agreement_version ?? undefined, listing_ids: ids }, { silent: true })
    submittedIds.value = r.listings.map((x) => x.listing_id)
    submitted.value = true
    markClean()
    clearLocalDraft()
    Message.success('已提交，开始自动验真')
    step.value = 3
    startPoll()
    return true
  } catch (e) {
    showErr(e)
    return false
  } finally {
    saving.value = false
  }
}

/* ====================== 第 3 步 ====================== */
const progress = ref<VerificationProgress | null>(null)
let timer: ReturnType<typeof setTimeout> | null = null
let polls = 0
function stopPoll() {
  if (timer) clearTimeout(timer)
  timer = null
}
async function poll() {
  if (!assetId.value || !alive) return
  try {
    progress.value = await getVerificationProgress(assetId.value, { silent: true })
  } catch {
    /* 下一轮再试 */
  }
  const still = progress.value?.running || cards.value.some((c) => c.status === 'verifying')
  // 最多轮询约 30 分钟；之后靠站内信通知
  if (still && alive && ++polls < 600) timer = setTimeout(poll, 3000)
}
function startPoll() {
  stopPoll()
  polls = 0
  poll()
}
const cards = computed(() => {
  const ls = progress.value?.listings ?? []
  const pick = submittedIds.value.length ? ls.filter((l) => submittedIds.value.includes(l.listing_id)) : ls.filter((l) => l.report && l.report.trigger === 'listing')
  return pick
})
/** 转人工时告诉卖家原因（只有仿冒官方域名、违规记录、明显低于市场价、主机名近期被暂停、附加提示词明显变大等例外才人工确认；具体风控原因不对卖家展开） */
const manualHint = '存在需要平台人工确认的情形'
/** 系统驳回的人工复核入口直达卖家中心「争议与申诉 › 人工复核申请」（第二步起不用再切到买家端账号页，列表里就有这条可申请的结论） */
const AUTO_REVIEW_LINK = '/sell/auto-reviews'
function outcome(c: VerificationProgress['listings'][number]) {
  const r = c.report
  if (c.status === 'listed') return { kind: 'success', text: '验真通过，已自动上架' }
  if (c.status === 'rejected' && (r?.verdict === 'gray' || r?.gray_flag))
    return { kind: 'error', text: '验真发现模型一致性存疑（已换题复测仍存疑），系统未予通过。可检查上游后修改重新提交，或申请人工复核。', reviewLink: AUTO_REVIEW_LINK }
  if (c.status === 'rejected') return { kind: 'error', text: `验真未通过：${r?.conclusion?.replace(/^未通过：/, '') || '必过项失败'}。请按失败项的修复建议修改后重新提交。` }
  if (c.status === 'pending_review' && (r?.verdict === 'gray' || r?.gray_flag))
    return { kind: 'warning', text: '验真需要平台确认（模型一致性或首个上架的模型基线），已转人工审核。你可以补充说明材料。' }
  if (c.status === 'pending_review') return { kind: 'success', text: `验真通过，已进入人工审核，预计 1 个工作日内完成（${manualHint}）` }
  if (r?.state === 'error') return { kind: 'info', text: '平台验真服务暂不可用，未出结论，将自动重试' }
  if (c.status === 'draft') return { kind: 'info', text: '已撤回，回到草稿' }
  return null
}
const allDone = computed(() => cards.value.length > 0 && cards.value.every((c) => c.status !== 'verifying'))
const statement = reactive({ visible: false, target: null as { id: string; model_code: string } | null })

async function backToEdit() {
  stopPoll()
  submittedIds.value = []
  submitted.value = false
  await enterStep2()
}
function continueNew() {
  stopPoll()
  if (isEdit.value) {
    router.push('/sell/new')
    return
  }
  // 同一路由：就地重置
  Object.assign(form, { base_url: '', api_key: '', protocol: 'openai', name: '', stream_timeout_sec: 60, timeout_sec: 600 })
  Object.assign(statement, { visible: false, target: null })
  asset.value = null
  assetId.value = ''
  keyMasked.value = ''
  changingKey.value = true
  protocolLocked.value = false
  endpointVendor.value = null
  sourceTag.value = null
  savedUrlHost.value = ''
  Object.assign(proxyForm, emptyProxyForm())
  savedProxy.value = null
  proxyEditing.value = true
  task.value = null
  probedSig.value = ''
  rows.value = []
  displayNote.value = ''
  submittedIds.value = []
  progress.value = null
  submitted.value = false
  step.value = 1
  markClean()
}

/* ====================== 进入页面 ====================== */
async function init() {
  await loadElig()
  if (needSign.value && elig.value?.can_sign_agreement) signVisible.value = true
  if (!isEdit.value) {
    loadLocalDraft()
    markClean()
    return
  }
  pageLoading.value = true
  try {
    assetId.value = editId.value
    const a = await getAsset(editId.value, { silent: true })
    asset.value = a
    Object.assign(form, { base_url: '', api_key: '', protocol: a.protocol, name: a.name, stream_timeout_sec: a.stream_timeout_sec, timeout_sec: a.timeout_sec })
    keyMasked.value = a.key_masked
    changingKey.value = false
    sourceTag.value = a.source_tag
    endpointVendor.value = a.endpoint_vendor
    savedUrlHost.value = a.base_host
    proxySaved(a.proxy ?? null)
    protocolLocked.value = a.source_tag === 'official'
    if (a.latest_probe?.task_id) {
      try {
        task.value = await getProbeResult(a.latest_probe.task_id, { silent: true })
      } catch {
        task.value = null
      }
    }
    probedSig.value = sig()
    markClean()
    const verifying = a.listings.some((l) => l.status === 'verifying')
    if (verifying) {
      submittedIds.value = a.listings.filter((l) => l.status === 'verifying').map((l) => l.id)
      step.value = 3
      startPoll()
    } else if (route.query.step === '2' || step1Locked.value || probeOk.value) {
      await enterStep2()
    }
  } catch (e) {
    if (isApiError(e) && e.status === 404) {
      Message.error('资产不存在')
      router.replace('/sell/listings')
    } else showErr(e)
  } finally {
    pageLoading.value = false
  }
}
onMounted(init)

/* ====================== 离开确认 ====================== */
onBeforeRouteLeave(() => {
  if (!dirty.value || submitted.value || step.value === 3) return true
  return new Promise<boolean>((resolve) => {
    Modal.confirm({
      title: '离开本页？',
      content: canSell.value ? '有未保存的修改，离开后会丢失。' : '有未保存的修改。草稿只存在本浏览器（不含 Key），可以先点「保存草稿」。',
      okText: '离开',
      cancelText: '留下',
      onOk: () => resolve(true),
      onCancel: () => resolve(false),
    })
  })
})
function beforeUnload(e: BeforeUnloadEvent) {
  if (dirty.value && !submitted.value && step.value !== 3) {
    e.preventDefault()
    e.returnValue = ''
  }
}
onMounted(() => window.addEventListener('beforeunload', beforeUnload))
onBeforeUnmount(() => window.removeEventListener('beforeunload', beforeUnload))

function cancel() {
  router.push(isEdit.value ? `/sell/assets/${assetId.value}` : '/sell/listings')
}

const headerDesc = computed(() =>
  fromOpportunity ? '仅保存勾选的模型，其他草稿将保留。' :
    isEdit.value ? '修改草稿或被驳回的挂牌后重新提交验真；已上架资产在这里添加模型。' : '填写接口信息、选择模型并定价，提交后自动验真。',
)
</script>

<template>
  <div class="st-page na">
    <PageHeader :description="headerDesc">
      <template #extra>
        <a-space v-if="step < 3">
          <a-button :disabled="frozen || saving" @click="saveDraft">保存草稿</a-button>
          <a-button @click="cancel">取消</a-button>
        </a-space>
      </template>
    </PageHeader>

    <!-- 前置检查 -->
    <!-- 卖出能力冻结的红色横幅由卖家中心布局统一显示（UserLayout） -->
    <div v-if="!frozen && !eligLoading && !canSell" class="st-card na__guide">
      <template v-if="kyc === 'pending'">
        <div class="na__guide-title">实名审核中，通过后即可检测并提交</div>
        <p>表单可以先填，草稿只存在本浏览器（不含 Key），开通后回填，Key 需重新输入。</p>
      </template>
      <template v-else-if="kyc === 'approved'">
        <div class="na__guide-title">签署《卖家服务协议》后即可上架</div>
        <p>你已完成实名认证，签署协议后开通卖出能力。</p>
        <a-button type="primary" @click="signVisible = true">签署协议</a-button>
      </template>
      <template v-else>
        <div class="na__guide-title">卖出前需要先完成实名认证（个人{{ individualAuto ? '约 1 分钟' : '人工审核约 1 个工作日' }}，企业人工审核约 1 个工作日）。</div>
        <p>
          {{ kyc === 'need_more' ? '实名材料需要补充。' : kyc === 'rejected' ? '上次实名未通过，请重新提交。' : kyc === 'expired' ? '实名已失效，请重新认证。' : '' }}
          提交实名时一并签署《卖家服务协议》，实名通过后开通卖出能力。表单可以先填，草稿只存在本浏览器（不含 Key）。
        </p>
        <a-button type="primary" @click="goKyc">去实名</a-button>
      </template>
    </div>

    <div class="st-card na__main">
      <a-steps :current="step" class="na__steps" label-placement="horizontal">
        <a-step>接口地址和 Key</a-step>
        <a-step>模型与定价</a-step>
        <a-step>自动验真</a-step>
      </a-steps>

      <a-spin :loading="pageLoading" class="na__body-spin">
        <!-- ============ 第 1 步 ============ -->
        <div v-if="step === 1" class="na__body st-m-stack">
          <div class="na__form">
            <a-alert v-if="!isEdit && trial" type="info" class="na__mb">
              {{ trial.model }} · 已保留 {{ trial.usage.calls }} 次调用的市场试算量，定价时可比较收入和在售报价。
            </a-alert>
            <a-alert v-else-if="!isEdit && route.query.trial" type="info" class="na__mb">
              本页无法恢复这组试算量，可在定价时重新填写。
            </a-alert>
            <!-- 上游中转平台有多个分组时走导入向导 -->
            <!-- 两条上架路写清区别，导入入口不再只是一行小字 -->
            <a-alert v-if="!isEdit" type="info" class="na__mb na__import-link">
              这里上架单个接口（一个接口地址加一个 Key）。上游是分了多个分组的中转站时，建议改用「导入上游平台」：一次导入多个分组，按上游倍率同步成本，可跟随上游成本自动改价。
              <template #action><a-button size="mini" @click="importPlatform">导入上游平台</a-button></template>
            </a-alert>
            <a-alert v-if="step1Locked" type="info" class="na__mb">该资产已有审核中或在售的挂牌，接入配置不在这里改：请到资产详情使用「更换 Key」「修改配置」。</a-alert>
            <a-form :model="form" layout="horizontal" :label-col-props="{ span: 4 }" :wrapper-col-props="{ span: 20 }" :disabled="frozen || step1Locked">
              <a-form-item label="接口地址" required :validate-status="urlError || fieldErrors.url ? 'error' : undefined" :help="urlError || fieldErrors.url || undefined">
                <a-input v-model="form.base_url" :placeholder="isEdit && savedUrlHost ? `当前：${savedUrlHost}（不改则留空）` : 'https://api.yunzhan.example/v1'" allow-clear />
                <template #extra>只支持 https。填你自己的中转站地址或模型厂商的官方地址都可以。</template>
              </a-form-item>
              <a-form-item label="API Key" required :validate-status="fieldErrors.key ? 'error' : undefined" :help="fieldErrors.key || undefined">
                <div v-if="keyMasked && !changingKey" class="na__saved-key">
                  已保存 <span class="st-num">{{ keyMasked }}</span>
                  <a-link @click="changingKey = true">更换</a-link>
                </div>
                <a-input-password v-else v-model="form.api_key" placeholder="上游接口的 API Key" allow-clear autocomplete="new-password" />
              </a-form-item>
              <a-form-item label="上游协议">
                <a-radio-group v-model="form.protocol" :disabled="protocolLocked">
                  <a-radio value="openai">OpenAI 兼容</a-radio>
                  <a-radio value="anthropic">Anthropic 原生</a-radio>
                </a-radio-group>
                <template #extra>
                  <span v-if="protocolLocked">已识别为厂商官方地址，协议已自动选择。</span>
                  <span v-else>中转网关通常选择「OpenAI 兼容」。Anthropic 原生协议仅支持 Claude 系列模型。</span>
                </template>
              </a-form-item>
              <!-- 出站代理（可选） -->
              <a-form-item v-if="savedProxy && !proxyEditing" label="出站代理">
                <div class="na__saved-key">
                  已配置 <span class="st-num">{{ proxyText(savedProxy) }}</span>
                  <a-link @click="editProxy">更换</a-link>
                  <a-link @click="dropProxy">不再使用</a-link>
                </div>
                <template #extra>检测、验真和买家调用都经这个代理访问上游。更换需要重新填写账号密码。</template>
              </a-form-item>
              <ProxyFields v-else :model-value="proxyForm" @update:model-value="Object.assign(proxyForm, $event)" :none-label="savedProxy ? '不再使用' : '不使用'">
                <template #extra>
                  可选。直挂官方 Key、或上游只允许境外 / 指定 IP 访问时，填你自己的代理；不填则经平台出口访问上游。
                  <a-link v-if="savedProxy" @click="cancelProxyEdit">取消更换</a-link>
                </template>
              </ProxyFields>
              <a-form-item v-if="fieldErrors.proxy" label=" "><span class="na__field-err">{{ fieldErrors.proxy }}</span></a-form-item>
              <a-form-item label=" ">
                <a-tooltip :content="detectBlock" :disabled="!detectBlock">
                  <a-button v-if="task" :loading="probing" :disabled="!canSell || frozen || step1Locked" @click="detect">重新检测</a-button>
                </a-tooltip>
                <span v-if="detectBlock" class="na__muted na__ml">{{ detectBlock }}</span>
                <span v-else-if="probeStale" class="na__warn na__ml">地址、协议或出站代理改了，请重新检测</span>
              </a-form-item>
            </a-form>

            <a-alert v-if="fieldErrors.other" type="error" class="na__mb">{{ fieldErrors.other }}</a-alert>

            <div v-if="probing || task" class="na__result">
              <div class="na__result-title">检测结果</div>
              <div v-if="probing && !probeDone" class="na__muted"><icon-loading /> 正在做地址安全检查、连通测试并拉取模型列表…</div>
              <template v-if="result">
                <div class="na__res-row">
                  <icon-check-circle-fill v-if="result.address === 'pass'" class="c-ok" /><icon-close-circle-fill v-else class="c-bad" />
                  <span class="na__res-k">地址安全</span>
                  <span>{{ result.address === 'pass' ? '通过' : result.error_message || '未通过' }}</span>
                </div>
                <div v-if="result.address === 'pass'" class="na__res-row">
                  <icon-check-circle-fill v-if="result.connectivity === 'pass'" class="c-ok" /><icon-close-circle-fill v-else class="c-bad" />
                  <span class="na__res-k">连通</span>
                  <span>{{ result.connectivity === 'pass' ? `通过，${(result.latency_ms / 1000).toFixed(2)}s` : result.error_message || '未通过' }}</span>
                </div>
                <div v-if="savedProxy && result.address === 'pass'" class="na__res-row">
                  <icon-check-circle-fill v-if="result.connectivity === 'pass'" class="c-ok" />
                  <icon-close-circle-fill v-else-if="result.error_category === 'proxy_failed'" class="c-bad" />
                  <span v-else class="na__res-ico" />
                  <span class="na__res-k">出站代理</span>
                  <span>
                    经 <span class="st-num">{{ proxyText(savedProxy) }}</span>
                    {{ result.connectivity === 'pass' ? '连通' : result.error_category === 'proxy_failed' ? '连接失败，请检查代理地址、端口和账号' : '' }}
                  </span>
                </div>
                <div v-if="result.connectivity === 'pass'" class="na__res-row">
                  <icon-check-circle-fill v-if="result.models_listed" class="c-ok" /><icon-exclamation-circle-fill v-else class="c-warn" />
                  <span class="na__res-k">模型列表</span>
                  <span v-if="result.models_listed">拉取到 {{ result.model_count }} 个模型，其中 {{ result.matched_count }} 个能对应到平台模型目录</span>
                  <span v-else>没有拉到模型列表，请在下一步手动填写上游模型名</span>
                </div>
                <div class="na__res-row">
                  <span class="na__res-ico" />
                  <span class="na__res-k">来源标签</span>
                  <SourceTag :source="sourceTag" />
                  <span class="na__muted">{{ sourceTag === 'official' ? `厂商官方地址${endpointVendor ? '：' + endpointVendor : ''}` : '非厂商官方地址' }}</span>
                </div>
                <div v-if="result.anthropic_native && form.protocol === 'openai' && hasClaude" class="na__tip">
                  该地址同时支持 Anthropic 原生接口，建议另建一个 Anthropic 原生协议的资产以销售 Claude 模型。
                </div>
              </template>
            </div>

            <a-collapse v-model:active-key="moreOpen" :bordered="false" class="na__more">
              <a-collapse-item key="more" header="更多设置">
                <a-form :model="form" layout="inline" :disabled="frozen">
                  <a-form-item label="资产名称"><a-input v-model="form.name" placeholder="我的接口 N（仅自己可见）" :max-length="40" style="width: 200px" /></a-form-item>
                  <a-form-item label="首字超时" tooltip="开始返回内容前的最长等待时间"><a-input-number v-model="form.stream_timeout_sec" :min="1" :max="600" style="width: 110px"><template #suffix>s</template></a-input-number></a-form-item>
                  <a-form-item label="总超时"><a-input-number v-model="form.timeout_sec" :min="1" :max="600" style="width: 110px"><template #suffix>s</template></a-input-number></a-form-item>
                </a-form>
              </a-collapse-item>
            </a-collapse>
          </div>
          <aside class="na__side">
            <h4>说明</h4>
            <ul>
              <li>Key 加密存储，保存后任何人（包括平台客服和运营）都无法在界面上查看明文。</li>
              <li>买家的请求会由平台转发到这个地址。</li>
              <li>平台不过问你的上游货源构成，但你需要在卖家协议里对货源的合法性和真实性负责。</li>
              <li>建议为平台单独建一个 Key，并在自己的网关上设好限额。</li>
              <li>
                出站代理（可选）：上游仅对境外或指定 IP 开放时使用，上游看到的是你的代理 IP。
              </li>
              <li>代理账号密码加密存储。上架后可在资产详情「修改配置」中更换，更换需重新快速验真。</li>
            </ul>
          </aside>
        </div>

        <!-- ============ 第 2 步 ============ -->
        <div v-else-if="step === 2" class="na__body na__pricing st-m-stack">
          <div class="na__form na__form--wide">
            <a-alert v-if="opportunityMissing" class="na__mb" type="warning">未找到可编辑的目标模型，已取消预选。请核对最新检测结果和挂牌状态。</a-alert>
            <div class="na__bar">
              <span class="na__unit">选择要卖的模型（单位：¥ / 百万 token，最多 4 位小数）</span>
              <a-space wrap>
                <!-- 主按钮改为按平台指导价（近 7 天成交均价），不引导压价；按最低价填入保留为次按钮 -->
                <a-button size="small" type="primary" @click="fill('guide')">按平台指导价填入</a-button>
                <a-button size="small" @click="fill('market')">按本站当前最低价填入</a-button>
                <span class="na__pct">
                  <a-button size="small" @click="fill('pct')">按参考价的</a-button>
                  <a-input-number v-model="pct" size="small" :min="1" :max="100" style="width: 76px"><template #suffix>%</template></a-input-number>
                  <span class="na__muted">填入</span>
                </span>
              </a-space>
              <span class="na__count">已选 {{ editableChecked.length }} 个</span>
            </div>

            <table class="na__table na__quotes">
              <thead>
                <tr>
                  <th style="width: 32px"><a-checkbox :model-value="allChecked" :indeterminate="someChecked" aria-label="全选" @change="toggleAll" /><span class="na__select-all">全选模型</span></th>
                  <th style="min-width: 140px">上游模型名</th>
                  <th style="width: 180px">平台模型</th>
                  <th style="width: 110px">输入价</th>
                  <th style="width: 150px">输出价 <span class="na__muted">（悬停 <icon-info-circle /> 看官方参考价与限价）</span></th>
                  <th style="width: 28px" />
                </tr>
              </thead>
              <tbody>
                <template v-for="r in rows" :key="r.key">
                  <tr :class="{ 'is-locked': r.locked, 'is-off': !r.checked && !r.locked }">
                    <td>
                      <a-checkbox v-if="!r.locked" v-model="r.checked" :aria-label="'选择 ' + (r.model_code || r.upstream_model)" :disabled="!!blockReason(r) && !r.checked" />
                    </td>
                    <td data-label="上游模型名">
                      <a-input v-if="r.manual || !r.upstream_model || r.status === 'draft' || r.status === 'rejected'" v-model="r.upstream_model" size="small" placeholder="上游接口上的模型名" :disabled="r.locked" @blur="onUpstreamBlur(r)" />
                      <span v-else class="st-num">{{ r.upstream_model }}</span>
                      <div v-if="r.status" class="na__row-status">
                        <StatusTag kind="listing" :value="up(r.status)" :need-more="r.needMore" />
                        <span v-if="r.locked" class="na__muted">{{ r.status === 'listed' || r.status === 'paused' ? '改价、改配置请到资产详情' : '审核中，不随本次提交' }}</span>
                      </div>
                    </td>
                    <td data-label="平台模型">
                      <a-select
                        :model-value="r.model_code || undefined"
                        size="small"
                        allow-search
                        :allow-create="canCreate(r)"
                        allow-clear
                        placeholder="选择或输入"
                        :options="modelOptions"
                        :trigger-props="{ autoFitPopupMinWidth: true, contentStyle: { minWidth: '300px' } }"
                        :disabled="r.locked || (!!r.listingId && r.status !== 'draft')"
                        @search="(q) => (modelSearch[r.key] = String(q ?? ''))"
                        @change="(v) => onModelChange(r, v)"
                      />
                      <div v-if="r.model_code && embedRow(r)" class="na__muted">
                        <a-tag size="small" :color="kindTagColor(modelKinds[r.model_code])">{{ kindLabel(modelKinds[r.model_code]) }}</a-tag>
                        {{ kindBillingNote(modelKinds[r.model_code]) }}
                      </div>
                      <div v-if="r.model_code && r.matchedBy === 'normalized' && !r.locked" class="na__muted">已按名称对应到平台统一名，请核对</div>
                      <div v-if="!r.model_code && !r.locked && r.suggestions?.length" class="na__muted">
                        可能是：<a-link v-for="s in r.suggestions" :key="s.model_code" class="na__mini-link" @click="pickSuggestion(r, s.model_code)">{{ s.display_name || s.model_code }}</a-link>
                      </div>
                      <div v-if="!r.model_code && !r.locked" class="na__muted">
                        目录里没有？<a-link class="na__mini-link" :disabled="!r.upstream_model.trim()" @click="askCatalog(r)">申请加入目录</a-link>
                      </div>
                    </td>
                    <td data-label="输入价">
                      <a-input v-model="r.in" size="small" aria-label="输入价" placeholder="0.00" :disabled="r.locked" :error="r.checked && !!rowCheck(r).error" @input="r.prefilled = undefined" />
                    </td>
                    <td data-label="输出价">
                      <div class="na__price-cell">
                        <span v-if="embedRow(r)" class="na__muted">不计费</span>
                        <a-input v-else v-model="r.out" size="small" aria-label="输出价" placeholder="0.00" :disabled="r.locked" :error="r.checked && !!rowCheck(r).error" @input="r.prefilled = undefined" />
                        <a-tooltip v-if="hintOf(r.model_code)" position="left">
                          <template #content>
                            <div>在售最低（输入 / 输出）：<template v-if="hintOf(r.model_code)!.market_min">{{ mpmToYuan(hintOf(r.model_code)!.market_min!.price_in_micros_per_m) }} / {{ mpmToYuan(hintOf(r.model_code)!.market_min!.price_out_micros_per_m) }}</template><template v-else>暂无</template></div>
                            <div>平台指导价：<template v-if="hintOf(r.model_code)!.guide">{{ mpmToYuan(hintOf(r.model_code)!.guide!.price_in_micros_per_m) }} / {{ mpmToYuan(hintOf(r.model_code)!.guide!.price_out_micros_per_m) }}</template><template v-else>暂无</template></div>
                            <div>官方参考价：{{ mpmToYuan(hintOf(r.model_code)!.ref.price_in_micros_per_m) }} / {{ mpmToYuan(hintOf(r.model_code)!.ref.price_out_micros_per_m) }}</div>
                            <div>
                              限价区间：输入 {{ mpmToYuan(hintOf(r.model_code)!.floor.price_in_micros_per_m) }}–{{ mpmToYuan(hintOf(r.model_code)!.cap.price_in_micros_per_m) }}，输出
                              {{ mpmToYuan(hintOf(r.model_code)!.floor.price_out_micros_per_m) }}–{{ mpmToYuan(hintOf(r.model_code)!.cap.price_out_micros_per_m) }}
                            </div>
                          </template>
                          <icon-info-circle class="na__ref-icon" />
                        </a-tooltip>
                      </div>
                      <!-- 指导价与在售最低价直接显示在输入框下方（输入 / 输出），不用悬停 -->
                      <div v-if="!r.locked && hintOf(r.model_code)" class="na__muted na__ref-line">
                        指导价 {{ pairText(hintOf(r.model_code)!.guide) }} · 在售最低 {{ pairText(hintOf(r.model_code)!.market_min) }}
                      </div>
                      <div v-if="r.prefilled" class="na__muted">{{ r.prefilled === 'guide' ? '已按平台指导价预填' : '暂无指导价，按官方参考价 8 折预填' }}</div>
                      <div v-else-if="hints[r.model_code] === 'loading'" class="na__muted">加载定价提示…</div>
                    </td>
                    <td><a-button v-if="r.manual" type="text" size="mini" @click="removeRow(r)"><icon-delete /></a-button></td>
                  </tr>
                  <tr v-if="!r.locked && (blockReason(r) || (r.checked && (firstListing(r) || rowErrors(r).length || rowCheck(r).warn || rowCheck(r).lowest)))" class="na__msg-row">
                    <td />
                    <td colspan="5">
                      <span v-if="blockReason(r)" class="na__muted">{{ blockReason(r) }}</span>
                      <template v-if="blockReason(r) && hints[r.model_code] === 'missing'">
                        <a-link v-if="!requested[(r.upstream_model || r.model_code).trim()]" class="na__mini-link" @click="askCatalog(r)">申请加入目录</a-link>
                        <span v-else class="na__ok">已申请，有结果会站内信通知你</span>
                      </template>
                      <a-link v-else-if="blockReason(r) && typeof hints[r.model_code] === 'object'" class="na__mini-link" @click="openContact({ topic: 'catalog', objectRef: r.model_code })">联系平台</a-link>
                      <template v-else>
                        <span v-if="firstListing(r)" class="na__muted">该模型首次上架：验真时会采集验真基线，结果转人工审核，审核时间较长</span>
                        <span v-for="e in rowErrors(r)" :key="e" class="na__err">{{ e }}</span>
                        <span v-if="!rowErrors(r).length && rowCheck(r).warn" class="na__warn">{{ rowCheck(r).warn }}</span>
                        <span v-if="!rowErrors(r).length && rowCheck(r).lowest" class="na__ok">将成为最低价</span>
                      </template>
                    </td>
                  </tr>
                </template>
              </tbody>
            </table>
            <a-button type="text" size="small" class="na__add" @click="addRow"><icon-plus /> 手动添加一行</a-button>

            <a-collapse v-model:active-key="advOpen" :bordered="false" class="na__more">
              <a-collapse-item key="adv" header="高级设置">
                <template #extra><span class="na__muted">缓存价、限速、附加提示词、展示说明</span></template>
                <table v-if="editableChecked.length" class="na__table na__table--adv">
                  <thead>
                    <tr>
                      <th>模型</th>
                      <th style="width: 110px">缓存读取价</th>
                      <th style="width: 110px">缓存写入价</th>
                      <th style="width: 100px">不支持缓存</th>
                      <th style="width: 110px"><a-tooltip content="每分钟最多请求数（RPM）">每分钟请求数</a-tooltip></th>
                      <th style="width: 130px"><a-tooltip content="每分钟最多 token 数（TPM）">每分钟 token 数</a-tooltip></th>
                    </tr>
                  </thead>
                  <tbody>
                    <tr v-for="r in editableChecked" :key="r.key">
                      <td>{{ r.model_code || r.upstream_model }}</td>
                      <td><a-input v-model="r.cr" size="small" :disabled="r.noCache" placeholder="同输入价" /></td>
                      <td><a-input v-model="r.cw" size="small" :disabled="r.noCache" placeholder="同输入价" /></td>
                      <td><a-checkbox v-model="r.noCache" /></td>
                      <td><a-input-number v-model="r.rpm" size="small" :min="1" :max="1000000" /></td>
                      <td><a-input-number v-model="r.tpm" size="small" :min="1" :max="1000000000" :step="10000" /></td>
                    </tr>
                  </tbody>
                </table>
                <p class="na__muted">缓存价不填时等于输入价；勾「不支持缓存」时报价表上缓存两列显示「—」。每分钟请求数（RPM）、每分钟 token 数（TPM）按你上游的能力填，平台按声明值限流（建议初始值每分钟 60 次、200,000 token）。</p>
<div v-if="editableChecked.length" class="na__overhead na__overhead--inner">
              <div class="na__overhead-title">上游自带提示词（附加提示词）由谁承担（默认纯净计费）</div>
              <p class="na__muted">
                部分上游会在每次请求中注入固定提示词，导致输入 token 多于买家实际发送量。附加量由平台验真实测，无需填写，上架后定期复测。
              </p>
              <table class="na__table na__table--adv">
                <thead>
                  <tr>
                    <th>模型</th>
                    <th>承担方式</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="r in editableChecked" :key="r.key">
                    <td>{{ r.model_code || r.upstream_model }}</td>
                    <td>
                      <a-radio-group v-model="r.bearer" size="small">
                        <a-radio value="seller">纯净计费（推荐，平台扣除附加提示词）</a-radio>
                        <a-radio value="buyer">附加提示词由买家承担</a-radio>
                      </a-radio-group>
                      <div v-if="r.bearer === 'buyer'" class="na__warn na__overhead-help">{{ OVERHEAD_BEARER_HELP.buyer }}实测为 0 时按纯净计费上架。</div>
                    </td>
                  </tr>
                </tbody>
              </table>
              <p class="na__muted">{{ OVERHEAD_BEARER_HELP.seller }}</p>
            </div>
                <a-form-item label="对买家展示的一句话说明" :validate-status="noteError ? 'error' : undefined" :help="noteError || '不能包含手机号、邮箱、微信号、网址'" class="na__note">
                  <a-input v-model="displayNote" :max-length="200" placeholder="例如：稳定低延迟，支持流式输出" />
                </a-form-item>
              </a-collapse-item>
            </a-collapse>

            <div v-if="editableChecked.length" class="na__overhead">
              <div class="na__overhead-title">
                能力声明（选填）
                <a-link v-if="!capsOpen" size="small" @click="capsOpen = true">{{ capsFilled ? '已声明，查看或修改' : '填写' }}</a-link>
                <a-link v-else size="small" @click="capsOpen = false">收起</a-link>
              </div>
              <p v-if="!capsOpen" class="na__muted">是否支持工具调用、图片输入、JSON 模式，以及上下文长度、最大输出、目标首字延迟。不填不影响上架，平台验真时也会实测。</p>
              <template v-if="capsOpen">
                <p class="na__muted">{{ CAPS_HELP }}</p>
                <div v-for="r in editableChecked" :key="'caps' + r.key" class="na__policy">
                  <div class="na__policy-head"><span class="st-num">{{ r.model_code || r.upstream_model || '新行' }}</span></div>
                  <CapsFields v-model="r.caps" :embed="embedRow(r)" />
                </div>
              </template>
            </div>

            <div v-if="editableChecked.length" class="na__overhead">
              <div class="na__overhead-title">
                数据政策（选填）
                <a-link v-if="!policyOpen" size="small" @click="policyOpen = true">{{ policyFilled ? '已填写，查看或修改' : '填写' }}</a-link>
                <a-link v-else size="small" @click="policyOpen = false">收起</a-link>
              </div>
              <p v-if="!policyOpen" class="na__muted">是否留存、是否用于训练、存储地域等，不填买家看到的是「未声明」，不影响上架。</p>
              <template v-if="policyOpen">
              <p class="na__muted">{{ DATA_POLICY_HELP }}</p>
              <div class="na__policy">
                <div class="na__policy-head"><b>全部模型</b><span class="na__muted">（下面没有单独设置的模型都用这一组）</span></div>
                <DataPolicyFields v-model="globalPolicy" />
              </div>
              <div v-for="r in editableChecked" :key="r.key" class="na__policy">
                <div class="na__policy-head">
                  <span class="st-num">{{ r.model_code || r.upstream_model || '新行' }}</span>
                  <a-checkbox :model-value="r.policyOwn" @change="(v) => toggleOwnPolicy(r, !!v)">单独设置</a-checkbox>
                </div>
                <DataPolicyFields v-if="r.policyOwn" v-model="r.policy" />
              </div>
              </template>
            </div>

            <ListingEstimate :offers="estimatedOffers" />

            <div class="na__warranty na__muted">
              点「提交验真」即按你开通卖出时签署的《卖家服务协议》{{ elig?.agreement_version ?? '' }}作出保证：{{ WARRANTY_TEXT }}
            </div>
            <div v-if="lockedRows.length" class="na__muted">另有 {{ lockedRows.length }} 个审核中或在售的挂牌不随本次提交。</div>
          </div>
          <aside class="na__side">
            <h4>定价与流量规则</h4>
            <!-- 侧栏只留定价与通过验真最相关的两句（含智能路由与限价下限两条），其余原有规则收进「详细规则」并给出计费细则入口，一条不删 -->
            <p class="na__side-lead">
              <Term k="智能路由" />综合价格、成功率、速度选卖家，价格不是唯一因素；低于限价下限的价格也可提交，但须经人工审核。挂牌须通过<Term k="验真" audience="seller" />，上架后平台持续<Term k="抽检" audience="seller" />并做<Term k="计量" />核对，异常的挂牌会降权或暂停。
            </p>
            <a-collapse :bordered="false" class="na__side-more">
              <a-collapse-item key="rules" header="详细规则">
                <ul>
                  <li>平台会持续抽查你卖的是不是所声明的模型、用量是否算得准；出问题的挂牌会降权或暂停。</li>
                  <li>价格低于限价下限也能提交，但要人工审核。</li>
                  <li>平台核对上游上报用量，偏差超出容差时按平台计量计费，偏差过高的挂牌将降权或暂停。</li>
                  <li>模型一致性存疑时挂牌会被暂停并人工复核。</li>
                  <li>计量核对会先扣除平台实测的附加提示词；「附加提示词由买家承担」的挂牌比价时按单价加每次固定成本折算，且默认不参与智能路由。</li>
                  <li>低于限价下限的挂牌上架后进入低价观察期，抽检更密。</li>
                </ul>
              </a-collapse-item>
            </a-collapse>
            <router-link to="/help/billing" target="_blank" class="na__side-link">计费细则 ›</router-link>
          </aside>
        </div>

        <!-- ============ 第 3 步 ============ -->
        <div v-else class="na__body na__body--col">
          <a-alert type="info" class="na__mb">
            验真与抽检请求经你的上游发出，上游费用由你承担，不向买家收费。单次验真 token 上限 {{ formatNumber(progress?.token_budget ?? null) }}。你可以离开本页，验真完成后会发站内信。
          </a-alert>
          <div v-if="!cards.length" class="na__muted"><icon-loading /> 正在读取验真进度…</div>
          <div v-for="c in cards" :key="c.listing_id" class="na__vcard">
            <div class="na__vcard-head">
              <span class="na__vcard-title">验真进度 · {{ c.model_code }}</span>
              <StatusTag kind="listing" :value="up(c.status)" />
              <router-link :to="{ path: `/sell/assets/${assetId}`, query: { listing_id: c.listing_id } }">查看此挂牌</router-link>
            </div>
            <template v-if="c.report">
              <div class="na__progress">
                <span class="na__muted">整体进度</span>
                <a-progress :percent="c.report.progress.total ? c.report.progress.done / c.report.progress.total : 0" :show-text="false" style="flex: 1" />
                <span class="st-num">{{ c.report.progress.done }} / {{ c.report.progress.total }}</span>
                <span class="na__muted">{{ c.report.state === 'running' && c.report.progress.total && c.report.progress.done >= c.report.progress.total ? '正在汇总结论' : c.report.conclusion }}</span>
              </div>
              <ReportGroups :groups="c.report.groups" />
            </template>
            <div v-else class="na__muted">排队中…</div>
            <a-alert v-if="outcome(c)" :type="(outcome(c)!.kind as 'success' | 'warning' | 'error' | 'info')" class="na__outcome">
              {{ outcome(c)!.text }}
              <template #action>
                <a-button v-if="outcome(c)!.kind === 'warning'" size="mini" @click="Object.assign(statement, { visible: true, target: { id: c.listing_id, model_code: c.model_code } })">提交说明材料</a-button>
                <a-button v-if="outcome(c)!.kind === 'error'" size="mini" type="primary" @click="backToEdit">返回修改</a-button>
                <a-button v-if="outcome(c)!.reviewLink" size="mini" @click="router.push(outcome(c)!.reviewLink!)">申请人工复核</a-button>
              </template>
            </a-alert>
          </div>
          <div class="na__done-bar">
            <a-button type="primary" @click="router.push({ path: `/sell/assets/${assetId}`, query: { listing_id: submittedIds.length === 1 ? submittedIds[0] : undefined } })">查看该资产的挂牌</a-button>
            <a-button @click="continueNew">继续上架</a-button>
            <span v-if="!allDone && cards.length" class="na__muted"><icon-loading /> 验真进行中</span>
          </div>
        </div>
      </a-spin>

      <!-- 底部按钮 -->
      <div v-if="step < 3" class="na__foot">
        <a-button v-if="step === 2 && !step1Locked" @click="step = 1">上一步</a-button>
        <a-button v-if="step === 1" type="primary" :loading="probing" :disabled="needDetect ? !canDetectNext : !canNext1" @click="detectAndNext">{{ needDetect ? '检测并下一步' : '下一步' }}</a-button>
        <a-tooltip v-else :content="submitBlock" :disabled="!submitBlock">
          <a-button type="primary" :loading="saving" :disabled="!canSell || frozen" @click="confirmSubmit">提交验真</a-button>
        </a-tooltip>
      </div>
    </div>

    <!-- 卖家协议签署框 -->
    <a-modal v-model:visible="signVisible" title="签署《卖家服务协议》" ok-text="同意并签署" :ok-loading="signing" :on-before-ok="doSign" :mask-closable="false">
      <p>你已完成实名认证。签署《卖家服务协议》（{{ elig?.agreement_version }}）后即开通卖出能力，可以检测接口并提交上架。</p>
      <p class="na__muted">
        协议约定：平台不过问你的上游货源构成，你对所提供接口的货源合法性和模型真实性负责；买家支付的就是你的挂牌价，平台从卖出收入中按费率收取平台服务费。
        <a-link v-if="elig?.agreement_id" :href="`/api/agreements/${elig.agreement_id}/content`" target="_blank">查看协议全文</a-link>
      </p>
      <AgreementSummary kind="seller" />
    </a-modal>

    <StatementModal v-model:visible="statement.visible" :listing="statement.target" />
  </div>
</template>

<style scoped>
.na__guide { padding: 20px 24px; border-left: 3px solid var(--st-warning); }
.na__guide-title { font-size: 15px; font-weight: 600; margin-bottom: 6px; }
.na__guide p { color: var(--st-text-2); font-size: 13px; margin: 0 0 12px; }
.na__main { padding: 20px 24px; }
.na__import-link { font-size: 12px; }
.na__steps { max-width: 760px; margin: 0 auto 24px; }
.na__body-spin { display: block; width: 100%; }
.na__body { display: flex; gap: 24px; align-items: flex-start; }
.na__body--col { flex-direction: column; align-items: stretch; }
.na__form { width: 760px; max-width: 100%; flex: 0 1 760px; }
.na__pricing { flex-wrap: wrap; }
.na__form--wide { flex: 1 1 700px; width: auto; min-width: 0; container-type: inline-size; }
.na__pricing .na__side { flex-grow: 1; }
.na__side { width: 300px; flex: 0 0 300px; background: var(--st-bg-page); border-radius: 6px; padding: 14px 16px; font-size: 12px; color: var(--st-text-2); }
.na__side h4 { margin: 0 0 8px; font-size: 13px; color: var(--st-text-1); }
.na__side ul { margin: 0; padding-left: 16px; line-height: 1.8; }
.na__side-lead { margin: 0; line-height: 1.8; }
.na__side-link { display: inline-block; margin-top: 4px; font-size: 12px; }
.na__side-more { margin-top: 8px; background: transparent; }
.na__side-more :deep(.arco-collapse-item-header) { padding-left: 0; font-size: 12px; background: transparent; }
.na__side-more :deep(.arco-collapse-item-content) { padding: 0; background: transparent; }
.na__field-err { color: rgb(var(--danger-6)); font-size: 12px; }
.na__mb { margin-bottom: 12px; }
.na__ml { margin-left: 10px; }
.na__muted { color: var(--st-text-3); font-size: 12px; }
.na__warn { color: var(--st-warning); font-size: 12px; margin-right: 8px; }
.na__err { color: var(--st-danger); font-size: 12px; margin-right: 10px; }
.na__ok { color: var(--st-success); font-size: 12px; }
.na__saved-key { display: flex; gap: 10px; align-items: center; }
.na__result { border: 1px solid var(--st-table-line); border-radius: 6px; padding: 12px 16px; margin: 4px 0 12px; }
.na__result-title { font-weight: 600; margin-bottom: 8px; }
.na__res-row { display: flex; align-items: center; gap: 8px; padding: 3px 0; font-size: 13px; }
.na__res-k { width: 70px; color: var(--st-text-2); }
.na__res-ico { width: 14px; }
.na__tip { margin-top: 8px; font-size: 12px; color: var(--st-primary-active); background: var(--st-primary-light); padding: 6px 10px; border-radius: 4px; }
.na__more { margin-top: 8px; }
.na__bar { display: flex; align-items: center; gap: 12px; flex-wrap: wrap; margin-bottom: 10px; }
.na__unit { font-weight: 600; }
.na__pct { display: inline-flex; align-items: center; gap: 4px; }
.na__count { margin-left: auto; color: var(--st-text-2); }
.na__table { width: 100%; border-collapse: collapse; font-size: 12px; }
.na__table th { white-space: nowrap; text-align: left; font-weight: normal; color: var(--st-text-3); padding: 6px 6px; border-bottom: 1px solid var(--st-table-line); background: var(--st-bg-page); }
.na__table td { padding: 6px 6px; border-bottom: 1px solid var(--st-table-line); vertical-align: top; }
.na__table tr.is-off td { color: var(--st-text-3); }
.na__table tr.is-locked td { background: var(--st-bg-page); }
.na__msg-row td { border-bottom: 1px solid var(--st-table-line); padding-top: 0; }
.na__table tr:has(+ .na__msg-row) td { border-bottom: 0; }
.na__row-status { margin-top: 4px; display: flex; gap: 6px; align-items: center; flex-wrap: wrap; }
.na__ref :deep(.st-unit-price) { color: var(--st-text-3); }
/* 参考价三列：输入、输出上下两行，给上游模型名和价格输入框留出宽度 */
.na__pair { display: inline-flex; flex-direction: column; line-height: 18px; }
.na__add { margin-top: 6px; }
.na__table--adv td { vertical-align: middle; }
.na__note { margin-top: 10px; }
.na__overhead { margin-top: 14px; padding: 12px 14px; border: 1px solid var(--st-table-line); border-radius: 6px; }
.na__overhead-title { font-weight: 600; font-size: 13px; margin-bottom: 4px; }
.na__overhead p { margin: 0 0 8px; }
.na__overhead p:last-child { margin: 8px 0 0; }
.na__overhead-help { display: block; margin-top: 4px; }
.na__policy { padding: 8px 0; border-top: 1px dashed var(--st-table-line); }
.na__price-cell { display: flex; align-items: center; gap: 6px; }
.na__ref-icon { color: var(--st-text-3); cursor: help; flex: none; }
.na__ref-line { white-space: nowrap; }
.na__mini-link { font-size: 12px; padding: 0 2px; }
.na__overhead--inner { margin: 12px 0; }
.na__policy-head { display: flex; align-items: center; gap: 12px; margin-bottom: 6px; font-size: 13px; }
.na__policy-copy { font-size: 12px; }
.na__warranty { margin-top: 14px; padding: 12px 14px; border: 1px solid var(--st-border-input); border-radius: 6px; }
.na__foot { display: flex; justify-content: flex-end; gap: 8px; border-top: 1px solid var(--st-table-line); padding-top: 16px; margin-top: 20px; }
.na__vcard { border: 1px solid var(--st-table-line); border-radius: 8px; padding: 14px 16px; margin-bottom: 12px; }
.na__vcard-head { display: flex; flex-wrap: wrap; gap: 6px; justify-content: space-between; align-items: center; margin-bottom: 10px; }
.na__vcard-title { font-weight: 600; }
.na__progress { display: flex; align-items: center; gap: 10px; margin-bottom: 8px; }
.na__outcome { margin-top: 10px; }
.na__done-bar { display: flex; flex-wrap: wrap; gap: 10px; align-items: center; margin-top: 8px; }
.na__select-all { display: none; }
@container (max-width: 690px) {
  .na__quotes, .na__quotes thead, .na__quotes tbody { display: block; }
  .na__quotes th:first-child { width: 100% !important; }
  .na__quotes th:not(:first-child), .na__quotes .na__msg-row td:first-child { display: none; }
  .na__select-all { display: inline; margin-left: 6px; }
  .na__quotes tr { display: grid; grid-template-columns: 28px minmax(0, 1fr) minmax(0, 1fr) 30px; border-bottom: 1px solid var(--st-table-line); }
  .na__quotes td { border: 0; min-width: 0; overflow-wrap: anywhere; }
  .na__quotes td[data-label]::before { content: attr(data-label); display: block; color: var(--st-text-3); margin-bottom: 4px; }
  .na__quotes th:first-child, .na__quotes .na__msg-row td { grid-column: 1 / -1; }
  .na__quotes tr:not(.na__msg-row) td:nth-child(2) { grid-column: 2 / 4; }
  .na__quotes td:nth-child(3) { grid-column: 1 / -1; }
  .na__quotes td:nth-child(4) { grid-column: 1 / 3; }
  .na__quotes td:nth-child(5) { grid-column: 3 / -1; }
  .na__quotes td:nth-child(6) { grid-area: 1 / 4; }
  .na__quotes .na__ref-line { white-space: normal; }
  .na__table--adv { display: block; overflow-x: auto; max-width: 100%; }
}
.c-ok { color: var(--st-success); }
.c-bad { color: var(--st-danger); }
.c-warn { color: var(--st-warning); }
</style>

<style>
.na-confirm .arco-modal-body { white-space: pre-line; }
</style>
