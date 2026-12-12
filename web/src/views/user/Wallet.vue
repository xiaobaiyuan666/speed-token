<script setup lang="ts">
/**
 * 钱包（买家端）。只放买入部分：
 * 充值余额 / 赠送余额两个科目；充值弹窗（在线支付按可用渠道展示、对公转账上传凭证）；资金流水（买入相关科目与类型，
 * 「全部科目」用 account=wallet，不含卖出收入）；充值记录（继续支付、上传凭证、申请退款、取消退款）。
 * 卖出收入、转入余额、转入记录、结算入口移到卖家中心收入与结算（/sell/statements）；旧参数 ?action=transfer、?tab=transfers
 * 由路由重定向过去（router/routes.ts）。
 * 入口参数：?action=recharge 打开充值弹窗（顶栏「充值」），?tab=orders / ?tab=bills 定位页签（bills：账单与发票，并嵌入开票信息表单，?section=invoice 直达表单）。
 * 接口：server/internal/wallet/module.go、server/internal/payment/module.go。
 */
import { GIFT_TERMS } from '@/utils/legal' // 赠送余额「只能用于自营、不可退、不可提现、不可转让」
import { computed, onMounted, reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import EmptyState from '@/components/EmptyState.vue'
import Term from '@/components/Term.vue'
import CopyText from '@/components/CopyText.vue'
import {
  cancelRechargeRefund,
  getRechargeOrder,
  getRefundAllPreview,
  listRechargeOrders,
  listWalletTransactions,
  putWalletAlert,
  type RechargeDisplayStatus,
  type RechargeOrder,
  type Wallet,
  type RefundAllPreview,
  type WalletTx,
  type WalletTxQuery,
  cancelRechargeOrder,
} from '@/api/console/wallet'
import { useSessionStore } from '@/stores/session'
import { formatMoney, formatTime } from '@/utils/format'
import { lowBalanceSummary } from '@/utils/low-balance'
import RechargeModal from './Wallet/RechargeModal.vue'
import { BIND_EMAIL_TARGET, lacksEmail } from '@/utils/bind-email'
import { needsPayWindow, payModeOf } from './Wallet/payMode'
import RefundModal from './Wallet/RefundModal.vue'
import BillsTab from './Wallet/BillsTab.vue'
import { downloadFile } from '@/utils/download'
import { exportCapHint, exportFileName, exportUrl } from '@/utils/export-url'
import RefundAllModal from './Wallet/RefundAllModal.vue'
import RedeemModal from './Wallet/RedeemModal.vue' // 兑换码
import {
  accountLabel,
  CHANNEL_LABEL,
  errText,
  microToInput,
  parseYuanFen,
  REFUND_STAGE,
  tagValue,
  TX_TYPE_LABEL,
  TX_TYPE_OPTIONS,
} from './Wallet/helpers'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()

/* ---------------- 两个科目（充值余额、赠送余额） ---------------- */

const wallet = ref<Wallet | null>(null)
const loading = ref(true)
const loadError = ref('')

/** 卡片上的「可退 ¥x」取退回全部的预览（已扣争议中、其他在退的金额，只算还在申请期限内的充值），与弹窗同一个数 */
const refundAll = ref<RefundAllPreview | null>(null)
function loadRefundAll() {
  getRefundAllPreview({ silent: true })
    .then((p) => (refundAll.value = p))
    .catch(() => (refundAll.value = null))
}

async function loadWallet() {
  loadRefundAll()
  try {
    wallet.value = await session.fetchWallet() // 与顶栏同一个请求、同一份数据
    loadError.value = ''
  } catch (e) {
    loadError.value = errText(e)
  } finally {
    loading.value = false
  }
}

const totalBalance = computed(() => (wallet.value ? wallet.value.cash_micros + wallet.value.gift_micros : 0))
const inArrears = computed(() => (wallet.value?.cash_micros ?? 0) < 0)
/** 卡片上方一行说清可用余额的构成（按自营挂牌口径，第三方挂牌另注只用充值余额）；欠费时可用余额按 0 写（全部 Key 被拦截） */
/**
 * 可用余额：欠费为 0；退款等待在途结算时 Key 全部暂停、余额暂不可用，也显示 0（原来照旧显示全部余额）。
 * 进入处理阶段后退款额已从充值余额冻结扣出，这里自然不含。
 */
const settlingRefund = computed(() => !!wallet.value?.refund_settling)
const availableBalance = computed(() => (inArrears.value || settlingRefund.value ? 0 : totalBalance.value))
/** 近 30 天调用过、余额低于其低余额阈值的模型；接口没有该字段时为 null，退回只按预警线提示 */
const lowModels = computed(() => wallet.value?.low_balance_models ?? null)
const lowModelsOpen = ref(false)
const lowBalance = computed(() => {
  const w = wallet.value
  if (!w) return false
  return (w.alert_threshold_micros !== null && totalBalance.value < w.alert_threshold_micros) || (lowModels.value?.length ?? 0) > 0
})
/**
 * 提示条（未绑邮箱）：有过充值的买家都显示，包括充值余额已用到 0 或欠费（最需要提醒的时候）。
 * 钱包接口没有「是否充值过」字段，用可得字段判断：充值余额不为 0、有欠款，或设有余额预警线（首次充值时系统自动设）——
 * 设了预警线时，充值余额低于等于预警线也属于这一条。
 */
const emailTipShown = computed(() => {
  const w = wallet.value
  if (!w || !lacksEmail(session.account)) return false
  return w.cash_micros !== 0 || w.debt_micros > 0 || w.alert_threshold_micros !== null || !!w.alert_auto
})
/** 「部分模型会被压输出上限」只在确有模型低于阈值时说；旧接口按预警线 */
const lowModelHint = computed(() => (lowModels.value === null ? lowBalance.value : lowModels.value.length > 0))

/* 余额预警：铅笔图标就地编辑 */
const alertEditing = ref(false)
const alertInput = ref('')
const alertSaving = ref(false)
const alertError = computed(() => {
  if (alertInput.value.trim() === '') return ''
  return parseYuanFen(alertInput.value) === null ? '请输入非负金额，最多 2 位小数' : ''
})
function editAlert() {
  const v = wallet.value?.alert_threshold_micros
  alertInput.value = v === null || v === undefined ? '' : microToInput(v)
  alertEditing.value = true
}
async function saveAlert() {
  if (alertError.value) return
  const v = alertInput.value.trim() === '' ? null : parseYuanFen(alertInput.value)
  alertSaving.value = true
  try {
    const r = await putWalletAlert({ alert_threshold_micros: v })
    if (wallet.value) {
      wallet.value.alert_threshold_micros = r.alert_threshold_micros
      wallet.value.alert_auto = false
    }
    alertEditing.value = false
    Message.success(v === null ? '已关闭余额预警' : `余额低于 ${formatMoney(v)} 时会发${lacksEmail(session.account) ? '站内信提醒（绑定邮箱后可另发邮件）' : '站内信和邮件提醒'}`)
  } catch {
    /* http 已提示 */
  } finally {
    alertSaving.value = false
  }
}

/* ---------------- 页签 ---------------- */

type Tab = 'tx' | 'orders' | 'bills'
const tab = ref<Tab>((['tx', 'orders', 'bills'] as const).find((t) => t === route.query.tab) ?? 'tx')
function onTab(k: string | number) {
  tab.value = k as Tab
  if (k === 'tx' && !tx.loaded) void loadTx()
  if (k === 'orders' && !orders.loaded) void loadOrders()
}

/** 买家端只列买入相关的流水类型（卖出收入的类型在卖出收入的「收入科目流水」） */
const BUY_TX_TYPE_OPTIONS = TX_TYPE_OPTIONS.filter((g) => g.group !== '卖出收入')

/* 资金流水：「全部科目」传 account=wallet（充值、赠送、退款处理中，不含卖出收入） */
const txFilter = reactive<{ account: Exclude<WalletTxQuery['account'], 'income' | 'wallet'> | ''; type: string; range: string[] }>({
  account: '',
  type: '',
  range: [],
})
const tx = reactive({ items: [] as WalletTx[], total: 0, page: 1, pageSize: 20, loading: false, loaded: false, error: '' })
async function loadTx() {
  tx.loading = true
  try {
    const r = await listWalletTransactions(
      {
        page: tx.page,
        page_size: tx.pageSize,
        account: txFilter.account || 'wallet',
        type: (txFilter.type || undefined) as WalletTxQuery['type'],
        from: txFilter.range[0] || undefined,
        to: txFilter.range[1] || undefined,
      },
      { silent: true },
    )
    tx.items = r.items
    tx.total = r.total
    tx.error = ''
  } catch (e) {
    tx.error = errText(e)
  } finally {
    tx.loading = false
    tx.loaded = true
  }
}
function queryTx() {
  tx.page = 1
  void loadTx()
}
function resetTx() {
  txFilter.account = ''
  txFilter.type = ''
  txFilter.range = []
  queryTx()
}
/* 导出 CSV（资金流水按当前筛选；充值记录按当前状态），单次上限 10 万行 */
const exporting = ref<'' | 'tx' | 'orders'>('')
async function exportTx() {
  const hint = exportCapHint(tx.total)
  if (hint) {
    Message.warning(hint)
    return
  }
  exporting.value = 'tx'
  try {
    await downloadFile(
      exportUrl('/api/console/wallet/transactions/export', {
        account: txFilter.account || 'wallet',
        type: txFilter.type || undefined,
        from: txFilter.range[0] || undefined,
        to: txFilter.range[1] || undefined,
      }),
      exportFileName('资金流水'),
    )
  } finally {
    exporting.value = ''
  }
}
async function exportOrders() {
  exporting.value = 'orders'
  try {
    await downloadFile(exportUrl('/api/console/wallet/recharge-orders/export', { status: ordersFilter.value || undefined }), exportFileName('充值订单'))
  } finally {
    exporting.value = ''
  }
}
function txLink(row: WalletTx): { path: string; query?: Record<string, string> } | null {
  if (row.ref_type === 'usage_batch') {
    const d = formatTime(row.created_at, 'YYYY-MM-DD')
    return { path: '/buy/usage', query: { from: d, to: d } }
  }
  if (row.ref_type === 'dispute') return { path: '/buy/disputes' }
  return null
}

/* 充值记录 */
const ordersFilter = ref<RechargeDisplayStatus | ''>('')
const orders = reactive({ items: [] as RechargeOrder[], total: 0, page: 1, pageSize: 20, loading: false, loaded: false, error: '' })
async function loadOrders() {
  orders.loading = true
  try {
    const r = await listRechargeOrders({ page: orders.page, page_size: orders.pageSize, status: ordersFilter.value || undefined }, { silent: true })
    orders.items = r.items
    orders.total = r.total
    orders.error = ''
  } catch (e) {
    orders.error = errText(e)
  } finally {
    orders.loading = false
    orders.loaded = true
  }
}
const ORDER_STATUS_OPTIONS: { label: string; value: RechargeDisplayStatus }[] = [
  { label: '待支付', value: 'pending' },
  { label: '已支付', value: 'paid' },
  { label: '已关闭', value: 'closed' },
  { label: '退款中', value: 'refunding' },
  { label: '已退款', value: 'refunded' },
]

/** 余额变化后：卡片、顶栏胶囊、当前页签一起刷新 */
function refreshAll() {
  void loadWallet() // 同时刷新顶栏胶囊（session.fetchWallet）
  if (tx.loaded) void loadTx()
  if (orders.loaded) void loadOrders()
}

/* ---------------- 弹窗 ---------------- */

const rechargeVisible = ref(false)
const resumeOrder = ref<RechargeOrder | null>(null)
function openRecharge() {
  resumeOrder.value = null
  rechargeVisible.value = true
}
const refundVisible = ref(false)
const refundOrder = ref<RechargeOrder | null>(null)
function openRefund(o: RechargeOrder) {
  refundOrder.value = o
  refundVisible.value = true
}
/** 退回全部可退余额 */
const refundAllVisible = ref(false)
const redeemVisible = ref(false) // 兑换码

/**
 * 继续支付：打开弹窗轮询到账。支付宝先同步开窗口（避免被拦截），取到支付地址后跳转收银台；
 * 微信是扫码支付，二维码在弹窗里显示，不开窗口（就绪报告 C1，见 Wallet/payMode.ts）；开发环境的 mockpay 同支付宝先开窗口。
 */
async function continuePay(o: RechargeOrder) {
  const win = needsPayWindow(o.channel, import.meta.env.DEV) ? window.open('', '_blank') : null
  try {
    const fresh = await getRechargeOrder(o.order_no)
    if (fresh.status !== 'pending' && fresh.status !== 'abnormal') {
      win?.close()
      Message.info('订单状态已变化')
      void loadOrders()
      return
    }
    if (win && fresh.pay_url && payModeOf(fresh.channel, fresh.pay_url) === 'redirect') win.location.href = fresh.pay_url
    else win?.close()
    resumeOrder.value = fresh
    rechargeVisible.value = true
  } catch {
    win?.close()
  }
}
function uploadVoucher(o: RechargeOrder) {
  resumeOrder.value = o
  rechargeVisible.value = true
}
/** 取消待支付订单（首充、未实名额度立即释放） */
function cancelOrder(o: RechargeOrder) {
  Modal.confirm({
    title: '取消订单？',
    content: `取消后订单 ${o.order_no} 将无法支付。如已付款，请勿取消。`,
    okText: '确认取消订单',
    cancelText: '暂不取消',
    onBeforeOk: async () => {
      try {
        await cancelRechargeOrder(o.order_no)
        Message.success('订单已取消')
        void loadOrders()
        return true
      } catch {
        void loadOrders()
        return false
      }
    },
  })
}
function cancelRefund(o: RechargeOrder) {
  const rf = o.active_refund
  if (!rf) return
  const after = rf.keys_paused === false ? '冻结的金额立即退回余额' : 'Key 立即恢复调用'
  const batch = rf.batch_no ? '同批次退款将一并取消，已进入财务审核的不可取消；' : ''
  Modal.confirm({
    title: '取消退款？',
    content: `取消退款单 ${rf.refund_no} 后，${batch}${after}，期限内可重新申请退款。`,
    okText: '确认取消退款',
    cancelText: '暂不取消',
    onBeforeOk: async () => {
      try {
        const r = await cancelRechargeRefund(rf.refund_no)
        const n = r.canceled_count ?? 1
        const what = n > 1 ? `已取消同一批 ${n} 笔退款` : '已取消退款'
        Message.success(rf.keys_paused === false ? `${what}，冻结的金额已退回余额` : `${what}，Key 已恢复调用`)
        refreshAll()
        return true
      } catch {
        refreshAll()
        return false
      }
    },
  })
}

function refundStageText(o: RechargeOrder): string {
  const rf = o.active_refund
  if (!rf) return ''
  if (rf.status === 'settling') {
    const keys = rf.keys_paused === false ? '，Key 照常调用' : ''
    return `等待在途结算（约 ${formatTime(rf.settle_wait_until, 'HH:mm')} 后计算可退金额${keys}）`
  }
  if (rf.status === 'reviewing') return `待财务审核（可退 ${formatMoney(rf.refundable_micros)}）`
  return REFUND_STAGE[rf.status] ?? rf.status
}

onMounted(async () => {
  await loadWallet()
  onTab(tab.value)
  const action = route.query.action
  if (action === 'recharge') openRecharge()
  if (action) {
    const q = { ...route.query }
    delete q.action
    void router.replace({ query: q })
  }
})
</script>

<template>
  <div class="st-page wallet">
    <PageHeader>
      <template #description>
        管理账户余额、充值、退款与账单。<router-link to="/help/billing" class="wl__help">计费细则</router-link>
      </template>
      <template #extra>
        <a-button type="primary" @click="openRecharge"><template #icon><icon-plus /></template>立即充值</a-button>
      </template>
    </PageHeader>

    <a-result v-if="loadError && !wallet" status="error" title="钱包读取失败" :subtitle="loadError">
      <template #extra><a-button type="primary" @click="loadWallet">重试</a-button></template>
    </a-result>

    <a-spin v-else :loading="loading" class="wallet__spin">
      <!-- 充过值、没绑邮箱的买家常驻提示（短信通知未接入，余额预警只能发站内信和邮件）；充值余额用到 0 或欠费时同样显示（emailTipShown） -->
      <a-alert v-if="emailTipShown" type="info" class="wallet__email-tip">
        当前账号未绑定邮箱，余额预警、Key 额度用尽只发站内信。绑定邮箱后可另发邮件提醒，避免调用因欠费中断。
        <template #action><a-button size="mini" type="primary" @click="router.push(BIND_EMAIL_TARGET)">绑定邮箱</a-button></template>
      </a-alert>
      <!-- 可用余额及构成一行说清；各状态提示仍在下方卡片里，一条不少 -->
      <!-- 口径与下方低余额表脚注一致：第三方挂牌只算充值余额，自营挂牌含赠送余额；限制措辞直接取 GIFT_TERMS，不另写简版 -->
      <div v-if="wallet" class="wallet__sum">
        <template v-if="!inArrears">
          <span class="wallet__sum-main">可用余额 <b class="st-num"><Money :value="availableBalance" /></b>（调用<Term k="自营" />挂牌）</span>
          <span>＝ 充值余额 <Money :value="wallet.cash_micros" /> ＋ <Term k="赠送余额" /> <Money :value="wallet.gift_micros" />；调用第三方挂牌只用充值余额 <Money :value="wallet.cash_micros" /></span>
          <span v-if="wallet.refund_settling" class="wallet__sum-warn">退款处理中<template v-if="(wallet.refunding_micros ?? 0) > 0"> <Money :value="wallet.refunding_micros" /></template>，等待在途结算期间 Key 暂停调用、余额暂不可用</span>
        </template>
        <!-- 欠费：金额与「充值后先抵欠款」只留在充值余额卡片的红字行里，这里不重复 -->
        <span v-else class="wallet__sum-main">可用余额 <b class="st-num"><Money :value="availableBalance" /></b>（已欠费，详见充值余额）</span>
      </div>
      <div class="wallet__cards st-m-cols-1">
        <!-- 充值余额 -->
        <div class="st-card wc" :class="{ 'is-debt': inArrears }">
          <div class="wc__head">
            <span class="wc__label">充值余额</span>
            <a-tag v-if="inArrears" size="small" class="st-tag st-tag--red">已欠费</a-tag>
            <a-tag v-else-if="lowBalance" size="small" class="st-tag st-tag--orange">余额偏低</a-tag>
          </div>
          <div class="wc__main">
            <span class="wc__value" :class="{ 'is-red': inArrears, 'is-orange': lowBalance && !inArrears }">
              <Money :value="wallet?.cash_micros ?? null" />
            </span>
          </div>
          <div v-if="(wallet?.cash_transferred_micros ?? 0) > 0" class="wc__line">其中收入转入 <Money :value="wallet?.cash_transferred_micros ?? null" />（不可退款）</div>
          <div v-if="wallet && refundAll && !refundAll.blocked && refundAll.total_micros > 0" class="wc__line">
            可退 <Money :value="refundAll.total_micros" />
            <template v-if="refundAll.disputed_micros > 0">（争议中 <Money :value="refundAll.disputed_micros" /> 暂不可退）</template>
            <a-link :disabled="wallet.outflow_frozen" class="wc__refund-all" @click="refundAllVisible = true">退回全部可退余额</a-link>
          </div>
          <div v-if="wallet && wallet.frozen_micros > 0" class="wc__line wc__line--warn">退款处理中 <Money :value="wallet.frozen_micros" />，期间不可用</div>
          <div v-if="wallet?.refund_settling" class="wc__line wc__line--warn">
            <template v-if="wallet.frozen_micros === 0 && (wallet.refunding_micros ?? 0) > 0">退款处理中 <Money :value="wallet.refunding_micros" />，</template>有退款在等待在途结算，期间 Key 暂停调用</div>
          <div v-if="inArrears" class="wc__line wc__line--danger">已欠费 <Money :value="wallet?.debt_micros ?? null" />，全部 Key 被拦截，充值后先抵欠款</div>
          <div v-if="wallet?.outflow_frozen" class="wc__line wc__line--warn">钱包余额核对中，退款暂不可申请</div>
          <div class="wc__line wc__alert">
            <template v-if="!alertEditing">
              余额预警：
              <template v-if="wallet?.alert_threshold_micros != null">低于 <Money :value="wallet.alert_threshold_micros" /> 时提醒</template>
              <template v-else>未设置</template>
              <a-tooltip content="修改预警线"><icon-edit class="wc__pen" @click="editAlert" /></a-tooltip>
            </template>
            <template v-else>
              低于
              <a-input v-model="alertInput" size="mini" placeholder="留空关闭" :error="!!alertError" style="width: 110px" @press-enter="saveAlert">
                <template #prefix>¥</template>
              </a-input>
              时提醒
              <a-button size="mini" type="primary" :loading="alertSaving" :disabled="!!alertError" @click="saveAlert">保存</a-button>
              <a-button size="mini" @click="alertEditing = false">取消</a-button>
            </template>
          </div>
          <div v-if="alertError" class="wc__err">{{ alertError }}</div>
          <div v-if="lowModelHint && !inArrears" class="wc__line wc__line--warn">
            余额偏低，部分模型的最大输出长度和并发数将受限
            <template v-if="lowModels && lowModels.length > 0">
              ——{{ lowBalanceSummary(lowModels) }}
              <a-link class="wc__low-toggle" @click="lowModelsOpen = !lowModelsOpen">{{ lowModelsOpen ? '收起' : '查看模型' }}</a-link>
            </template>
          </div>
          <div v-if="lowModelHint && !inArrears && lowModelsOpen && lowModels && lowModels.length > 0" class="wc__low">
            <div class="wc__low-row wc__low-row--head"><span>模型（近 30 天调用过）</span><span>低余额阈值</span><span>可用余额</span><span>调用次数</span></div>
            <div v-for="m in lowModels" :key="m.model_code" class="wc__low-row">
              <span class="wc__low-name" :title="m.model_code">{{ m.display_name || m.model_code }}</span>
              <span><Money :value="m.threshold_micros" /></span>
              <span><Money :value="m.available_micros" /><span v-if="m.self_operated" class="wc__auto">（含赠送）</span></span>
              <span>{{ m.calls_30d.toLocaleString() }}</span>
            </div>
            <div class="wc__low-foot">
              充值至阈值以上即恢复。
            </div>
          </div>
        </div>

        <!-- 赠送余额 -->
        <div class="st-card wc">
          <div class="wc__head">
            <span class="wc__label">赠送余额</span>
            <a-tooltip
              :content="`赠送余额${GIFT_TERMS}；调用自营挂牌时优先扣赠送余额，调用第三方挂牌只扣充值余额。`"
              position="top"
            >
              <icon-question-circle class="wc__q" />
            </a-tooltip>
          </div>
          <div class="wc__main">
            <span class="wc__value"><Money :value="wallet?.gift_micros ?? null" /></span>
          </div>
          <!-- 限制只在这里写一次（原来页顶一行、这里两行重复）；完整说法见右上角问号 -->
          <div class="wc__line">赠送余额{{ GIFT_TERMS }}</div>
          <!-- 兑换码、邀请好友 -->
          <div class="wc__line">
            <a-link @click="redeemVisible = true">兑换码兑换</a-link>
            <span class="wc__sep">·</span>
            <router-link to="/invite" class="wl__help">邀请好友得赠送余额</router-link>
          </div>
          <div v-if="(session.account?.trial_credit_micros ?? 0) > 0" class="wc__line">来源含注册时送的新用户体验额度 <Money :value="session.account?.trial_credit_micros ?? 0" /></div>
        </div>

      </div>
    </a-spin>

    <div class="st-card wallet__tabs">
      <a-tabs :active-key="tab" @change="onTab">
        <!-- 资金流水 -->
        <a-tab-pane key="tx" title="资金流水">
          <div class="wallet__filter">
            <a-select v-model="txFilter.account" placeholder="科目" allow-clear style="width: 150px">
              <a-option value="">全部科目</a-option>
              <a-option value="cash">充值余额</a-option>
              <a-option value="gift">赠送余额</a-option>
              <a-option value="frozen">退款处理中</a-option>
            </a-select>
            <a-select v-model="txFilter.type" placeholder="类型" allow-clear style="width: 170px">
              <a-option value="">全部类型</a-option>
              <a-optgroup v-for="g in BUY_TX_TYPE_OPTIONS" :key="g.group" :label="g.group">
                <a-option v-for="o in g.options" :key="o.value" :value="o.value">{{ o.label }}</a-option>
              </a-optgroup>
            </a-select>
            <a-range-picker v-model="txFilter.range" value-format="YYYY-MM-DD" style="width: 260px" />
            <span class="wallet__filter-gap" />
            <a-button type="primary" @click="queryTx">查询</a-button>
            <a-button @click="resetTx">重置</a-button>
            <a-button :loading="exporting === 'tx'" @click="exportTx">导出 CSV</a-button>
          </div>
          <a-alert v-if="tx.error" type="error" class="wallet__err">
            {{ tx.error }} <a-link @click="loadTx">重试</a-link>
          </a-alert>
          <!-- 列宽合计 1060，窄屏横向滚动；原来「备注」没定宽，1280 宽时被挤到 46px、竖排 -->
          <a-table
            :data="tx.items"
            :loading="tx.loading"
            row-key="id"
            :scroll="{ x: 1060 }"
            :pagination="{ current: tx.page, pageSize: tx.pageSize, total: tx.total, showTotal: true, showPageSize: true }"
            @page-change="(p: number) => { tx.page = p; loadTx() }"
            @page-size-change="(s: number) => { tx.pageSize = s; tx.page = 1; loadTx() }"
          >
            <template #columns>
              <a-table-column title="时间" :width="150">
                <template #cell="{ record }"><span class="st-num">{{ formatTime(record.created_at, 'YYYY-MM-DD HH:mm') }}</span></template>
              </a-table-column>
              <a-table-column title="类型" :width="110">
                <template #cell="{ record }">{{ TX_TYPE_LABEL[record.type] ?? record.type }}</template>
              </a-table-column>
              <a-table-column title="科目" :width="130">
                <template #cell="{ record }">{{ accountLabel(record.book, record.account) }}</template>
              </a-table-column>
              <a-table-column title="金额" align="right" :width="130">
                <template #cell="{ record }"><Money :value="record.amount_micros" signed /></template>
              </a-table-column>
              <a-table-column title="变动后余额" align="right" :width="130">
                <template #cell="{ record }"><Money :value="record.balance_after_micros" /></template>
              </a-table-column>
              <a-table-column title="关联单号" :width="230">
                <template #cell="{ record }">
                  <a-link v-if="txLink(record)" class="st-num" @click="router.push(txLink(record)!)">{{ record.ref_no }}</a-link>
                  <span v-else class="st-num">{{ record.ref_no || '—' }}</span>
                </template>
              </a-table-column>
              <a-table-column title="备注" :width="180">
                <template #cell="{ record }"><span class="wallet__remark">{{ record.remark || '—' }}</span></template>
              </a-table-column>
            </template>
            <template #empty>
              <EmptyState compact title="暂无资金流水" />
            </template>
          </a-table>
        </a-tab-pane>

        <!-- 充值记录 -->
        <a-tab-pane key="orders" title="充值记录">
          <div class="wallet__filter">
            <a-select v-model="ordersFilter" placeholder="状态" allow-clear style="width: 150px" @change="() => { orders.page = 1; loadOrders() }">
              <a-option value="">全部状态</a-option>
              <a-option v-for="o in ORDER_STATUS_OPTIONS" :key="o.value" :value="o.value">{{ o.label }}</a-option>
            </a-select>
            <span class="wallet__filter-gap" />
            <a-button @click="loadOrders"><template #icon><icon-refresh /></template>刷新</a-button>
            <a-button :loading="exporting === 'orders'" @click="exportOrders">导出 CSV</a-button>
          </div>
          <a-alert v-if="orders.error" type="error" class="wallet__err">
            {{ orders.error }} <a-link @click="loadOrders">重试</a-link>
          </a-alert>
          <a-table
            :data="orders.items"
            :loading="orders.loading"
            row-key="order_no"
            :pagination="{ current: orders.page, pageSize: orders.pageSize, total: orders.total, showTotal: true, showPageSize: true }"
            @page-change="(p: number) => { orders.page = p; loadOrders() }"
            @page-size-change="(s: number) => { orders.pageSize = s; orders.page = 1; loadOrders() }"
          >
            <template #columns>
              <a-table-column title="时间" :width="170">
                <template #cell="{ record }"><span class="st-num">{{ formatTime(record.created_at, 'YYYY-MM-DD HH:mm') }}</span></template>
              </a-table-column>
              <a-table-column title="订单号" :width="250">
                <template #cell="{ record }"><CopyText :text="record.order_no" /></template>
              </a-table-column>
              <a-table-column title="金额" align="right" :width="120">
                <template #cell="{ record }">
                  <Money :value="record.amount_micros" />
                  <div v-if="record.gift_amount_micros > 0" class="wallet__mini">赠 <Money :value="record.gift_amount_micros" /></div>
                </template>
              </a-table-column>
              <a-table-column title="支付方式" :width="100">
                <template #cell="{ record }">{{ CHANNEL_LABEL[record.channel] ?? record.channel }}</template>
              </a-table-column>
              <a-table-column title="状态" :width="260">
                <template #cell="{ record }">
                  <StatusTag
                    kind="recharge"
                    :value="tagValue('recharge', record.status)"
                    :prev-status="record.status === 'abnormal' ? tagValue('recharge', record.display_status) : null"
                  />
                  <div v-if="record.refunded_micros > 0 && record.status !== 'refunding'" class="wallet__mini">已退 <Money :value="record.refunded_micros" /></div>
                  <div v-if="record.active_refund" class="wallet__mini wallet__mini--warn">{{ refundStageText(record) }}</div>
                  <div v-if="record.channel === 'offline' && record.status === 'pending'" class="wallet__mini">
                    {{ record.voucher_submitted ? '凭证已提交，待财务核对到账' : '待上传转账凭证' }}
                  </div>
                </template>
              </a-table-column>
              <a-table-column title="操作" :width="200">
                <template #cell="{ record }">
                  <a-space :size="4" wrap>
                    <template v-if="record.status === 'pending' || record.status === 'abnormal'">
                      <a-link v-if="record.channel !== 'offline' && record.status === 'pending'" @click="continuePay(record)">继续支付</a-link>
                      <a-link v-if="record.channel === 'offline'" @click="uploadVoucher(record)">{{ record.voucher_submitted ? '重新上传凭证' : '上传凭证' }}</a-link>
                      <a-link v-if="record.can_cancel" status="danger" @click="cancelOrder(record)">取消订单</a-link>
                    </template>
                    <a-tooltip v-if="record.can_refund" :content="wallet?.outflow_frozen ? '钱包余额核对中，暂不能申请退款' : ''" :disabled="!wallet?.outflow_frozen">
                      <a-link :disabled="!!wallet?.outflow_frozen" @click="openRefund(record)">申请退款</a-link>
                    </a-tooltip>
                    <a-link v-if="record.active_refund?.status === 'settling'" status="danger" @click="cancelRefund(record)">取消退款</a-link>
                    <span v-if="!record.can_refund && !record.active_refund && record.status !== 'pending' && record.status !== 'abnormal'" class="wallet__mini">—</span>
                  </a-space>
                </template>
              </a-table-column>
            </template>
            <template #empty>
              <EmptyState compact title="暂无充值记录">
                <a-button type="primary" @click="openRecharge">立即充值</a-button>
              </EmptyState>
            </template>
          </a-table>
        </a-tab-pane>

        <!-- 账单与开票 -->
        <a-tab-pane key="bills" title="账单与发票">
          <BillsTab v-if="tab === 'bills'" />
        </a-tab-pane>
      </a-tabs>
    </div>

    <p class="wallet__foot">
      余额仅用于本平台消费，不可转让、不可取现；充值所得的未消耗余额可申请原路退款；赠送余额和由卖出收入转入的余额不可退款。
      <a-link href="/agreements/recharge" target="_blank">《充值协议》</a-link>
    </p>

    <RechargeModal
      v-model:visible="rechargeVisible"
      :resume-order="resumeOrder"
      @paid="refreshAll"
      @changed="() => { if (orders.loaded) loadOrders() }"
    />
    <RefundModal v-model:visible="refundVisible" :order="refundOrder" @done="refreshAll" />
    <RefundAllModal v-model:visible="refundAllVisible" @done="refreshAll" />
    <RedeemModal v-model:visible="redeemVisible" @done="refreshAll" @recharge="redeemVisible = false; openRecharge()" />
  </div>
</template>

<style scoped>
.wallet__spin { display: block; }
.wl__help { color: var(--st-primary-fill); }
.wallet__sum { display: flex; flex-wrap: wrap; align-items: baseline; gap: 4px 8px; margin-bottom: 12px; font-size: 13px; color: var(--st-text-2); }
.wallet__sum-main { color: var(--st-text-1); }
.wallet__sum-note { font-size: 12px; color: var(--st-text-3); }
.wallet__cards { display: grid; grid-template-columns: 3fr 2fr; gap: 16px; }
.wc { display: flex; flex-direction: column; gap: 6px; min-height: 104px; }
.wc.is-debt { border-color: var(--st-danger-light); }
.wc__head { display: flex; align-items: center; gap: 6px; }
.wc__label { font-size: 12px; color: var(--st-text-3); }
.wc__q { color: var(--st-text-4); cursor: help; }
.wc__main { display: flex; align-items: center; gap: 12px; margin: 2px 0 4px; }
.wc__value { font-size: 22px; font-family: var(--st-mono); flex: 1; }
.wc__value.is-red { color: var(--st-danger); }
.wc__value.is-orange { color: var(--st-warning); }
.wc__line { font-size: 12px; color: var(--st-text-3); display: flex; align-items: center; gap: 4px; flex-wrap: wrap; }
.wc__line--warn { color: var(--st-warning); }
.wc__line--danger { color: var(--st-danger); }
.wc__alert { gap: 6px; }
.wc__pen { cursor: pointer; color: var(--st-primary-active); }
.wc__auto { font-size: 12px; color: var(--st-text-3); margin-left: 4px; }
.wc__refund-all { margin-left: 8px; font-size: 12px; }
.wc__err { font-size: 12px; color: var(--st-danger); }
.wc__low-toggle { font-size: 12px; }
.wc__low { margin-top: 6px; padding: 8px 10px; border-radius: 4px; background: var(--st-bg-page); font-size: 12px; }
.wc__low-row { display: grid; grid-template-columns: minmax(0, 2fr) 1fr 1fr 70px; gap: 8px; padding: 3px 0; color: var(--st-text-2); }
.wc__low-row--head { color: var(--st-text-3); }
.wc__low-name { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.wc__low-foot { margin-top: 4px; color: var(--st-text-3); line-height: 1.6; }
.wallet__tabs { padding-top: 8px; }
.wallet__filter { display: flex; align-items: center; gap: 8px; margin-bottom: 12px; flex-wrap: wrap; }
.wallet__filter-gap { flex: 1; }
.wallet__err { margin-bottom: 12px; }
.wallet__email-tip { margin-bottom: 12px; }
.wallet__mini { font-size: 12px; color: var(--st-text-3); line-height: 18px; }
.wallet__mini--warn { color: var(--st-warning); }
.wallet__remark { font-size: 13px; color: var(--st-text-2); }
.wallet__foot { font-size: 12px; color: var(--st-text-3); margin: 0; }
.wc__sep { margin: 0 6px; color: var(--color-text-4); }
.wallet__sum-warn { color: var(--st-warning); }
</style>
