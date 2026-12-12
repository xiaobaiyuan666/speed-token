<script setup lang="ts">
/**
 * 充值订单（财务、超管）。
 * 页签：全部 / 异常待处理（补单、原路退回；重复支付待退回）/ 对公待入账（确认入账 → 双人复核）/ 退款审核。
 * 地址栏 ?tab=abnormal&sub=duplicates 进「异常待处理 › 重复支付」，?tab=offline&sub=offline_review 进「对公待入账 › 待复核」，
 * ?tab=refunds&status=reviewing 进「退款审核」（待办直达；旧地址 ?status=abnormal&view=duplicates 仍认）。
 * 调账不在本页，在用户详情（财务发起、超管复核）。
 * ?handoff=open 只看有未处理「转人工」的订单（财务待办「充值单转人工」直达）；订单筛选加「支付时间」。
 * 单管理员模式下对公「确认入账」一步入账，没有「待复核」子页签（存量由系统处理）；「转人工」改称「标记跟进」，
 * 只作订单上的「跟进中」标记、不进待办；退款页签改称「退款需人工处理」，只有系统判过要人办的才在这里，原因列在最前。
 * 用户详情「相关记录」带 ?user=usr_… 进来时，订单筛选与退款筛选都预填该用户；退款页签没带 ?status= 时看全部状态。
 * 退款页签写明「退款须由用户在钱包发起」，后台不能代用户发起原路退款（调账进余额，不会原路退回）。
 */
import TabCount from '@/components/TabCount.vue'
import { listCounts } from '@/api/admin/list-counts'
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import CopyText from '@/components/CopyText.vue'
import AutoTag from '@/components/AutoTag.vue'
import {
  approveRechargeRefund,
  getAdminRechargeRefund,
  listAdminRechargeOrders,
  listAdminRechargeRefunds,
  rejectOffline,
  rejectRechargeRefund,
  type AdminRechargeOrder,
  type AdminRechargeRefund,
  type AdminRechargeStatus,
  type PayChannel,
  type RechargeTab,
  type RefundStatus,
} from '@/api/admin/recharge'
import { formatTime } from '@/utils/format'
import { useAdminSessionStore } from '@/stores/admin-session'
import { statusOptions } from '@/utils/status'
import { dateRangeQuery, fourEyesText, overWorkdays, PAY_CHANNEL, REFUND_STATUS, toastErr, up, waited } from './admin2/helpers'
import { usePaged } from './admin2/usePaged'
import LabelTag from './admin2/LabelTag.vue'
import FileLink from './admin2/FileLink.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import RepairModal from './RechargeOrders/RepairModal.vue'
import OfflineConfirmModal from './RechargeOrders/OfflineConfirmModal.vue'
import OrderDrawer from './RechargeOrders/OrderDrawer.vue'
import { selectionMismatch, selectionTotal, syncSelection, type OfflineSnap } from './RechargeOrders/offline-selection'
import { frequentRefund, paidRangeQuery } from './RechargeOrders/refund-detail'
import RefundDrawer from './RechargeOrders/RefundDrawer.vue'
import DuplicatesPanel from './RechargeOrders/DuplicatesPanel.vue'
import { queryStr, useQueryTab } from '@/utils/route-query'
import { useDrawerId } from '@/utils/drawer-id'
import BatchBar from '@/components/BatchBar.vue'
import BatchModal from '@/components/BatchModal.vue'
import { BATCH_MAX } from '@/api/admin/batch'
import { batchReviewOffline } from '@/api/admin/recharge'
import { downloadFile } from '@/utils/download'
import { exportFileName, exportUrl } from '@/utils/export-url'
import { useRowClick } from '@/composables/row-click'
import { useAutoQuery } from '@/composables/auto-query'

const TABS = ['all', 'abnormal', 'offline', 'refunds'] as const
type Tab = (typeof TABS)[number]
const route = useRoute()
// 地址栏：?tab=all|abnormal|offline|refunds；异常页签 ?sub=orders|duplicates，对公页签 ?sub=offline_pending|offline_review，
// 退款页签 ?status=（待办直达）。兼容旧地址 ?status=abnormal、?view=duplicates。
const legacyTab = (): Tab => (route.query.status === 'abnormal' ? 'abnormal' : 'all')
const tab = useQueryTab<Tab>(TABS, legacyTab, { clear: ['sub', 'status', 'view', 'handoff', 'id'] })
const qSub = queryStr(route.query.sub) || queryStr(route.query.view)
/** 异常待处理里看订单还是重复支付 */
const abnormalView = ref<'orders' | 'duplicates'>(qSub === 'duplicates' ? 'duplicates' : 'orders')
const dupCount = ref<number | null>(null)
const offlineSub = ref<'offline_pending' | 'offline_review'>(qSub === 'offline_review' ? 'offline_review' : 'offline_pending')

