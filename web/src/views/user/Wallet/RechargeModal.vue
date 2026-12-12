<script setup lang="ts">
/**
 * 充值弹窗（「充值弹窗」，宽 520px）。顶栏「充值」（经 /wallet?action=recharge）、总览、页内共用。
 * - 在线支付（微信 / 支付宝）：下单后弹窗内轮询订单，到账后自动关闭并刷新余额。
 *   微信只接了 Native 扫码，pay_url 是 code_url，在弹窗里本地画成二维码（qrcode 库，链接不出浏览器），不再新开窗口；
 *   支付宝打开收银台网页（新窗口）；开发环境的 mockpay 是站内页面，打开即支付成功。见 ./payMode.ts。
 * - 对公转账：需企业实名；下单后显示备注码，上传转账凭证（POST /api/console/files purpose=transfer_voucher → …/voucher）。
 * - resumeOrder：从充值记录「继续支付」「上传凭证」进入时直接显示对应步骤。
 * - 快速买入也用这个弹窗（entry=quick_buy）。打开时拉限额，在线支付按 online_max_micros（单笔上限、首充上限、未实名剩余额度
 *   取最小）截预设金额，超过的置灰，首充时写明「首次最多充 ¥500」，提交前就截住，不再等后端报错。
 * - 支付步骤可「取消订单」（先向渠道关单再关订单，首充额度立即释放）。
 * - 按限额接口的 online_channels 只放开已开通的在线渠道；一个都没开通时提示「在线支付暂未开通」，
 *   默认选对公转账（企业实名后可用），不出现点了才报错的按钮。
 */
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { useIsMobile } from '@/composables/viewport'
import { useRoute, useRouter } from 'vue-router'
import { cancelRechargeOrder } from '@/api/console/wallet'
import { Message, Modal } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import CopyText from '@/components/CopyText.vue'
import {
  createRechargeOrder,
  getRechargeLimits,
  getRechargeOrder,
  submitRechargeVoucher,
  type PayChannel,
  type RechargeLimits,
  type RechargeOrder,
} from '@/api/console/wallet'
import { uploadFile, UPLOAD_ACCEPT, UPLOAD_MAX_BYTES } from '@/api/console/files'
import { isApiError } from '@/api/errors'
import { useSessionStore } from '@/stores/session'
import { openContact } from '@/composables/contact'
import { BIND_EMAIL_TARGET, BIND_EMAIL_TEXT, BIND_EMAIL_TITLE, markBindEmailPrompted, shouldPromptBindEmail } from '@/utils/bind-email'
import { formatMoney } from '@/utils/format'
import { errText, KYC_ENTERPRISE, parseYuanFen } from './helpers'
import { needsPayWindow, payModeOf } from './payMode'

const props = withDefaults(
  defineProps<{
    visible: boolean
    /** 继续支付 / 上传凭证的订单 */
    resumeOrder?: RechargeOrder | null
    /** 卖出收入可转入金额（> 0 时顶部提示可直接转入） */
    transferableMicros?: number | null
    /** 下单入口 */
    entry?: 'wallet' | 'quick_buy'
    /** 建议充值金额（快速买入按预计费用给），预选不小于它的预设金额 */
    suggestMicros?: number | null
  }>(),
  { resumeOrder: null, transferableMicros: null, entry: 'wallet', suggestMicros: null },
)
const emit = defineEmits<{
  (e: 'update:visible', v: boolean): void
  /** 在线支付到账 */
  (e: 'paid', order: RechargeOrder): void
  /** 生成了新订单或提交了凭证（列表需刷新） */
  (e: 'changed'): void
  /** 点了提示条里的「转入余额」 */
  (e: 'transfer'): void
}>()

const router = useRouter()
const route = useRoute()
const session = useSessionStore()

