<script setup lang="ts">
/**
 * 快速开始（/start；4.6、草图 5.4）。注册成功后一律先进这里，老用户可从总览卡片进来。
 * 一屏四块：① 你的 API Key ② 测试调用（余额、选模型、通道状态；提到第 2 步）③ 接入你的工具（地址、模型名、示例）④ 隐私提示条 + 只用官方直连（这把 Key）+ 居间说明。
 *
 * Key 的三种状态：
 * - 有明文：刚建或刚重置（明文只放内存 store，不进地址栏和本地存储）；
 * - 有 Key 没明文（刷新了页面、以后从总览进来、幂等重放）：显示脱敏值 +「重置并查看」，示例里 Key 用占位；
 * - 没 Key（注册时没勾「我已知悉」、要求实名、建 Key 失败）：页面上勾披露后一键创建，注册本身不受影响。
 * 加载时：没有 Key 且注册页刚交来「勾了我已知悉」（内存 store 的 pending，取一次即清；不认地址参数，审查修正）
 * → 调一键建 Key（带 disclosure_ack、official_only，幂等键）。注册时勾的「只用官方直连」在本页手动建 Key、去实名回来再建时同样带上。
 * 调用通道状态用 session.refreshAccount 轮询（不能用 reload：reload 会把登录态置为未知，整个布局每 10 秒闪成游客样式）。
 * 「试调」要「充值余额 > 0，或体验额度 > 0 且所选是自营模型」且通道就绪才亮（Start/helpers.ts）。
 * 没有明文时「测试调用」按 Key ID 由平台代为试调，不必为了测试去重置 Key。
 * 开了「只用官方直连」而所选模型没有官方直连挂牌时，把它列为不能试调的原因，并给「改为不限来源」（Key 级）或路由配置链接（账户级）；
 * 全站没有官方直连挂牌时，「仅使用官方直连挂牌」开关置灰并注明（已开着的仍可关）。
 */
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import Term from '@/components/Term.vue'
import { useRoute, useRouter } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import { IconCopy } from '@arco-design/web-vue/es/icon'
import { getTrialCredit } from '@/api/auth'
import {
  createQuickBuyKey,
  getKeyExamples,
  getRecommendedModel,
  QUICK_BUY_KEY_PLACEHOLDER,
  type KeyExamples,
  type QuickBuyExampleKey,
} from '@/api/console/hall'
import { listKeys, rotateKey, updateKey, type ApiKey } from '@/api/console/keys'
import { getRechargeLimits } from '@/api/console/wallet'
import { getTicker, type TickerRow } from '@/api/market'
import { isApiError } from '@/api/errors'
import CopyText from '@/components/CopyText.vue'
import CcSwitchImport from '@/components/CcSwitchImport.vue'
import KeyTryButton from '@/components/KeyTryButton.vue'
import { useFreshKeyStore } from '@/stores/freshKey'
import { useSessionStore } from '@/stores/session'
import { copyToClipboard } from '@/utils/clipboard'
import { formatMoney } from '@/utils/format'
import PrivacyBar from '@/views/public/Hall/PrivacyBar.vue'
import { usePrivacyNotice } from '@/views/public/Hall/shared'
import RechargeModal from './Wallet/RechargeModal.vue'
import { officialBlock, pickKey, tryBlockedReason } from './Start/helpers'
import { feedOfficialTicker, NO_OFFICIAL_TEXT, officialSwitchDisabled, useOfficialAvailability } from '@/composables/official'
import { exampleKeyOf, langFits, RESPONSES_NOTE, type ExampleLang } from '@/utils/apiExamples'
import { embedExampleKey, isEmbedLike, kindBillingNote, kindEndpoints } from '@/utils/model-kind'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()
const fresh = useFreshKeyStore()
const privacy = usePrivacyNotice()