const counts = reactive<{ abnormal: number | null; offline: number | null; review: number | null; refunds: number | null }>({
  abnormal: null,
  offline: null,
  review: null,
  refunds: null,
})

// ---- 订单列表 ----
const qUser = queryStr(route.query.user).startsWith('usr_') ? queryStr(route.query.user) : ''
const filters = reactive<{ q: string; channel: PayChannel | ''; status: AdminRechargeStatus | ''; range: string[]; paidRange: string[]; handoff: boolean }>({
  q: qUser,
  channel: '',
  status: '',
  range: [],
  paidRange: [],
  handoff: tab.value === 'all' && queryStr(route.query.handoff) === 'open',
})
const orderTab = computed<RechargeTab>(() => (tab.value === 'abnormal' ? 'abnormal' : tab.value === 'offline' ? offlineSub.value : 'all'))

/** 订单列表与导出共用的筛选（导出与列表同一套参数） */
const orderQuery = () => ({
  tab: orderTab.value,
  q: filters.q.trim() || undefined,
  channel: filters.channel || undefined,
  status: tab.value === 'all' ? filters.status || undefined : undefined,
  ...dateRangeQuery(filters.range),
  ...paidRangeQuery(filters.paidRange),
  handoff: tab.value === 'all' && filters.handoff ? ('open' as const) : undefined,
})
const orders = usePaged<AdminRechargeOrder>((pq) => listAdminRechargeOrders({ ...pq, ...orderQuery() }))

/* 导出 CSV（按当前筛选；服务端先写审计再出文件，单次上限 10 万行） */
const exportingOrders = ref(false)
async function exportOrders() {
  exportingOrders.value = true
  try {
    await downloadFile(exportUrl('/api/admin/recharge-orders/export', orderQuery()), exportFileName('充值订单_管理端'))
  } finally {
    exportingOrders.value = false
  }
}

// ---- 对公入账批量复核 ----
// 只在「待复核」里开放、只批量通过；登记到账金额与订单金额不一致的不能批量，单笔超过 offline_batch_review_max（默认 5 万元）的后端整批拒绝。
const offSel = ref<string[]>([])
const offBatch = ref(false)
const canBatchReview = computed(() => tab.value === 'offline' && offlineSub.value === 'offline_review')
// 勾选跨页保留：按订单号记下勾选时的金额，合计与金额不一致按全部已选的算，不只算当前页。
const offSnap = ref(new Map<string, OfflineSnap>())
watch([offSel, () => orders.items.value], () => {
  offSnap.value = syncSelection(offSnap.value, offSel.value, orders.items.value)
  if (offSnap.value.size !== offSel.value.length) offSel.value = [...offSnap.value.keys()]
})
const offTotal = computed(() => selectionTotal(offSnap.value))
const offMismatch = computed(() => selectionMismatch(offSnap.value))
const doOffBatch = (note: string) => batchReviewOffline({ ids: [...offSnap.value.keys()], note: note || undefined, confirm_total_micros: offTotal.value })
function onOffBatchDone() {
  offSel.value = []
  orders.load()
  loadCounts()
}

// ---- 退款列表 ----
const qStatus = tab.value === 'refunds' ? queryStr(route.query.status) : ''
const refundStatus = ref<RefundStatus | ''>(qStatus && qStatus in REFUND_STATUS ? (qStatus as RefundStatus) : qUser ? '' : 'reviewing')
const refundFilter = reactive({ no: '', keyword: qUser })
const refunds = usePaged<AdminRechargeRefund>((pq) => {
  // 单号：RF 开头按退款单号、其他按原订单号；关键字：手机号 / 尾号 / 企业名称 / usr_ 用户 ID
  const no = refundFilter.no.trim()
  const kw = refundFilter.keyword.trim()
  const isUser = /^usr_[0-9a-z]+$/i.test(kw)
  return listAdminRechargeRefunds({
    ...pq,
    status: refundStatus.value || undefined,
    refund_no: no && /^RF/i.test(no) ? no : undefined,
    order_no: no && !/^RF/i.test(no) ? no : undefined,
    user_id: isUser ? kw : undefined,
    keyword: kw && !isUser ? kw : undefined,
  })
})