// 六格一排（手机两排）：¥5,000 及以上走「自定义」
const PRESETS = [10, 50, 100, 500, 1000]
/** 限额（GET /wallet/recharge-limits）；读不到时按默认 ¥10–¥5,000，超限以下单时后端的中文原因为准 */
const limits = ref<RechargeLimits | null>(null)
const CUSTOM_MIN = computed(() => (limits.value?.min_micros ?? 10_000_000) / 1_000_000)
/** 在线支付这一次最多能充多少（元；单笔上限、首充上限、未实名剩余额度取最小）；对公转账不限单笔 */
const CUSTOM_MAX = computed(() => {
  if (channel.value === 'offline') return null
  const l = limits.value
  const m = l?.online_max_micros ?? l?.max_online_micros ?? 5_000_000_000
  return Math.floor(m / 10_000) / 100
})
/** 预设金额是否超过这一次的上限（置灰） */
function presetOver(p: number) {
  return (CUSTOM_MAX.value !== null && p > CUSTOM_MAX.value) || p < CUSTOM_MIN.value
}
/** 限额提示（首充上限、未实名剩余额度） */
const limitHints = computed(() => {
  const l = limits.value
  if (!l) return [] as string[]
  const out: string[] = []
  if (l.first_recharge && channel.value !== 'offline') {
    let t = `首次充值上限 ${formatMoney(l.first_recharge_max_micros)}`
    if (l.pending_online_micros > 0 && l.supersede_pending) t += '（未支付的在线订单将自动关闭，不占用额度）'
    else if (l.pending_online_micros > 0) t += `（含待支付订单 ${formatMoney(l.pending_online_micros)}）`
    out.push(t)
  }
  if (l.kyc_remaining_micros !== null) out.push(`未实名累计充值上限 ${formatMoney(l.kyc_required_amount_micros)}，剩余可充值 ${formatMoney(l.kyc_remaining_micros)}`)
  if (channel.value !== 'offline' && CUSTOM_MAX.value !== null && CUSTOM_MAX.value <= 0) out.push('当前无法在线充值，请完成实名认证或等待待支付订单关闭')
  return out
})
/**
 * 按上限与建议金额挑默认预设：不小于建议金额的最小预设；都超上限时取能充的最大预设，没有就用自定义。
 * 没有建议金额时：第一次充值默认最小档（先小额试用，门槛低），之后默认 ¥100。
 */
function pickPreset() {
  const max = CUSTOM_MAX.value
  const ok = PRESETS.filter((p) => !presetOver(p))
  const want = props.suggestMicros && props.suggestMicros > 0 ? Math.ceil(props.suggestMicros / 1_000_000) : limits.value?.first_recharge ? (ok[0] ?? CUSTOM_MIN.value) : 100
  const hit = ok.find((p) => p >= want)
  if (hit !== undefined) preset.value = hit
  else if (ok.length) preset.value = ok[ok.length - 1]
  else {
    preset.value = 'custom'
    custom.value = max !== null && max > 0 ? String(max) : ''
  }
}
/** 已开通的在线渠道；限额还没读到或老版本后端没有这个字段时按两个都开通 */
const onlineChannels = computed<string[]>(() => limits.value?.online_channels ?? ['wechat', 'alipay'])
const channelOn = (c: PayChannel) => c === 'offline' || onlineChannels.value.includes(c)
/** 在线支付一个都没开通（只能对公转账） */
const noOnline = computed(() => onlineChannels.value.length === 0)
/** 当前选的支付方式不可用时换成能用的：先在线、都没有就对公转账 */
function fixChannel() {
  if (channelOn(channel.value)) return
  channel.value = (onlineChannels.value[0] as PayChannel | undefined) ?? 'offline'
}
async function loadLimits() {
  try {
    limits.value = await getRechargeLimits()
  } catch {
    /* 读不到按默认值 */
  }
  if (step.value === 'form') {
    fixChannel()
    pickPreset()
  }
}

type Step = 'form' | 'paying' | 'offline'
const step = ref<Step>('form')
const preset = ref<number | 'custom'>(100)
const custom = ref('')
const channel = ref<PayChannel>('wechat')
const agreed = ref(false) // 协议勾选一律不预选（网络交易平台规则监督管理办法第 16 条）
const submitting = ref(false)
const formError = ref('')
const kycBlocked = ref('')
const order = ref<RechargeOrder | null>(null)

const isEnterprise = computed(() => session.kycLevel === 2 || KYC_ENTERPRISE(session.account?.kyc_type))