const isNew = computed(() => route.query.new === '1')
/** 来源页（注册前在看的页面）：顶部给「回到 xx ›」 */
const from = computed(() => {
  const f = route.query.from
  return typeof f === 'string' && f.startsWith('/') && !f.startsWith('//') ? f : ''
})
const fromLabel = computed(() => {
  const m = /^\/hall\/([^/?#]+)/.exec(from.value)
  if (!m) return '上一页'
  try {
    return decodeURIComponent(m[1])
  } catch {
    return m[1]
  }
})

/* ------------------------------------------------------------ ① Key */

const loadingKey = ref(true)
const key = ref<ApiKey | null>(null)
const keyError = ref('')
const creating = ref(false)
const rotating = ref(false)
const ackChecked = ref(false)
/** 注册时勾了「只用官方直连挂牌」：建这把 Key 时带上（自动建、手动建、实名回来再建都算） */
const pendingOfficial = ref(false)
const needAck = computed(() => session.account?.disclosure_acked === false)
const secret = computed(() => fresh.of(key.value?.id))

async function loadKey() {
  const r = await listKeys({ page: 1, page_size: 50 }, { silent: true })
  key.value = pickKey(r.items ?? [])
}

async function createKey(opts: { ack: boolean; officialOnly?: boolean; auto?: boolean }) {
  if (creating.value) return
  creating.value = true
  keyError.value = ''
  try {
    const r = await createQuickBuyKey({ disclosure_ack: opts.ack || undefined, official_only: opts.officialOnly || undefined }, { silent: true })
    fresh.set(r.id, r.secret)
    if (session.account) session.account.disclosure_acked = true
    await loadKey()
    if (!opts.auto) Message.success('Key 已创建')
  } catch (e) {
    if (isApiError(e) && e.code === 'kyc_required') keyError.value = '创建 API Key 前请先完成实名认证。'
    else if (isApiError(e) && e.body?.next === 'disclosure_ack') keyError.value = '创建前请先勾选「我已知悉」中转隐私说明。'
    else keyError.value = isApiError(e) ? e.display : '创建失败，请稍后再试'
  } finally {
    creating.value = false
  }
}

function onCreateClick() {
  if (needAck.value && !ackChecked.value) {
    keyError.value = '创建前请先勾选「我已知悉」中转隐私说明。'
    return
  }
  void createKey({ ack: needAck.value, officialOnly: pendingOfficial.value })
}

function onRotate() {
  if (!key.value) return
  Modal.confirm({
    title: '重置并查看完整 Key',
    content: '重置后将生成新的 Key，原 Key 立即失效，请同步更新所有使用处。',
    okText: '重置',
    cancelText: '取消',
    onOk: async () => {
      if (!key.value) return
      rotating.value = true
      try {
        const r = await rotateKey(key.value.id, { silent: true })
        fresh.set(r.id, r.secret)
        await loadKey()
        Message.success('已重置，请现在保存新的 Key')
      } catch (e) {
        Message.error(isApiError(e) ? e.display : '重置失败，请稍后再试')
      } finally {
        rotating.value = false
      }
    },
  })
}

async function copySecret() {
  if (secret.value && (await copyToClipboard(secret.value))) Message.success('Key 已复制')
}

function goKyc() {
  if (pendingOfficial.value) fresh.setPending({ ack: false, officialOnly: true })
  void router.push({ path: '/account', query: { tab: 'kyc', redirect: route.fullPath } })
}

/* ------------------------------------------------------------ 余额、体验额度 */

const cash = computed(() => session.cashBalance ?? 0)
const gift = computed(() => session.giftBalance ?? 0)
/** 注册时发了体验额度：余额块里这部分叫「体验额度」，否则叫「赠送余额」 */
const hadTrial = computed(() => (session.account?.trial_credit_micros ?? 0) > 0)
/** 只有赠送余额（体验额度）可用：默认模型取自营、换模型下拉里自营模型带「可用体验额度」 */
const giftOnly = computed(() => cash.value <= 0 && gift.value > 0)
const trialSetting = ref(0)
const rechargeMin = ref(10_000_000)
const rechargeVisible = ref(false)
/** 测试调用成功过：在下面给出接下来能做的几件事 */
const tried = ref(false)

async function onPaid() {
  await session.refreshWallet()
  Message.success('充值已到账')
}

/* ------------------------------------------------------------ ② 接入 */

const models = ref<TickerRow[]>([])
const model = ref('')
const anySelfOperated = computed(() => models.value.some((m) => m.self_operated))
const selected = computed(() => models.value.find((m) => m.model_code === model.value))
const modelOptions = computed(() =>
  models.value.map((m) => ({
    value: m.model_code,
    label: m.display_name && m.display_name !== m.model_code ? `${m.model_code}（${m.display_name}）` : m.model_code,
    self: !!m.self_operated,
  })),
)

const examples = ref<KeyExamples | null>(null)
const protocol = ref<'openai' | 'anthropic'>('openai')
const lang = ref<ExampleLang>('curl')
watch(protocol, (p) => {
  if (!langFits(lang.value, p)) lang.value = 'curl'
})
// 所选是向量 / 重排模型时，示例只有 curl / Python / TypeScript 三种（/v1/embeddings、/v1/rerank），不分协议、不能试调
const embedKind = computed(() => isEmbedLike(examples.value?.kind))
watch(embedKind, (e) => {
  if (e && lang.value !== 'curl' && lang.value !== 'python' && lang.value !== 'typescript') lang.value = 'curl'
})
const exampleKey = computed<QuickBuyExampleKey>(() =>
  embedKind.value
    ? (embedExampleKey(examples.value?.kind, lang.value === 'python' || lang.value === 'typescript' ? lang.value : 'curl') as QuickBuyExampleKey)
    : exampleKeyOf(lang.value, protocol.value),
)
const keyText = computed(() => secret.value ?? '你的 Key')
const code = computed(() => {
  const raw = examples.value?.examples[exampleKey.value]
  return raw ? raw.split(QUICK_BUY_KEY_PLACEHOLDER).join(keyText.value) : ''
})
const baseUrl = computed(() => (embedKind.value || protocol.value === 'openai' ? examples.value?.base_url : examples.value?.anthropic_base_url) ?? '')

async function loadExamples() {
  if (!model.value) return
  try {
    examples.value = await getKeyExamples([model.value], { silent: true })
  } catch {
    examples.value = null
  }
}
watch(model, () => void loadExamples())

async function copyExample() {
  if (!code.value) return
  if (await copyToClipboard(code.value)) {
    Message.success(secret.value ? '调用示例已复制' : '已复制，请将示例中的 Key 替换为完整 Key。')
  } else Message.error('复制失败，请手动选择复制')
}

async function pickDefaultModel() {
  let code = ''
  if (giftOnly.value && anySelfOperated.value) {
    try {
      code = (await getRecommendedModel({ silent: true, selfOnly: true })).model_code
    } catch {
      code = ''
    }
  }
  if (!code) {
    try {
      code = (await getRecommendedModel({ silent: true })).model_code
    } catch {
      code = ''
    }
  }
  if (!code || !models.value.some((m) => m.model_code === code)) code = models.value[0]?.model_code ?? ''
  model.value = code
}

/* ------------------------------------------------------------ ③ 试调、通道状态 */

const engineReady = computed(() => !!session.account?.engine_ready)
/** 「只用官方直连」的来源：账户设置优先（开着时 Key 上的开关关不掉），其次这把 Key 的来源偏好 */
const officialSource = computed(() => {
  if (key.value?.account_route_source === 'official_only') return 'account' as const
  if (key.value?.route_source === 'official_only') return 'key' as const
  return null
})
const officialGate = computed(() => ({ officialOnly: officialSource.value, modelOfficialCount: selected.value?.official_count }))
const offBlocked = computed(() => officialBlock(officialGate.value))
const blocked = computed(() =>
  tryBlockedReason({
    engineReady: engineReady.value,
    hasSecret: !!secret.value,
    hasKey: !!key.value,
    cash: cash.value,
    gift: gift.value,
    selfOperated: !!selected.value?.self_operated,
    anySelfOperated: anySelfOperated.value,
    ...officialGate.value,
  }),
)

let pollTimer: ReturnType<typeof setInterval> | null = null
function stopPoll() {
  if (pollTimer) clearInterval(pollTimer)
  pollTimer = null
}
watch(
  engineReady,
  (ready) => {
    stopPoll()
    if (!ready) pollTimer = setInterval(() => void session.refreshAccount(), 10_000)
  },
  { immediate: false },
)
onBeforeUnmount(stopPoll)

/* ------------------------------------------------------------ ④ 只用官方直连（这把 Key） */

const officialOnly = computed(() => key.value?.route_source === 'official_only')
const savingRoute = ref(false)
const { none: noOfficial } = useOfficialAvailability({ fetch: false }) // 行情表在 onMounted 里拉，拉到后喂进去
const officialDisabled = computed(() => officialSwitchDisabled(officialOnly.value, noOfficial.value))
async function setOfficialOnly(v: boolean | string | number) {
  if (!key.value) return
  savingRoute.value = true
  try {
    const k = await updateKey(key.value.id, { route_source: v ? 'official_only' : 'any' }, { silent: true })
    key.value = { ...key.value, ...k }
    Message.success(v ? '已设置：该 Key 仅使用官方直连挂牌' : '已改为不限来源（智能路由）')
  } catch (e) {
    Message.error(isApiError(e) ? e.display : '保存失败，请稍后再试')
  } finally {
    savingRoute.value = false
  }
}

/* ------------------------------------------------------------ 加载 */

onMounted(async () => {
  if (!session.account) await session.reload()
  if (!engineReady.value) pollTimer = setInterval(() => void session.refreshAccount(), 10_000)
  const pending = fresh.takePending()
  pendingOfficial.value = !!pending?.officialOnly
  const tickerP = getTicker(undefined, { silent: true })
    .then((r) => {
      models.value = r.data?.items ?? []
      feedOfficialTicker(r.data)
    })
    .catch(() => (models.value = []))
  void getRechargeLimits()
    .then((l) => (rechargeMin.value = l.min_micros || rechargeMin.value))
    .catch(() => {})
  void getTrialCredit()
    .then((r) => (trialSetting.value = r.amount_micros || 0))
    .catch(() => {})
  try {
    await loadKey()
    if (!key.value && pending?.ack) {
      await createKey({ ack: true, officialOnly: pendingOfficial.value, auto: true })
    }
  } catch (e) {
    keyError.value = isApiError(e) ? e.display : '读取 API Key 失败，请刷新重试'
  } finally {
    loadingKey.value = false
  }
  await Promise.all([tickerP, session.wallet ? Promise.resolve() : session.refreshWallet()])
  await pickDefaultModel()
})
</script>

<template>
  <div class="qs">
    <div class="qs__head">
      <div>
        <h1 class="qs__title">快速开始</h1>
        <p class="qs__desc">创建 API Key 后，通过 OpenAI 兼容接口调用平台模型。</p>
      </div>
      <router-link v-if="from" :to="from" class="qs__back">返回 {{ fromLabel }}</router-link>
    </div>

    <!-- ① 你的 API Key -->
    <section class="qs__card st-card">
      <div class="qs__step"><span class="qs__no">1</span>你的 API Key</div>
      <a-skeleton v-if="loadingKey" animation><a-skeleton-line :rows="2" /></a-skeleton>
      <template v-else-if="key && secret">
        <div class="qs__keyline">
          <span class="qs__keyname">{{ key.name }}</span>
          <code class="qs__secret st-num">{{ secret }}</code>
          <a-button size="small" type="primary" @click="copySecret"><template #icon><IconCopy /></template>复制</a-button>
        </div>
        <p class="qs__danger">完整 Key 仅显示一次，请妥善保存。</p>
        <!-- 用 Claude Code / Codex 的，一键导入到 CC Switch -->
        <CcSwitchImport v-if="examples?.base_url" class="qs__ccs" :secret="secret" :base="examples.base_url" :scope="key.model_scope" />
      </template>
      <template v-else-if="key">
        <div class="qs__keyline">
          <span class="qs__keyname">{{ key.name }}</span>
          <code class="qs__masked st-num">{{ key.key_prefix }}…{{ key.key_tail }}</code>
          <span class="qs__muted">已创建</span>
          <a-button size="small" :loading="rotating" @click="onRotate">重置并查看</a-button>
        </div>
        <p class="qs__muted">完整 Key 仅创建时显示，如遗失请重置（重置后原 Key 立即失效）。第 2 步测试调用无需完整 Key。要一键导入到 CC Switch（Claude Code / Codex）也需要完整 Key，可「重置并查看」后导入。</p>
      </template>
      <template v-else>
        <div v-if="needAck" class="qs__ack">
          <a-checkbox v-model="ackChecked"><span class="qs__ack-label">我已知悉：</span>{{ privacy.text.value }}</a-checkbox>
        </div>
        <div class="qs__keyline">
          <a-button type="primary" :loading="creating" @click="onCreateClick">创建 API Key</a-button>
          <span class="qs__muted">默认 Key 不限模型、额度和有效期，可在 API Key 页修改。</span>
        </div>
      </template>
      <a-alert v-if="keyError" type="warning" class="qs__alert">
        {{ keyError }}<a-link v-if="/实名/.test(keyError)" @click="goKyc">实名认证</a-link>
      </a-alert>
    </section>

    <!-- ② 测试调用（提到第 2 步，主按钮；调通后显示本次调用的供应挂牌、费用、计量核对） -->
    <section class="qs__card st-card">
      <div class="qs__step"><span class="qs__no">2</span>测试调用</div>
      <div class="qs__bal">
        <span>充值余额 <b class="st-num">{{ formatMoney(cash) }}</b></span>
        <span v-if="gift > 0">
          {{ hadTrial ? '体验额度' : '赠送余额' }} <b class="st-num">{{ formatMoney(gift) }}</b>
          <span class="qs__muted">（只能用于标了「自营」的模型）</span>
        </span>
        <a-button size="small" :type="blocked && cash <= 0 ? 'primary' : 'outline'" @click="rechargeVisible = true">充值 {{ formatMoney(rechargeMin, 0) }} 起</a-button>
      </div>
      <div v-if="models.length" class="qs__field">
        <span class="qs__k">测试模型</span>
        <a-select v-model="model" size="small" style="width: 220px" allow-search placeholder="换模型">
          <a-option v-for="o in modelOptions" :key="o.value" :value="o.value" :label="o.label">
            {{ o.label }}<a-tag v-if="giftOnly && o.self" size="small" color="green" class="qs__tag">可用体验额度</a-tag>
          </a-option>
        </a-select>
        <span v-if="selected && selected.listing_count > 1" class="qs__muted">{{ selected.listing_count }} 个在售挂牌，智能路由自动选择</span>
      </div>
      <p v-if="isNew && !hadTrial && trialSetting > 0 && anySelfOperated" class="qs__muted">充值 {{ formatMoney(rechargeMin, 0) }} 起即可开始调用。</p>
      <p v-if="!engineReady" class="qs__wait">调用服务开通中，预计 1 分钟内可用。</p>
      <KeyTryButton v-if="!embedKind && !blocked && (secret || key)" primary :secret="secret ?? undefined" :key-id="key?.id" :model="model" :listing-count="selected?.listing_count" @success="tried = true" />
      <div v-else class="qs__try-off">
        <a-button size="small" disabled>测试调用</a-button>
        <span class="qs__muted">{{ embedKind ? '向量 / 重排模型不支持在线测试，请使用下方调用示例' : blocked }}</span>
        <!-- 只用官方直连挡住了试调，就地给改法 -->
        <a-button v-if="!embedKind && offBlocked === 'key'" size="small" type="primary" :loading="savingRoute" @click="setOfficialOnly(false)">改为不限来源</a-button>
        <router-link v-else-if="!embedKind && offBlocked === 'account'" to="/buy/routing?adv=1" class="qs__link">前往路由配置关闭</router-link>
      </div>
      <div v-if="tried" class="qs__next">
        <span class="qs__next-t">接下来：</span>
        <router-link to="/buy/usage" class="qs__link">查看用量明细</router-link>
        <span class="qs__dot">·</span>
        <router-link to="/wallet" class="qs__link">设置余额预警</router-link>
        <span class="qs__dot">·</span>
        <router-link to="/docs" class="qs__link">接入第三方客户端</router-link>
        <span class="qs__dot">·</span>
        <router-link to="/buy/keys" class="qs__link">管理 API Key</router-link>
      </div>
    </section>

    <!-- ③ 接入 -->
    <section class="qs__card st-card">
      <div class="qs__step"><span class="qs__no">3</span>接入你的工具</div>
      <template v-if="models.length">
        <a-radio-group v-if="!embedKind" v-model="protocol" type="button" size="small">
          <a-radio value="openai">OpenAI 格式</a-radio>
          <a-radio value="anthropic">Claude 格式</a-radio>
        </a-radio-group>
        <div class="qs__grid">
          <div class="qs__field">
            <span class="qs__k">接入地址</span>
            <CopyText v-if="baseUrl" :text="baseUrl" mono />
            <span v-else class="qs__muted">加载中…</span>
          </div>
          <div class="qs__field">
            <span class="qs__k">模型名</span>
            <CopyText v-if="model" :text="model" mono />
          </div>
        </div>
        <a-radio-group v-model="lang" type="button" size="small">
          <a-radio value="curl">curl</a-radio>
          <a-radio value="python">Python</a-radio>
          <a-radio value="typescript">TypeScript</a-radio>
          <a-radio v-if="!embedKind && protocol === 'anthropic'" value="claude_code">Claude Code</a-radio>
          <a-radio v-if="!embedKind && protocol === 'openai'" value="responses">Responses</a-radio>
          <a-radio v-if="!embedKind && protocol === 'openai'" value="codex">Codex</a-radio>
        </a-radio-group>
        <div class="qs__code">
          <a-button size="mini" type="text" class="qs__code-copy" aria-label="复制" @click="copyExample"><template #icon><IconCopy /></template></a-button>
          <pre>{{ code || '暂无示例' }}</pre>
        </div>
        <p v-if="embedKind && examples" class="qs__muted">
          接口 {{ kindEndpoints(examples.kind).join('、') }}，鉴权 Authorization: Bearer；{{ kindBillingNote(examples.kind) }}。
        </p>
        <p v-else class="qs__muted">第三方客户端填写接入地址、模型名和 API Key 即可使用。</p>
        <p v-if="!embedKind && (lang === 'codex' || lang === 'responses')" class="qs__muted">{{ RESPONSES_NOTE }}</p>
      </template>
      <p v-else class="qs__muted">暂无在售模型</p>
    </section>

    <!-- ④ 隐私提示条 + 只用官方直连（这把 Key）+ 居间说明 -->
    <div class="qs__foot">
      <PrivacyBar fold />
      <div class="qs__official">
        <a-switch :model-value="officialOnly" size="small" :disabled="!key || officialDisabled" :loading="savingRoute" @change="setOfficialOnly" />
        <span>仅使用官方直连挂牌<template v-if="key">（当前 Key）</template><template v-else>（创建 Key 后可设置）</template></span>
        <span v-if="officialDisabled" class="qs__muted">{{ NO_OFFICIAL_TEXT }}</span>
        <router-link to="/buy/routing?adv=1" class="qs__link">账户默认设置</router-link>
      </div>
      <!-- 页底只留「挂牌」一个名词解释；这句居间说明的内容不在此改 -->
      <p class="qs__muted">模型由入驻卖家<Term k="挂牌" />供应，平台提供撮合、验真、计量与结算服务并收取平台服务费。</p>
      <p class="qs__links">
        <span class="qs__links-t">相关链接：</span>
        <router-link to="/hall?view=market" class="qs__link">市场</router-link>
        <span class="qs__dot">·</span>
        <router-link to="/playground" class="qs__link">在线体验</router-link>
        <span class="qs__dot">·</span>
        <router-link to="/buy/usage" class="qs__link">用量明细</router-link>
        <span class="qs__dot">·</span>
        <router-link to="/docs" class="qs__link">开发者文档</router-link>
      </p>
    </div>

    <RechargeModal v-model:visible="rechargeVisible" entry="quick_buy" @paid="onPaid" />
  </div>
</template>

<style scoped>
.qs { max-width: 880px; margin: 0 auto; display: flex; flex-direction: column; gap: 14px; }
.qs__head { display: flex; align-items: flex-start; gap: 12px; }
.qs__title { margin: 0; font-size: 20px; font-weight: 600; }
.qs__desc { margin: 4px 0 0; color: var(--st-text-3); font-size: 13px; }
.qs__back { margin-left: auto; white-space: nowrap; font-size: 13px; color: var(--st-primary-active); text-decoration: none; }
.qs__card { padding: 14px 18px; display: flex; flex-direction: column; gap: 10px; }
.qs__step { display: flex; align-items: center; gap: 8px; font-size: 15px; font-weight: 600; }
.qs__no {
  width: 22px; height: 22px; border-radius: 50%; display: inline-flex; align-items: center; justify-content: center;
  font-size: 12px; background: var(--st-primary-fill); color: var(--st-bg-card);
}
.qs__keyline { display: flex; align-items: center; flex-wrap: wrap; gap: 10px; }
.qs__keyname { font-weight: 500; }
.qs__secret { padding: 4px 8px; border-radius: 4px; background: var(--st-bg-2, var(--st-table-line)); word-break: break-all; }
.qs__masked { color: var(--st-text-2); }
.qs__danger { margin: 0; color: var(--st-danger); font-size: 13px; }
.qs__muted { margin: 0; color: var(--st-text-3); font-size: 12px; line-height: 20px; }
.qs__ack { font-size: 12px; line-height: 18px; color: var(--st-text-2); }
.qs__ack :deep(.arco-checkbox) { align-items: flex-start; }
.qs__ack :deep(.arco-checkbox-label) { white-space: normal; font-size: 12px; }
.qs__ack-label { font-weight: 500; color: var(--st-text-1); }
.qs__alert { margin-top: 2px; }
.qs__grid { display: flex; flex-wrap: wrap; gap: 8px 24px; }
.qs__field { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; min-width: 0; }
.qs__k { color: var(--st-text-3); font-size: 12px; }
.qs__tag { margin-left: 6px; }
.qs__code { position: relative; background: var(--st-bg-2, var(--st-table-line)); border-radius: 6px; }
.qs__code pre { margin: 0; padding: 10px 36px 10px 12px; font-size: 12px; line-height: 18px; overflow-x: auto; white-space: pre; }
.qs__code-copy { position: absolute; top: 4px; right: 4px; }
.qs__bal { display: flex; align-items: center; flex-wrap: wrap; gap: 8px 20px; font-size: 13px; }
.qs__wait { margin: 0; color: var(--st-warning); font-size: 13px; }
.qs__try-off { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
.qs__next { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 8px; font-size: 13px; padding: 8px 10px; border-radius: 6px; background: var(--st-bg-2, var(--st-table-line)); }
.qs__next-t { font-weight: 500; }
.qs__foot { display: flex; flex-direction: column; gap: 8px; }
.qs__official { display: flex; align-items: center; gap: 8px; font-size: 13px; flex-wrap: wrap; }
.qs__links { margin: 0; display: flex; flex-wrap: wrap; align-items: center; gap: 6px 8px; font-size: 13px; }
.qs__links-t, .qs__dot { color: var(--st-text-3); }
.qs__link { font-size: 13px; color: var(--st-primary-active); text-decoration: none; }
.qs__ccs { margin-top: 8px; }
</style>