const statusOpts = statusOptions('rechargeAdmin').map((o) => ({ label: o.label, value: o.value.toLowerCase() }))
const channelOpts = Object.entries(PAY_CHANNEL).map(([value, label]) => ({ value, label }))
const refundStatusOpts = Object.entries(REFUND_STATUS).map(([value, d]) => ({ value, label: d.label }))

/** 页签数字一次取齐（GET /admin/list-counts，口径同各列表） */
async function loadCounts() {
  const c = await listCounts({
    abnormal: ['/admin/recharge-orders', { tab: 'abnormal' }],
    offline: ['/admin/recharge-orders', { tab: 'offline_pending' }],
    review: ['/admin/recharge-orders', { tab: 'offline_review' }],
    refunds: ['/admin/recharge-refunds', { status: 'reviewing' }],
    dup: ['/admin/recharge-returns', { kind: 'duplicate', status: 'open' }],
  })
  Object.assign(counts, { abnormal: c.abnormal, offline: c.offline, review: c.review, refunds: c.refunds })
  dupCount.value = c.dup
}

function refresh() {
  if (tab.value === 'refunds') refunds.reload()
  else orders.reload()
}
function onTabChange(k: string | number) {
  tab.value = k as Tab
  refresh()
}
function resetFilters() {
  Object.assign(filters, { q: '', channel: '', status: '', range: [], paidRange: [], handoff: false })
  orders.reload()
  ordersQuery.sync()
}
function afterChange() {
  refresh()
  loadCounts()
}

// ---- 弹窗与抽屉 ----
const current = ref<AdminRechargeOrder | null>(null)
const drawerVisible = ref(false)
const repairVisible = ref(false)
const confirmVisible = ref(false)
const rejectVisible = ref(false)

function openDetail(o: AdminRechargeOrder) {
  current.value = o
  drawerVisible.value = true
}
function openRepair(o: AdminRechargeOrder) {
  current.value = o
  repairVisible.value = true
}
function openConfirm(o: AdminRechargeOrder) {
  current.value = o
  confirmVisible.value = true
}
function openReject(o: AdminRechargeOrder) {
  current.value = o
  confirmVisible.value = false
  rejectVisible.value = true
}
function onOrderChanged(o: AdminRechargeOrder) {
  current.value = o
  afterChange()
}
async function doRejectOffline(reason: string) {
  if (!current.value) return
  try {
    const o = await rejectOffline(current.value.order_no, { reason }, { silent: true })
    Message.success('已驳回，订单关闭；请线下原路退回款项')
    current.value = o
    drawerVisible.value = false
    afterChange()
  } catch (e) {
    toastErr(e)
    throw e
  }
}

const currentRefund = ref<AdminRechargeRefund | null>(null)
const refundDrawer = ref(false)
const refundRejectVisible = ref(false)
function openRefund(f: AdminRechargeRefund) {
  currentRefund.value = f
  refundDrawer.value = true
}
function onRefundChanged(f: AdminRechargeRefund) {
  currentRefund.value = f
  afterChange()
}
// 链接直达：订单页签 ?id=RC…（订单号），退款审核页签 ?id=rcr_… 或 ?id=RF…（退款单号，运行监控的自动处理对象编号）；不在当前页时按编号取
async function openOrderByNo(no: string) {
  try {
    const o = orders.items.value.find((x) => x.order_no === no) ?? (await listAdminRechargeOrders({ tab: 'all', q: no, page_size: 1 })).items?.find((x) => x.order_no === no)
    if (o) openDetail(o)
    else Message.warning('没有找到这笔充值订单')
  } catch {
    /* http 已提示 */
  }
}
async function openRefundById(id: string) {
  try {
    if (id.startsWith('RF')) {
      // 退款单号：详情接口只认 rcr_ 编号，按退款单号在列表里查（不限状态）
      const f =
        refunds.items.value.find((x) => x.refund_no === id) ?? (await listAdminRechargeRefunds({ refund_no: id, page_size: 1 })).items?.find((x) => x.refund_no === id)
      if (f) openRefund(f)
      else Message.warning('没有找到这笔退款')
      return
    }
    openRefund(refunds.items.value.find((x) => x.id === id) ?? (await getAdminRechargeRefund(id)))
  } catch {
    /* http 已提示 */
  }
}
useDrawerId({ visible: () => drawerVisible.value, id: () => current.value?.order_no, open: openOrderByNo, prefixes: ['RC'], active: () => tab.value !== 'refunds' })
useDrawerId({ visible: () => refundDrawer.value, id: () => currentRefund.value?.id, open: openRefundById, prefixes: ['rcr_', 'RF'], active: () => tab.value === 'refunds' })
const refundBusy = ref('')
async function quickApprove(f: AdminRechargeRefund) {
  refundBusy.value = f.id
  try {
    await approveRechargeRefund(f.id, { silent: true })
    Message.success('已通过，正在原路退回')
    afterChange()
  } catch (e) {
    toastErr(e)
  } finally {
    refundBusy.value = ''
  }
}
function openRefundReject(f: AdminRechargeRefund) {
  currentRefund.value = f
  refundRejectVisible.value = true
}
async function doRefundReject(reason: string) {
  if (!currentRefund.value) return
  try {
    await rejectRechargeRefund(currentRefund.value.id, { reason }, { silent: true })
    Message.success('已驳回退款申请')
    afterChange()
  } catch (e) {
    toastErr(e)
    throw e
  }
}
const refundBlocked = (f: AdminRechargeRefund) => !!f.has_open_dispute || (f.debt_micros ?? 0) > 0