const amountMicros = computed<number | null>(() => {
  if (preset.value !== 'custom') return preset.value * 1_000_000
  return parseYuanFen(custom.value)
})
const customError = computed(() => {
  if (preset.value !== 'custom' || custom.value === '') return ''
  const m = amountMicros.value
  if (m === null) return '请输入金额，最多 2 位小数'
  const max = CUSTOM_MAX.value
  if (m < CUSTOM_MIN.value * 1_000_000) return `单笔不低于 ¥${CUSTOM_MIN.value.toLocaleString('en-US')}`
  if (max !== null && m > max * 1_000_000) return `自定义金额范围 ¥${CUSTOM_MIN.value.toLocaleString('en-US')}–¥${max.toLocaleString('en-US')}`
  return ''
})
/** 选的金额超过这一次在线支付的上限（预设被截掉、或切换支付方式后） */
const overMax = computed(() => {
  const max = CUSTOM_MAX.value
  return max !== null && amountMicros.value !== null && amountMicros.value > Math.round(max * 1_000_000)
})
const canSubmit = computed(
  () =>
    channelOn(channel.value) &&
    (channel.value !== 'offline' || isEnterprise.value) &&
    agreed.value && amountMicros.value !== null && amountMicros.value > 0 && !customError.value && !overMax.value && !submitting.value,
)
watch(channel, () => {
  if (preset.value !== 'custom' && presetOver(preset.value)) pickPreset()
})

function reset() {
  stopPoll()
  step.value = 'form'
  preset.value = 100
  custom.value = ''
  channel.value = 'wechat'
  fixChannel() // 上次读到的已开通渠道里没有微信时换掉
  agreed.value = false
  formError.value = ''
  kycBlocked.value = ''
  order.value = null
  vouchers.value = []
  voucherDone.value = false
  uploadError.value = ''
}

// 轮询计时器要在下面的 immediate watch 之前声明（visible 初值为 false 时 watch 立即调用 stopPoll）
let pollTimer: ReturnType<typeof setInterval> | null = null
let tickTimer: ReturnType<typeof setInterval> | null = null

watch(
  () => props.visible,
  (v) => {
    if (!v) {
      stopPoll()
      return
    }
    reset()
    void loadLimits()
    const o = props.resumeOrder
    if (o) {
      order.value = o
      if (o.channel === 'offline') step.value = 'offline'
      else {
        step.value = 'paying'
        void refreshOrder(false).then(() => startPoll())
      }
    }
  },
  { immediate: true },
)

function close() {
  emit('update:visible', false)
}

/* ---------------- 下单 ---------------- */

async function submit() {
  if (!canSubmit.value || amountMicros.value === null) return
  formError.value = ''
  kycBlocked.value = ''
  // 支付宝（网页收银台）：先在点击事件里同步开一个空白窗口，避免下单返回后再 window.open 被浏览器拦截；
  // 微信是扫码支付，二维码画在弹窗里，不开窗口（开发环境的 mockpay 是站内页面，同支付宝先开窗口）
  let win: Window | null = null
  if (needsPayWindow(channel.value, import.meta.env.DEV)) win = window.open('', '_blank')
  submitting.value = true
  try {
    const o = await createRechargeOrder({ amount_micros: amountMicros.value, channel: channel.value, entry: props.entry }, { silent: true })
    order.value = o
    emit('changed')
    if (o.channel === 'offline') {
      win?.close()
      step.value = 'offline'
      return
    }
    step.value = 'paying'
    const mode = payModeOf(o.channel, o.pay_url)
    if (mode === 'redirect' && o.pay_url) {
      if (win) win.location.href = o.pay_url
      else openPay()
    } else win?.close()
    startPoll()
  } catch (e) {
    win?.close()
    if (isApiError(e) && e.code === 'kyc_required') kycBlocked.value = errText(e)
    else formError.value = errText(e)
  } finally {
    submitting.value = false
  }
}

/* ---------------- 在线支付：轮询与倒计时 ---------------- */

const now = ref(Date.now())
const checking = ref(false)

function startPoll() {
  stopPoll()
  pollTimer = setInterval(() => void refreshOrder(false), 3000)
  tickTimer = setInterval(() => (now.value = Date.now()), 1000)
}
function stopPoll() {
  if (pollTimer) clearInterval(pollTimer)
  if (tickTimer) clearInterval(tickTimer)
  pollTimer = tickTimer = null
}
onBeforeUnmount(stopPoll)

const remainText = computed(() => {
  const exp = order.value?.expired_at
  if (!exp) return ''
  const ms = new Date(exp).getTime() - now.value
  if (ms <= 0) return '00:00'
  const s = Math.floor(ms / 1000)
  return `${String(Math.floor(s / 60)).padStart(2, '0')}:${String(s % 60).padStart(2, '0')}`
})
const expired = computed(() => remainText.value === '00:00' || order.value?.status === 'closed')

/** 首次充值到账后，没绑邮箱的提示绑定（余额预警可另发邮件）；每个账号在本浏览器只弹一次 */
function promptBindEmail() {
  const acc = session.account
  const store = (() => {
    try {
      return window.localStorage
    } catch {
      return null
    }
  })()
  if (!acc || !shouldPromptBindEmail(acc, store)) return
  markBindEmailPrompted(acc.id, store)
  Modal.confirm({
    title: BIND_EMAIL_TITLE,
    content: BIND_EMAIL_TEXT,
    okText: '去绑定',
    cancelText: '稍后',
    onOk: () => void router.push(BIND_EMAIL_TARGET),
  })
}

async function refreshOrder(query: boolean) {
  const o = order.value
  if (!o) return
  if (query) checking.value = true
  try {
    const fresh = await getRechargeOrder(o.order_no, { query }, { silent: !query })
    // 详情响应在待支付时带 pay_url；轮询不覆盖已有的地址
    order.value = { ...fresh, pay_url: fresh.pay_url ?? o.pay_url }
    if (fresh.status === 'paid') {
      stopPoll()
      Message.success(`充值成功，已到账 ${formatMoney(fresh.paid_amount_micros ?? fresh.amount_micros)}`)
      void session.refreshWallet()
      emit('paid', fresh)
      emit('changed')
      close()
      promptBindEmail()
    } else if (fresh.status === 'closed') {
      stopPoll()
    } else if (query) {
      Message.info(fresh.status === 'abnormal' ? '支付结果核对中，请稍候' : '暂未查到支付结果，请完成支付后再试')
    }
  } catch {
    /* 轮询失败不打扰；手动查单失败时 http 已提示 */
  } finally {
    checking.value = false
  }
}

const canceling = ref(false)
/** 取消待支付订单（后端先向渠道关单；渠道发现已支付时按支付成功入账并提示） */
async function cancelOrder() {
  const o = order.value
  if (!o) return
  canceling.value = true
  try {
    order.value = await cancelRechargeOrder(o.order_no, { silent: true })
    stopPoll()
    Message.success('订单已取消，额度已释放')
    emit('changed')
    reset()
    void loadLimits()
  } catch (e) {
    Message.error(errText(e))
    void refreshOrder(false)
  } finally {
    canceling.value = false
  }
}

function openPay() {
  const url = order.value?.pay_url
  if (url) window.open(url, '_blank')
  else Message.warning('支付地址已失效，请重新下单')
}

/* ---------------- 微信扫码：本地生成二维码 ---------------- */

const isMobile = useIsMobile()
/** 当前订单的拉起方式：qr 弹窗内扫码；redirect 打开支付页；none 没有支付地址 */
const payMode = computed(() => payModeOf(order.value?.channel, order.value?.pay_url))
const qrDataUrl = ref('')
const qrError = ref(false)
let qrSeq = 0
watch(
  () => (payMode.value === 'qr' ? order.value?.pay_url ?? '' : ''),
  async (url) => {
    const seq = ++qrSeq
    qrDataUrl.value = ''
    qrError.value = false
    if (!url) return
    try {
      // 按需加载；二维码在浏览器本地生成，支付链接不发给任何第三方服务
      const QRCode = (await import('qrcode')).default
      const data = await QRCode.toDataURL(url, { errorCorrectionLevel: 'M', margin: 1, width: 200 })
      if (seq === qrSeq) qrDataUrl.value = data
    } catch {
      if (seq === qrSeq) qrError.value = true
    }
  },
  { immediate: true },
)

function reorder() {
  const amt = order.value?.amount_micros
  reset()
  if (amt) {
    const yuan = amt / 1_000_000
    if (PRESETS.includes(yuan)) preset.value = yuan
    else {
      preset.value = 'custom'
      custom.value = String(yuan)
    }
  }
}

/* ---------------- 对公转账：凭证 ---------------- */