onMounted(() => {
  // 待办直达 ?tab=refunds 时要加载退款单（原来只加载订单，退款页签打开是空的）
  refresh()
  loadCounts()
})
const session = useAdminSessionStore()
/** 网银流水导入来源（bank_import:批次#行号）显示为「网银流水导入（第 N 行）」 */
function confirmSourceText(src: string): string {
  if (!src.startsWith('bank_import:')) return ''
  const m = /#(\d+)$/.exec(src)
  return m ? `网银流水导入（第 ${m[1]} 行）` : '网银流水导入'
}
/** 整行点开详情 */
const rowClick = useRowClick((r: any) => openDetail(r))
/** 整行点开详情 */
const refundRowClick = useRowClick((r: any) => openRefund(r))
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const ordersQuery = useAutoQuery({ instant: () => [filters.channel, filters.status, filters.range, filters.paidRange, filters.handoff], text: () => [filters.q], run: () => orders.reload() })
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const refundsQuery = useAutoQuery({ instant: () => [refundStatus.value], text: () => [refundFilter.no, refundFilter.keyword], run: () => refunds.reload() })
</script>

<template>
  <div class="st-page">
    <PageHeader description="补单、对公转账确认入账、退款人工处理。" :help="fourEyesText('对公转账入账由经办提交、另一人复核（双人复核）。所有入账、补单、退款操作写审计日志。', '对公转账确认即入账。所有入账、补单、退款操作写审计日志。')" />

    <div class="st-card">
      <a-tabs :active-key="tab" @change="onTabChange">
        <a-tab-pane key="all" title="全部" />
        <a-tab-pane key="abnormal">
          <template #title>异常待处理 <TabCount :count="counts.abnormal" /></template>
        </a-tab-pane>
        <a-tab-pane key="offline">
          <template #title>对公待入账 <TabCount :count="(counts.offline ?? 0) + (counts.review ?? 0)" /></template>
        </a-tab-pane>
        <a-tab-pane key="refunds">
          <template #title>退款需人工处理 <TabCount :count="counts.refunds" /></template>
        </a-tab-pane>
      </a-tabs>

      <!-- 订单类页签 -->
      <template v-if="tab !== 'refunds'">
        <div v-if="tab === 'offline'" class="ro-sub">
          <a-radio-group v-model="offlineSub" type="button" @change="offSel = []; orders.reload()">
            <a-radio value="offline_pending">待入账<TabCount :count="counts.offline" /></a-radio>
            <a-radio v-if="!session.singleAdmin || counts.review" value="offline_review">待复核<TabCount :count="counts.review" /></a-radio>
          </a-radio-group>
          <span class="ro-sub__tip">{{ fourEyesText('对公转账入账一律双人复核：经办提交后，由另一名财务或超管在「待复核」确认后才入账。', '核对银行到账后点「确认入账」即入账；导入网银流水时订单号、金额、户名都对上的由系统直接入账。') }}</span>
        </div>
        <div v-if="tab === 'abnormal'" class="ro-sub">
          <a-radio-group v-model="abnormalView" type="button">
            <a-radio value="orders">异常订单<TabCount :count="counts.abnormal" /></a-radio>
            <a-radio value="duplicates">重复支付待退回<TabCount :count="dupCount" /></a-radio>
          </a-radio-group>
          <span v-if="abnormalView === 'orders'" class="ro-sub__tip">支付成功但未正常入账，或金额、状态不一致的订单。</span>
        </div>
        <DuplicatesPanel v-if="tab === 'abnormal' && abnormalView === 'duplicates'" @changed="loadCounts" />
        <template v-else>
        <a-form :model="filters" layout="inline" class="ro-filter" @submit="ordersQuery.flush()" @keydown.enter="ordersQuery.flush()">
          <a-form-item label="搜索">
            <a-input v-model="filters.q" allow-clear placeholder="订单号 / 流水号 / 手机号 / 用户 ID" style="width: 260px" />
          </a-form-item>
          <a-form-item v-if="tab === 'all'" label="支付方式">
            <a-select v-model="filters.channel" :options="channelOpts" allow-clear placeholder="全部" style="width: 130px" />
          </a-form-item>
          <a-form-item v-if="tab === 'all'" label="状态">
            <a-select v-model="filters.status" :options="statusOpts" allow-clear placeholder="全部" style="width: 130px" />
          </a-form-item>
          <a-form-item label="创建时间">
            <a-range-picker v-model="filters.range" value-format="YYYY-MM-DD" style="width: 240px" />
          </a-form-item>
          <a-form-item label="支付时间">
            <a-range-picker v-model="filters.paidRange" value-format="YYYY-MM-DD" style="width: 240px" />
          </a-form-item>
          <a-form-item v-if="tab === 'all'">
            <a-checkbox v-model="filters.handoff">{{ fourEyesText('只看转人工未处理', '只看跟进中') }}</a-checkbox>
          </a-form-item>
          <a-form-item>
            <a-space>
              <a-button @click="resetFilters">重置</a-button>
              <a-button :loading="exportingOrders" @click="exportOrders">导出 CSV</a-button>
            </a-space>
          </a-form-item>
        </a-form>

        <!-- 全部 / 异常 -->
        <a-table :row-class="rowClick.rowClass" @row-click="rowClick.onRowClick" size="small"
          v-if="tab !== 'offline'"
          row-key="order_no"
          :data="orders.items.value"
          :loading="orders.loading.value"
          :pagination="orders.pager"
          :scroll="{ x: 1180 }"
          @page-change="orders.onPageChange"
          @page-size-change="orders.onPageSizeChange"
        >
          <template #columns>
            <a-table-column title="订单号" :width="210">
              <template #cell="{ record }"><CopyText :text="record.order_no" /></template>
            </a-table-column>
            <a-table-column title="用户" :width="170">
              <template #cell="{ record }">
                <div>{{ record.enterprise_name || record.user_phone_masked }}</div>
                <div class="ro-sub2">{{ record.enterprise_name ? record.user_phone_masked + ' · ' : '' }}{{ record.user_id }}</div>
              </template>
            </a-table-column>
            <a-table-column title="金额" align="right" :width="120">
              <template #cell="{ record }">
                <Money :value="record.amount_micros" />
                <div v-if="record.paid_amount_micros !== null && record.paid_amount_micros !== record.amount_micros" class="ro-warn">实收 <Money :value="record.paid_amount_micros" /></div>
              </template>
            </a-table-column>
            <!-- 支付方式与渠道流水号合成一列 -->
            <a-table-column title="支付方式 / 渠道流水号" :width="220">
              <template #cell="{ record }">
                <div>{{ PAY_CHANNEL[record.channel] ?? record.channel }}</div>
                <div class="ro-sub2 st-num ro-mono">{{ record.channel_trade_no || '—' }}</div>
              </template>
            </a-table-column>
            <a-table-column title="状态" :width="130">
              <template #cell="{ record }">
                <StatusTag kind="rechargeAdmin" :value="up(record.status)" />
                <div v-if="record.confirm_pending" class="ro-warn">入账待复核</div>
                <div v-else-if="record.abnormal_reason" class="ro-sub2">{{ record.abnormal_reason }}</div>
                <div v-if="record.abnormal_auto_note && record.status === 'abnormal'" class="ro-sub2">系统：{{ record.abnormal_auto_note }}</div>
                <a-tooltip v-if="record.handoff" :content="`${record.handoff.created_by}：${record.handoff.note}`">
                  <a-tag size="small" class="st-tag st-tag--orange">{{ fourEyesText('转人工', '跟进中') }}</a-tag>
                </a-tooltip>
              </template>
            </a-table-column>
            <a-table-column title="创建时间 / 支付时间" :width="160">
              <template #cell="{ record }">
                <div>{{ formatTime(record.created_at) }}</div>
                <div class="ro-sub2">{{ formatTime(record.paid_at) }}</div>
              </template>
            </a-table-column>
            <a-table-column title="操作" :width="170" fixed="right">
              <template #cell="{ record }">
                <a-space :size="4">
                  <a-button type="text" size="small" @click="openDetail(record)">详情</a-button>
                  <a-button v-if="record.status === 'abnormal'" type="text" size="small" @click="openRepair(record)">补单</a-button>
                  <a-button v-if="record.channel === 'offline' && record.status === 'pending' && !record.confirm_pending" type="text" size="small" @click="openConfirm(record)">确认入账</a-button>
                  <a-button v-if="record.confirm_pending" type="text" size="small" @click="openDetail(record)">复核</a-button>
                  <a-button v-if="record.handoff && record.status !== 'abnormal'" type="text" size="small" @click="openDetail(record)">跟进</a-button>
                </a-space>
              </template>
            </a-table-column>
          </template>
          <template #empty>
            <EmptyState v-if="orders.error.value" title="加载失败" description="请检查网络后重试"><a-button @click="orders.load()">重试</a-button></EmptyState>
            <EmptyState v-else :title="tab === 'abnormal' ? '没有异常待处理的订单' : '没有符合条件的订单'" compact />
          </template>
        </a-table>

        <!-- 对公待入账 -->
        <template v-else>
        <!-- 批量复核通过：合成一个入口：跨页勾选、显示合计、金额不一致或超上限的不能批量 -->
        <BatchBar
          v-if="canBatchReview"
          :count="offSel.length"
          :total-micros="offTotal"
          :hint="offMismatch.length ? `有 ${offMismatch.length} 笔登记到账金额与订单金额不一致，要逐笔核对回单` : '逐笔核对到账金额、户名、流水号后勾选；每笔记你为复核人。经办人（含导入网银流水的人）不能复核自己的单'"
          @clear="offSel = []"
        >
          <a-button size="small" type="primary" :disabled="offSel.length > BATCH_MAX || offMismatch.length > 0" @click="offBatch = true">批量复核通过</a-button>
        </BatchBar>
        <a-table size="small"
          v-model:selected-keys="offSel"
          :row-selection="canBatchReview ? { type: 'checkbox', showCheckedAll: true } : undefined"
          row-key="order_no"
          :data="orders.items.value"
          :loading="orders.loading.value"
          :pagination="orders.pager"
          :scroll="{ x: 1200 }"
          @page-change="orders.onPageChange"
          @page-size-change="orders.onPageSizeChange"
        >
          <template #columns>
            <a-table-column title="订单号" :width="200">
              <template #cell="{ record }"><CopyText :text="record.order_no" /></template>
            </a-table-column>
            <a-table-column title="企业名称" :width="180">
              <template #cell="{ record }">
                <div>{{ record.enterprise_name || '未企业实名' }}</div>
                <div class="ro-sub2">{{ record.user_phone_masked }} · {{ record.user_id }}</div>
              </template>
            </a-table-column>
            <a-table-column title="申报金额" align="right" :width="110">
              <template #cell="{ record }"><Money :value="record.amount_micros" /></template>
            </a-table-column>
            <a-table-column title="备注码" :width="140">
              <template #cell="{ record }"><span class="st-num ro-mono">{{ record.transfer_remark || '—' }}</span></template>
            </a-table-column>
            <a-table-column title="转账凭证" :width="80">
              <template #cell="{ record }"><FileLink :file-key="record.voucher_key" :file-keys="record.voucher_keys" /></template>
            </a-table-column>
            <a-table-column title="提交时间 / 已等待" :width="160">
              <template #cell="{ record }">
                <div>{{ formatTime(record.voucher_submitted_at || record.created_at) }}</div>
                <div :class="overWorkdays(record.voucher_submitted_at || record.created_at, 1) ? 'ro-danger' : 'ro-sub2'">
                  已等待 {{ waited(record.voucher_submitted_at || record.created_at) }}
                </div>
              </template>
            </a-table-column>
            <a-table-column v-if="offlineSub === 'offline_review'" title="待复核参数" :width="200">
              <template #cell="{ record }">
                <template v-if="record.confirm_payload">
                  <div>到账 <Money :value="record.confirm_payload.amount_micros" /> · {{ record.confirm_payload.arrived_on }}</div>
                  <div v-if="!session.singleAdmin" class="ro-sub2">经办 {{ record.confirmed_by }}</div>
                  <div v-if="record.confirm_source" class="ro-sub2"><AutoTag :label="fourEyesText('导入网银流水配上的对公充值自动生成经办记录（复核仍需第二人）', '导入网银流水配上的对公充值自动生成经办记录（复核通过后入账）')" /> {{ confirmSourceText(record.confirm_source) }}</div>
                </template>
              </template>
            </a-table-column>
            <a-table-column title="操作" :width="130" fixed="right">
              <template #cell="{ record }">
                <a-space :size="4">
                  <template v-if="offlineSub === 'offline_pending'">
                    <a-button type="text" size="small" @click="openConfirm(record)">确认入账</a-button>
                    <a-button type="text" size="small" status="danger" @click="openReject(record)">驳回</a-button>
                  </template>
                  <a-button v-else type="text" size="small" @click="openDetail(record)">复核</a-button>
                </a-space>
              </template>
            </a-table-column>
          </template>
          <template #empty>
            <EmptyState v-if="orders.error.value" title="加载失败" description="请检查网络后重试"><a-button @click="orders.load()">重试</a-button></EmptyState>
            <EmptyState v-else :title="offlineSub === 'offline_pending' ? '没有待入账的对公转账' : '没有待复核的入账'" compact />
          </template>
        </a-table>
        </template>
        </template>
      </template>

      <!-- 退款审核 -->
      <template v-else>
        <!-- 管理端不能代用户发起原路退款，只说明口径 -->
        <div class="ro-sub">
          <span class="ro-sub__tip">退款须由用户在「钱包 › 充值记录」中对该笔充值申请退款，按原支付渠道退回；后台只审核与处理已提交的退款申请，不能代用户发起。调账记入余额，不会原路退回。</span>
        </div>
        <a-form :model="{}" layout="inline" class="ro-filter" @submit="refundsQuery.flush()" @keydown.enter="refundsQuery.flush()">
          <a-form-item label="状态">
            <a-select v-model="refundStatus" :options="refundStatusOpts" allow-clear placeholder="全部" style="width: 160px" />
          </a-form-item>
          <a-form-item label="单号">
            <a-input v-model="refundFilter.no" allow-clear placeholder="退款单号 / 原订单号" style="width: 190px" />
          </a-form-item>
          <a-form-item label="用户">
            <a-input v-model="refundFilter.keyword" allow-clear placeholder="手机号 / 尾号 / 企业名称 / 用户 ID" style="width: 220px" />
          </a-form-item>
        </a-form>
        <a-table :row-class="refundRowClick.rowClass" @row-click="refundRowClick.onRowClick" size="small"
          row-key="id"
          :data="refunds.items.value"
          :loading="refunds.loading.value"
          :pagination="refunds.pager"
          :scroll="{ x: 1170 }"
          @page-change="refunds.onPageChange"
          @page-size-change="refunds.onPageSizeChange"
        >
          <template #columns>
            <a-table-column title="退款单号 / 原订单号" :width="210">
              <template #cell="{ record }">
                <CopyText :text="record.refund_no" />
                <div class="ro-sub2 st-num">{{ record.order_no }}</div>
              </template>
            </a-table-column>
            <a-table-column title="用户" :width="160">
              <template #cell="{ record }">
                <div>{{ record.enterprise_name || record.user_phone_masked || '—' }}</div>
                <div class="ro-sub2 st-num ro-mono">{{ record.user_id }}</div>
              </template>
            </a-table-column>
            <!-- 申请金额、可退金额、扣回赠送合成一列 -->
            <a-table-column title="申请 / 可退金额" align="right" :width="170">
              <template #cell="{ record }">
                <div><Money :value="record.requested_micros" /></div>
                <div v-if="record.status === 'settling'" class="ro-sub2">等待在途结算，约 {{ formatTime(record.settle_wait_until, 'HH:mm') }} 可审</div>
                <div v-else class="ro-sub2">可退 <Money :value="record.refundable_micros" /></div>
                <div v-if="record.gift_clawback_micros" class="ro-sub2">扣回赠送 <Money :value="record.gift_clawback_micros" /></div>
              </template>
            </a-table-column>
            <a-table-column title="近 30 天退款" align="right" :width="90">
              <template #cell="{ record }">
                <span :class="frequentRefund(record.refunds_30d, record.refunds_30d_threshold) ? 'ro-orange' : ''">{{ record.refunds_30d ?? '—' }} 次</span>
              </template>
            </a-table-column>
            <!-- 「转人工原因」并入状态列 -->
            <a-table-column title="状态 / 转人工原因" :width="220">
              <template #cell="{ record }">
                <LabelTag :map="REFUND_STATUS" :value="record.status" />
                <a-tag v-if="record.auto_rule" size="small" color="arcoblue">系统自动</a-tag>
                <div v-if="record.channel_failed" class="ro-danger">
                  渠道退款失败<template v-if="record.next_retry_at">，{{ formatTime(record.next_retry_at, 'HH:mm') }} 系统自动重试（已试 {{ record.retry_count ?? 0 }} 次）</template>
                  <template v-else-if="record.retryable === false">，不能重试</template>
                </div>
                <div v-else-if="refundBlocked(record) && record.status === 'reviewing'" class="ro-danger">有未结争议或欠费</div>
                <div v-if="!record.channel_failed && record.status === 'reviewing' && record.manual_reason" class="ro-sub2">{{ record.manual_reason }}</div>
              </template>
            </a-table-column>
            <a-table-column title="申请时间" :width="150">
              <template #cell="{ record }">{{ formatTime(record.created_at) }}</template>
            </a-table-column>
            <a-table-column title="操作" :width="170" fixed="right">
              <template #cell="{ record }">
                <a-space :size="4">
                  <a-button type="text" size="small" @click="openRefund(record)">详情</a-button>
                  <template v-if="record.status === 'reviewing' && !record.channel_failed">
                    <a-popconfirm content="确认通过？将按可退金额原路退回。" @ok="quickApprove(record)">
                      <a-button type="text" size="small" :disabled="refundBlocked(record)" :loading="refundBusy === record.id">通过</a-button>
                    </a-popconfirm>
                    <a-button type="text" size="small" status="danger" @click="openRefundReject(record)">驳回</a-button>
                  </template>
                  <a-button v-if="record.channel_failed || record.status === 'processing'" type="text" size="small" @click="openRefund(record)">重试</a-button>
                </a-space>
              </template>
            </a-table-column>
          </template>
          <template #empty>
            <EmptyState v-if="refunds.error.value" title="加载失败" description="请检查网络后重试"><a-button @click="refunds.load()">重试</a-button></EmptyState>
            <EmptyState v-else title="没有符合条件的退款单" compact />
          </template>
        </a-table>
      </template>
    </div>

    <OrderDrawer v-model:visible="drawerVisible" :order="current" @changed="onOrderChanged" @repair="openRepair" @confirm="openConfirm" @reject="openReject" />
    <RepairModal v-model:visible="repairVisible" :order="current" @done="onOrderChanged" />
    <BatchModal
      v-model:visible="offBatch"
      title="对公入账批量复核通过"
      :count="offSel.length"
      :total-micros="offTotal"
      :tip="fourEyesText('将逐笔复核入账；本人经办的订单不能由本人复核。超过批量上限或金额不一致的不会入账，需逐笔处理。', '将逐笔复核入账；超过批量上限或金额不一致的不会入账，需逐笔处理。')"
      note-label="复核意见（可不填）"
      ok-text="确认入账"
      danger
      :submit="doOffBatch"
      @done="onOffBatchDone"
    />
    <OfflineConfirmModal v-model:visible="confirmVisible" :order="current" @done="onOrderChanged" @reject="openReject" />
    <ReasonModal
      v-model:visible="rejectVisible"
      title="驳回对公转账"
      label="驳回原因"
      tip="驳回后订单关闭，款项须线下原路退回付款账户。"
      :options="['付款户名与实名主体不一致', '未查到到账', '金额不符', '其他']"
      :required="false"
      placeholder="补充说明（选填）"
      :submit="doRejectOffline"
      danger
      ok-text="驳回"
    />
    <RefundDrawer v-model:visible="refundDrawer" :refund="currentRefund" @changed="onRefundChanged" />
    <ReasonModal v-model:visible="refundRejectVisible" title="驳回退款" label="驳回原因" tip="驳回后用户会收到站内信，余额不变。" :submit="doRefundReject" danger ok-text="驳回" />
  </div>
</template>

<style scoped>
.ro-sub { display: flex; align-items: center; gap: 12px; margin: 4px 0 12px; flex-wrap: wrap; }
.ro-sub__tip { font-size: 12px; color: var(--st-text-3); }
.ro-filter { margin-bottom: 12px; row-gap: 8px; }
.ro-sub2 { font-size: 12px; color: var(--st-text-3); }
.ro-mono { font-size: 12px; word-break: break-all; }
.ro-warn { font-size: 12px; color: var(--st-warning); }
.ro-orange { color: var(--st-warning); font-weight: 600; }
.ro-danger { font-size: 12px; color: var(--st-danger); }
</style>