const fileInput = ref<HTMLInputElement | null>(null)
/** 已上传待提交的凭证（最多 3 个，整组提交、替换上次提交的） */
const vouchers = ref<{ id: string; name: string; preview_url: string | null }[]>([])
const MAX_VOUCHERS = 3
const uploading = ref(false)
const uploadError = ref('')
const voucherSubmitting = ref(false)
const voucherDone = ref(false)

function pickFile() {
  if (vouchers.value.length >= MAX_VOUCHERS) return
  fileInput.value?.click()
}

async function onFile(ev: Event) {
  const input = ev.target as HTMLInputElement
  const f = input.files?.[0]
  input.value = ''
  if (!f) return
  uploadError.value = ''
  const ext = f.name.split('.').pop()?.toLowerCase() ?? ''
  if (!['pdf', 'jpg', 'jpeg', 'png'].includes(ext)) {
    uploadError.value = '只支持 PDF、JPG、PNG 文件'
    return
  }
  if (f.size > UPLOAD_MAX_BYTES) {
    uploadError.value = '单个文件不能超过 10MB'
    return
  }
  uploading.value = true
  try {
    // 'voucher' 是后端 transfer_voucher 的别名（server/internal/file/store.go ParsePurpose）；
    // 响应里的 id（files.ts 的 UploadedFile 类型暂未声明）用于提交凭证
    const res = (await uploadFile(f, 'voucher')) as unknown as { id: string; name: string; preview_url: string | null }
    vouchers.value = [...vouchers.value, { id: res.id, name: res.name || f.name, preview_url: res.preview_url }]
  } catch {
    uploadError.value = '上传失败，请重试'
  } finally {
    uploading.value = false
  }
}

async function submitVoucher() {
  if (!order.value || !vouchers.value.length) return
  voucherSubmitting.value = true
  try {
    order.value = await submitRechargeVoucher(order.value.order_no, { file_ids: vouchers.value.map((v) => v.id) })
    voucherDone.value = true
    Message.success('凭证已提交，财务核对到账后入账')
    emit('changed')
  } catch {
    /* http 已提示 */
  } finally {
    voucherSubmitting.value = false
  }
}

function goKyc() {
  close()
  void router.push({ path: '/account', query: { tab: 'kyc', redirect: route.fullPath } })
}

const title = computed(() => (step.value === 'offline' ? '对公转账' : step.value === 'paying' ? '支付' : '充值'))
</script>

<template>
  <a-modal
    :visible="visible"
    :title="title"
    :width="520"
    :footer="false"
    :mask-closable="false"
    unmount-on-close
    @cancel="close"
  >
    <!-- 第 1 步：选金额与支付方式 -->
    <div v-if="step === 'form'" class="rc">
      <a-alert v-if="(transferableMicros ?? 0) > 0" type="info" class="rc__tip">
        你有 <Money :value="transferableMicros" /> 可用的卖出收入，可以直接转入余额，不用充值。
        <a-link @click="emit('transfer')">转入余额</a-link>
      </a-alert>

      <div class="rc__label">充值金额</div>
      <div class="rc__presets st-m-cols-3">
        <button
          v-for="p in PRESETS"
          :key="p"
          type="button"
          class="rc__preset st-num"
          :class="{ 'is-active': preset === p, 'is-disabled': presetOver(p) }"
          :disabled="presetOver(p)"
          :title="presetOver(p) ? (p < CUSTOM_MIN ? `单笔最少充 ¥${CUSTOM_MIN}` : `这次最多充 ¥${(CUSTOM_MAX ?? 0).toLocaleString('en-US')}`) : undefined"
          @click="preset = p"
        >
          ¥{{ p.toLocaleString('en-US') }}
        </button>
        <button type="button" class="rc__preset" :class="{ 'is-active': preset === 'custom' }" @click="preset = 'custom'">自定义</button>
      </div>
      <div v-if="preset === 'custom'" class="rc__custom">
        <a-input v-model="custom" :placeholder="CUSTOM_MAX === null ? `不低于 ${CUSTOM_MIN}` : `${CUSTOM_MIN} – ${CUSTOM_MAX.toLocaleString('en-US')}`" allow-clear :error="!!customError" style="width: 200px">
          <template #prefix>¥</template>
        </a-input>
        <div v-if="customError" class="rc__err">{{ customError }}</div>
      </div>

      <div class="rc__label">支付方式</div>
      <a-alert v-if="noOnline" type="info" class="rc__tip" title="在线支付暂未开通">
        目前请使用对公转账充值（需先完成企业实名，财务核对到账后入账）；个人用户如需充值请联系平台。
        <a-link @click="openContact({ topic: 'recharge', draft: '个人账号需要充值，金额：' })">联系平台</a-link>
      </a-alert>
      <a-radio-group v-model="channel">
        <a-radio value="wechat" :disabled="!channelOn('wechat')">微信支付</a-radio>
        <a-radio value="alipay" :disabled="!channelOn('alipay')">支付宝</a-radio>
        <a-radio value="offline" :disabled="!isEnterprise">对公转账</a-radio>
      </a-radio-group>
      <div v-if="!noOnline && (!channelOn('wechat') || !channelOn('alipay'))" class="rc__hint">
        {{ !channelOn('wechat') ? '微信支付' : '支付宝' }}暂未开通
      </div>
      <div v-if="!isEnterprise" class="rc__hint">对公转账需先完成企业实名。<a-link @click="goKyc">去实名</a-link></div>
      <!-- 收款账户公开，企业实名前也能先看到（建单前仍需企业实名） -->
      <div v-if="!isEnterprise && limits?.offline_payee" class="rc__hint">
        平台对公收款账户：{{ limits.offline_payee.name }} · {{ limits.offline_payee.bank }} · <span class="st-num">{{ limits.offline_payee.account }}</span>（实名通过后建单，转账时附言填写订单的转账备注码）
      </div>
      <div v-for="h in limitHints" :key="h" class="rc__hint rc__hint--limit">{{ h }}</div>
      <div v-if="overMax" class="rc__err">这次在线支付最多充 ¥{{ (CUSTOM_MAX ?? 0).toLocaleString('en-US') }}，请改小金额</div>

      <a-divider :margin="16" />
      <div class="rc__pay">
        <span>应付金额</span>
        <span class="rc__pay-num"><Money :value="amountMicros" :tooltip="false" /></span>
      </div>
      <a-checkbox v-model="agreed">我已阅读并同意<a-link href="/agreements/recharge" target="_blank">《充值协议》</a-link></a-checkbox>
      <div class="rc__hint">计费规则见<a-link href="/help/billing" target="_blank">《计费细则》</a-link></div>

      <a-alert v-if="kycBlocked" type="warning" class="rc__tip">
        {{ kycBlocked }} <a-link @click="goKyc">去实名</a-link>
      </a-alert>
      <a-alert v-if="formError" type="error" class="rc__tip">{{ formError }}</a-alert>

      <div class="rc__foot">
        <a-button @click="close">取消</a-button>
        <a-button type="primary" :loading="submitting" :disabled="!canSubmit" @click="submit">
          {{ channel === 'offline' ? '生成转账订单' : '去支付' }}
        </a-button>
      </div>
    </div>

    <!-- 第 2 步：在线支付 -->
    <div v-else-if="step === 'paying' && order" class="rc rc--center">
      <template v-if="!expired">
        <!-- 微信 Native 扫码：二维码画在弹窗里 -->
        <template v-if="payMode === 'qr'">
          <div class="rc__qr rc__qr--code">
            <img v-if="qrDataUrl" :src="qrDataUrl" alt="微信支付二维码" width="200" height="200" />
            <a-spin v-else-if="!qrError" />
            <div v-else class="rc__err">二维码生成失败，请重新下单</div>
          </div>
          <div class="rc__pay-title">
            应付金额
            <Money :value="order.amount_micros" :tooltip="false" />
          </div>
          <div class="rc__meta">请使用微信扫一扫完成支付</div>
          <a-alert v-if="isMobile" type="info" class="rc__tip rc__tip--left">
            微信支付需使用另一台设备的微信扫描上方二维码完成支付，在本机上无法直接拉起微信付款。也可在电脑上打开本页面后扫码。
            <div class="rc__link">支付链接 <CopyText :text="order.pay_url ?? ''" /></div>
          </a-alert>
        </template>
        <!-- 支付宝等网页支付：已在新窗口打开收银台 -->
        <template v-else-if="payMode === 'redirect'">
          <div class="rc__qr" @click="openPay">
            <icon-qrcode :size="56" />
            <div>支付页已在新窗口打开</div>
            <a-link>打开支付页</a-link>
          </div>
          <div class="rc__pay-title">
            请在{{ order.channel === 'alipay' ? '支付宝' : '微信' }}支付页完成付款
            <Money :value="order.amount_micros" :tooltip="false" />
          </div>
        </template>
        <!-- 没有支付地址（渠道下单失败，或「继续支付」的待核对订单）：没有打开任何窗口，也没有二维码 -->
        <template v-else>
          <div class="rc__qr rc__qr--empty">
            <icon-exclamation-circle :size="40" />
            <div v-if="order.channel === 'wechat'">支付二维码暂时获取失败，请稍后点「我已完成支付」或取消后重新下单</div>
            <div v-else>支付页暂时获取失败，请稍后点「我已完成支付」或取消后重新下单</div>
          </div>
          <div class="rc__pay-title">
            应付金额
            <Money :value="order.amount_micros" :tooltip="false" />
          </div>
        </template>
        <div class="rc__meta">订单号 <CopyText :text="order.order_no" /></div>
        <div v-if="remainText" class="rc__meta"><span class="st-num">{{ remainText }}</span> 后订单失效</div>
        <div class="rc__meta">支付完成后本窗口会自动关闭，余额即时刷新</div>
        <div class="rc__foot rc__foot--center">
          <a-button @click="close">稍后支付</a-button>
          <a-popconfirm content="取消后这张订单不能再支付；如果已经付了款，请先点「我已完成支付」。确定取消？" @ok="cancelOrder">
            <a-button :loading="canceling">取消订单</a-button>
          </a-popconfirm>
          <a-button type="primary" :loading="checking" @click="refreshOrder(true)">我已完成支付</a-button>
        </div>
      </template>
      <template v-else>
        <a-result status="warning" title="订单已失效" subtitle="超过 30 分钟未支付，订单已关闭。如已付款，系统核对后会自动入账或原路退回。">
          <template #extra>
            <a-button @click="close">关闭</a-button>
            <a-button type="primary" @click="reorder">重新下单</a-button>
          </template>
        </a-result>
      </template>
    </div>

    <!-- 第 2 步：对公转账 -->
    <div v-else-if="step === 'offline' && order" class="rc">
      <a-alert type="info" class="rc__tip">请使用与实名主体同名的对公账户付款；财务核对到账后入账，通常 1 个工作日内。</a-alert>
      <a-descriptions :column="1" size="medium" :label-style="{ width: '96px', color: 'var(--st-text-3)' }">
        <a-descriptions-item label="应付金额"><Money :value="order.amount_micros" :tooltip="false" /></a-descriptions-item>
        <a-descriptions-item label="收款账户">
          <div v-if="order.payee" class="rc__payee">
            <div><span class="rc__muted">户名</span> <CopyText :text="order.payee.name" /></div>
            <div><span class="rc__muted">开户行</span> <CopyText :text="order.payee.bank" /></div>
            <div><span class="rc__muted">账号</span> <CopyText :text="order.payee.account" /></div>
          </div>
          <span v-else class="rc__muted">平台对公收款户名、开户行、账号请联系平台财务获取 <a-link @click="openContact({ topic: 'recharge', objectRef: order.order_no, draft: '请提供平台对公收款账户（户名、开户行、账号）。' })">联系平台</a-link></span>
        </a-descriptions-item>
        <a-descriptions-item label="转账备注码">
          <CopyText v-if="order.transfer_remark" :text="order.transfer_remark" />
          <div class="rc__muted">转账时务必在附言 / 备注里填写，便于财务对账</div>
        </a-descriptions-item>
        <a-descriptions-item label="订单号"><CopyText :text="order.order_no" /></a-descriptions-item>
      </a-descriptions>

      <div class="rc__label">上传转账凭证</div>
      <template v-if="voucherDone">
        <a-alert type="success">凭证已提交，订单为「待支付」，财务在后台确认入账后变为「已支付」。</a-alert>
      </template>
      <template v-else>
        <input ref="fileInput" type="file" :accept="UPLOAD_ACCEPT" hidden @change="onFile" />
        <div v-for="(v, i) in vouchers" :key="v.id" class="rc__file">
          <icon-file />
          <a v-if="v.preview_url" :href="v.preview_url" target="_blank" rel="noopener">{{ v.name }}</a>
          <span v-else>{{ v.name }}</span>
          <a-link status="danger" @click="vouchers = vouchers.filter((_, j) => j !== i)">删除</a-link>
        </div>
        <a-button v-if="vouchers.length < MAX_VOUCHERS" :loading="uploading" @click="pickFile">
          <template #icon><icon-upload /></template>{{ vouchers.length ? '继续添加' : '选择文件' }}
        </a-button>
        <div class="rc__hint">
          PDF / JPG / PNG，单个不超过 10MB，最多 {{ MAX_VOUCHERS }} 个（如回单分多页）。
          <span v-if="order.voucher_submitted">已提交过 {{ order.voucher_count ?? 1 }} 个凭证，重新提交会整组替换。</span>
        </div>
        <div v-if="uploadError" class="rc__err">{{ uploadError }}</div>
      </template>

      <div class="rc__foot">
        <a-button @click="close">{{ voucherDone ? '完成' : '稍后上传' }}</a-button>
        <a-button v-if="!voucherDone" type="primary" :disabled="!vouchers.length" :loading="voucherSubmitting" @click="submitVoucher">提交凭证</a-button>
      </div>
    </div>
  </a-modal>
</template>

<style scoped>
.rc { display: flex; flex-direction: column; gap: 10px; }
.rc--center { align-items: center; text-align: center; }
.rc__tip { margin-bottom: 4px; }
.rc__label { font-size: 13px; color: var(--st-text-2); margin-top: 4px; }
.rc__presets { display: grid; grid-template-columns: repeat(6, 1fr); gap: 8px; }
.rc__preset {
  height: 36px; border: 1px solid var(--st-border-input); border-radius: var(--st-radius-btn); background: var(--st-bg-card);
  color: var(--st-text-1); cursor: pointer; font-size: 13px; padding: 0;
}
.rc__preset:hover { border-color: var(--st-primary-hover); }
.rc__preset.is-active { border-color: var(--st-primary-fill); color: var(--st-primary-active); background: var(--st-primary-light); }
.rc__preset.is-disabled { color: var(--st-text-4, var(--st-text-3)); background: var(--st-bg-disabled, var(--st-bg-card)); cursor: not-allowed; opacity: 0.55; }
.rc__preset.is-disabled:hover { border-color: var(--st-border-input); }
.rc__hint--limit { color: var(--st-text-2); }
.rc__custom { display: flex; flex-direction: column; gap: 4px; }
.rc__err { font-size: 12px; color: var(--st-danger); }
.rc__hint { font-size: 12px; color: var(--st-text-3); }
.rc__muted { font-size: 12px; color: var(--st-text-3); }
.rc__payee { display: flex; flex-direction: column; gap: 4px; }
.rc__payee .rc__muted { display: inline-block; width: 48px; }
.rc__pay { display: flex; justify-content: space-between; align-items: baseline; }
.rc__pay-num { font-size: 20px; font-weight: 600; color: var(--st-text-1); }
.rc__foot { display: flex; justify-content: flex-end; gap: 8px; margin-top: 8px; width: 100%; }
.rc__foot--center { justify-content: center; }
.rc__qr {
  width: 200px; height: 200px; border: 1px dashed var(--st-border-input); border-radius: var(--st-radius-input);
  display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 8px; cursor: pointer;
  color: var(--st-text-3); font-size: 12px;
}
.rc__qr--code { border-style: solid; cursor: default; overflow: hidden; }
/* 外框 200px 含 1px 边框（全局 border-box），内区 198px；图片按 198px 显示，不裁掉二维码四周的留白 */
.rc__qr--code img { display: block; width: 198px; height: 198px; }
.rc__qr--empty { cursor: default; padding: 0 16px; line-height: 1.6; }
.rc__tip--left { text-align: left; }
.rc__link { margin-top: 6px; display: flex; align-items: center; gap: 6px; word-break: break-all; }
.rc__pay-title { font-size: 15px; color: var(--st-text-1); }
.rc__meta { font-size: 12px; color: var(--st-text-3); display: flex; align-items: center; gap: 6px; }
.rc__file { display: flex; align-items: center; gap: 8px; font-size: 13px; }
</style>
