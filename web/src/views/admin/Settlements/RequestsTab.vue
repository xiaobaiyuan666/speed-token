<script setup lang="ts">
/**
 * 「结算申请」页签：待审核 / 待复核 / 待付款 / 付款失败 / 转入待复核 / 转入记录 / 全部。
 * 「待复核」只是 REVIEWING 下的筛选（大额首审已通过、未复核）。转入余额即时完成，只有集中度命中的进「转入待复核」。
 */
import { listCounts } from '@/api/admin/list-counts'
import UserPicker from '@/components/UserPicker.vue'
import TabCount from '@/components/TabCount.vue'
import { computed, onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import CopyText from '@/components/CopyText.vue'
import {
  approveIncomeTransfer,
  listAdminIncomeTransfers,
  listAdminSettlementRequests,
  markSettlementFailed,
  rejectIncomeTransfer,
  retrySettlementRequest,
  type AdminIncomeTransfer,
  type AdminSettlementRequest,
  type SettlementRequestQuery,
} from '@/api/admin/settlements'
import { formatTime } from '@/utils/format'
import { dateRangeQuery, INVOICE_STATE, KYC_TYPE, toastErr, TRANSFER_STATUS, up, waited, yuanInputToMicros } from '../admin2/helpers'
import { usePaged } from '../admin2/usePaged'
import { queryStr, useQueryTab } from '@/utils/route-query'
import { useDrawerId } from '@/utils/drawer-id'
import { useRoute } from 'vue-router'
import LabelTag from '../admin2/LabelTag.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import ReviewDrawer from './ReviewDrawer.vue'
import MarkPaidModal from './MarkPaidModal.vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import { useAutoQuery } from '@/composables/auto-query'

const emit = defineEmits<{ counts: [number] }>()
const session = useAdminSessionStore()
/** 单管理员模式下大额申请首审即复核，「待复核」只在还有存量时显示 */
const showSecond = computed(() => !session.singleAdmin || (counts.second ?? 0) > 0 || sub.value === 'second')

const SUBS = ['first', 'second', 'approved', 'failed', 'transfer_review', 'transfers', 'all'] as const
type Sub = (typeof SUBS)[number]
// 地址栏 ?sub= 进对应子页签（待办直达：待首审 first、待复核 second、待付款 approved、转入待复核 transfer_review）
const sub = useQueryTab<Sub>(SUBS, 'first', { key: 'sub', clear: ['id'] })
const isTransfer = computed(() => sub.value === 'transfer_review' || sub.value === 'transfers')
const counts = reactive<Record<string, number | null>>({ first: null, second: null, approved: null, failed: null, transfer_review: null })

const filters = reactive({ seller_id: '', range: [] as string[], min: '', max: '' })

function subQuery(): SettlementRequestQuery {
  switch (sub.value) {
    case 'first':
      return { queue: 'first_review' }
    case 'second':
      return { queue: 'second_review' }
    case 'approved':
      return { status: 'approved' }
    case 'failed':
      return { status: 'failed' }
    default:
      return {}
  }
}

const reqs = usePaged<AdminSettlementRequest>((pq) =>
  listAdminSettlementRequests({
    ...pq,
    ...subQuery(),
    seller_id: filters.seller_id.trim() || undefined,
    ...dateRangeQuery(filters.range),
    min_amount_micros: yuanInputToMicros(filters.min) ?? undefined,
    max_amount_micros: yuanInputToMicros(filters.max) ?? undefined,
  }),
)
const transfers = usePaged<AdminIncomeTransfer>((pq) =>
  listAdminIncomeTransfers({ ...pq, status: sub.value === 'transfer_review' ? 'pending_review' : undefined, user_id: filters.seller_id.trim() || undefined }),
)

/** 页签数字一次取齐（GET /admin/list-counts，口径同各列表） */
async function loadCounts() {
  const n = await listCounts({
    first: ['/admin/settlement-requests', { queue: 'first_review' }],
    second: ['/admin/settlement-requests', { queue: 'second_review' }],
    approved: ['/admin/settlement-requests', { status: 'approved' }],
    failed: ['/admin/settlement-requests', { status: 'failed' }],
    transfer: ['/admin/income-transfers', { status: 'pending_review' }],
  })
  const [a, b, c, d, e] = [n.first, n.second, n.approved, n.failed, n.transfer]
  Object.assign(counts, { first: a, second: b, approved: c, failed: d, transfer_review: e })
  emit('counts', (a ?? 0) + (b ?? 0) + (c ?? 0) + (e ?? 0))
}

function search() {
  if (isTransfer.value) transfers.reload()
  else reqs.reload()
}
function reset() {
  Object.assign(filters, { seller_id: '', range: [], min: '', max: '' })
  search()
  filterQuery.sync()
}
function refreshAll() {
  search()
  loadCounts()
}

const current = ref<AdminSettlementRequest | null>(null)
const drawer = ref(false)
const paidVisible = ref(false)
const failVisible = ref(false)
function openReview(r: AdminSettlementRequest) {
  current.value = r
  drawer.value = true
}
function openPaid(r: AdminSettlementRequest) {
  current.value = r
  paidVisible.value = true
}
function openFail(r: AdminSettlementRequest) {
  current.value = r
  failVisible.value = true
}
// 链接直达 ?id=srq_…：先在当前列表里找，没有就按编号取；只在「结算申请」页签、非转入子页签时管
const route = useRoute()
async function openById(id: string) {
  try {
    const r = reqs.items.value.find((x) => x.id === id) ?? (await listAdminSettlementRequests({ id, page_size: 1 })).items?.[0]
    if (r) openReview(r)
    else Message.warning('没有找到这笔结算申请')
  } catch {
    /* http 已提示 */
  }
}
useDrawerId({
  visible: () => drawer.value,
  id: () => current.value?.id,
  open: openById,
  prefixes: ['srq_'],
  active: () => ['', 'requests'].includes(queryStr(route.query.tab)) && !isTransfer.value,
})
function onChanged(r: AdminSettlementRequest) {
  current.value = r
  refreshAll()
}
async function doFail(reason: string) {
  if (!current.value) return
  try {
    await markSettlementFailed(current.value.id, { reason }, { silent: true })
    Message.success('已登记付款失败，已通知卖家更正账户')
    refreshAll()
  } catch (e) {
    toastErr(e)
    throw e
  }
}
const busyId = ref('')
async function retry(r: AdminSettlementRequest) {
  busyId.value = r.id
  try {
    await retrySettlementRequest(r.id, {}, { silent: true })
    Message.success('已回到「待付款」')
    refreshAll()
  } catch (e) {
    toastErr(e)
  } finally {
    busyId.value = ''
  }
}

const currentTransfer = ref<AdminIncomeTransfer | null>(null)
const transferRejectVisible = ref(false)
async function approveTransfer(t: AdminIncomeTransfer) {
  busyId.value = t.id
  try {
    await approveIncomeTransfer(t.id, { silent: true })
    Message.success('已复核通过，金额已转入余额')
    refreshAll()
  } catch (e) {
    toastErr(e)
  } finally {
    busyId.value = ''
  }
}
function openTransferReject(t: AdminIncomeTransfer) {
  currentTransfer.value = t
  transferRejectVisible.value = true
}
async function doTransferReject(reason: string) {
  if (!currentTransfer.value) return
  try {
    await rejectIncomeTransfer(currentTransfer.value.id, { reason }, { silent: true })
    Message.success('已驳回，金额退回卖出收入可用')
    refreshAll()
  } catch (e) {
    toastErr(e)
    throw e
  }
}

const riskTags = (r: AdminSettlementRequest) => {
  const rc = r.risk_checks
  const out: string[] = []
  if (rc?.open_disputes) out.push(`有未结争议 ${rc.open_disputes} 笔`)
  if (rc && rc.debt_micros > 0) out.push('有欠款')
  if (rc?.investigation) out.push('有进行中的违约认定')
  if ((rc?.po_overdue_micros ?? 0) > 0) out.push('平台采购逾期未付')
  return out
}

onMounted(() => {
  reqs.reload()
  loadCounts()
})
defineExpose({ refreshAll })
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const filterQuery = useAutoQuery({ instant: () => [filters.seller_id, filters.range], text: () => [filters.min, filters.max], run: () => search() })
</script>

<template>
  <div>
    <div class="rq-sub">
      <a-radio-group v-model="sub" type="button" @change="search">
        <a-radio value="first">待审核<TabCount :count="counts.first" /></a-radio>
        <a-radio v-if="showSecond" value="second">待复核<TabCount :count="counts.second" /></a-radio>
        <a-radio value="approved">待付款<TabCount :count="counts.approved" /></a-radio>
        <a-radio value="failed">付款失败<TabCount :count="counts.failed" /></a-radio>
        <a-radio value="transfer_review">转入待复核<TabCount :count="counts.transfer_review" /></a-radio>
        <a-radio value="transfers">转入记录</a-radio>
        <a-radio value="all">全部</a-radio>
      </a-radio-group>
    </div>
    <a-form :model="filters" layout="inline" class="rq-filter" @submit="filterQuery.flush()" @keydown.enter="filterQuery.flush()">
      <a-form-item label="卖家">
        <UserPicker v-model="filters.seller_id" query-key="seller_id" />
      </a-form-item>
      <template v-if="!isTransfer">
        <a-form-item label="申请时间">
          <a-range-picker v-model="filters.range" value-format="YYYY-MM-DD" style="width: 240px" />
        </a-form-item>
        <a-form-item label="金额区间">
          <a-input v-model="filters.min" placeholder="最小（元）" style="width: 100px" />
          <span class="rq-dash">–</span>
          <a-input v-model="filters.max" placeholder="最大（元）" style="width: 100px" />
        </a-form-item>
      </template>
      <a-form-item>
        <a-space>
          <a-button @click="reset">重置</a-button>
        </a-space>
      </a-form-item>
    </a-form>

    <a-table size="small"
      v-if="!isTransfer"
      row-key="id"
      :data="reqs.items.value"
      :loading="reqs.loading.value"
      :pagination="reqs.pager"
      :scroll="{ x: 1170 }"
      @page-change="reqs.onPageChange"
      @page-size-change="reqs.onPageSizeChange"
    >
      <template #columns>
        <a-table-column title="申请单号" :width="190">
          <template #cell="{ record }"><CopyText :text="record.request_no" /></template>
        </a-table-column>
        <a-table-column title="卖家" :width="170">
          <template #cell="{ record }">
            <div>{{ record.seller_name || '—' }}</div>
            <div class="rq-sub2">{{ KYC_TYPE[record.seller_kyc_type ?? 'none'] }} · {{ record.seller_id }}</div>
          </template>
        </a-table-column>
        <!-- 金额与对账单合一列、发票与风险检查合一列 -->
        <a-table-column title="金额 / 对账单" :width="170">
          <template #cell="{ record }">
            <Money :value="record.amount_micros" />
            <div v-for="s in record.statements ?? []" :key="s.id" class="st-num rq-mono rq-sub2">{{ s.statement_no }}</div>
          </template>
        </a-table-column>
        <a-table-column title="发票 / 风险检查" :width="170">
          <template #cell="{ record }">
            <div><LabelTag :map="INVOICE_STATE" :value="record.invoice_state" /></div>
            <template v-if="riskTags(record).length">
              <a-tag v-for="t in riskTags(record)" :key="t" size="small" class="st-tag st-tag--red rq-tag">{{ t }}</a-tag>
            </template>
            <a-tag v-else size="small" class="st-tag st-tag--green">通过</a-tag>
          </template>
        </a-table-column>
        <a-table-column title="状态" :width="130">
          <template #cell="{ record }">
            <StatusTag kind="settlement" :value="up(record.status)" :second-review="record.awaiting_second_review" />
            <div v-if="record.needs_second_review && record.status === 'reviewing' && !record.awaiting_second_review" class="rq-sub2">大额待复核</div>
          </template>
        </a-table-column>
        <a-table-column title="申请时间 / 已等待" :width="150">
          <template #cell="{ record }">
            <div>{{ formatTime(record.created_at) }}</div>
            <div class="rq-sub2">已等待 {{ waited(record.created_at) }}</div>
          </template>
        </a-table-column>
        <!-- 待付款行有三个按钮（详情、登记打款、登记失败），原来 190px 放不下，「登记失败」在列外点不到 -->
        <a-table-column title="操作" :width="250" fixed="right">
          <template #cell="{ record }">
            <a-space :size="2" wrap>
              <a-button type="text" size="small" @click="openReview(record)">{{ record.status === 'reviewing' ? '审核' : '详情' }}</a-button>
              <template v-if="record.status === 'approved'">
                <a-button type="text" size="small" @click="openPaid(record)">登记打款</a-button>
                <a-button type="text" size="small" status="danger" @click="openFail(record)">登记失败</a-button>
              </template>
              <a-button
                v-if="record.status === 'reviewing' && record.auto_review_note?.startsWith('系统初审后新出现')"
                type="text"
                size="small"
                @click="openPaid(record)"
              >登记付款</a-button>
              <a-popconfirm v-if="record.status === 'failed'" content="卖家已更正收款账户？重试后回到「待付款」。" @ok="retry(record)">
                <a-button type="text" size="small" :loading="busyId === record.id">重试</a-button>
              </a-popconfirm>
            </a-space>
          </template>
        </a-table-column>
      </template>
      <template #empty>
        <EmptyState v-if="reqs.error.value" title="加载失败"><a-button @click="reqs.load()">重试</a-button></EmptyState>
        <EmptyState v-else title="没有符合条件的结算申请" compact />
      </template>
    </a-table>

    <a-table size="small"
      v-else
      row-key="id"
      :data="transfers.items.value"
      :loading="transfers.loading.value"
      :pagination="transfers.pager"
      :scroll="{ x: 1170 }"
      @page-change="transfers.onPageChange"
      @page-size-change="transfers.onPageSizeChange"
    >
      <template #columns>
        <a-table-column title="转入单号" :width="200">
          <template #cell="{ record }"><CopyText :text="record.transfer_no" /></template>
        </a-table-column>
        <a-table-column title="卖家" :width="150">
          <template #cell="{ record }"><span class="st-num rq-mono">{{ record.user_id }}</span></template>
        </a-table-column>
        <a-table-column title="方式" :width="100">
          <template #cell="{ record }">{{ record.mode === 'statement' ? '整单转入' : '按金额转入' }}</template>
        </a-table-column>
        <a-table-column title="金额" align="right" :width="110">
          <template #cell="{ record }"><Money :value="record.amount_micros" /></template>
        </a-table-column>
        <a-table-column title="转入前可用 / 转入后余额" align="right" :width="170">
          <template #cell="{ record }">
            <Money :value="record.available_before_micros" /> / <Money :value="record.cash_after_micros" />
          </template>
        </a-table-column>
        <a-table-column title="状态" :width="160">
          <template #cell="{ record }">
            <LabelTag :map="TRANSFER_STATUS" :value="record.status" />
            <div v-if="record.review_reason" class="rq-warn">{{ record.review_reason }}</div>
            <div v-if="record.reject_reason" class="rq-sub2">{{ record.reject_reason }}</div>
          </template>
        </a-table-column>
        <a-table-column title="时间" :width="150">
          <template #cell="{ record }">{{ formatTime(record.created_at) }}</template>
        </a-table-column>
        <a-table-column title="操作" :width="130" fixed="right">
          <template #cell="{ record }">
            <a-space v-if="record.status === 'pending_review'" :size="4">
              <a-popconfirm content="复核通过后金额立即转入余额。" @ok="approveTransfer(record)">
                <a-button type="text" size="small" :loading="busyId === record.id">通过</a-button>
              </a-popconfirm>
              <a-button type="text" size="small" status="danger" @click="openTransferReject(record)">驳回</a-button>
            </a-space>
            <span v-else class="rq-sub2">—</span>
          </template>
        </a-table-column>
      </template>
      <template #empty>
        <EmptyState v-if="transfers.error.value" title="加载失败"><a-button @click="transfers.load()">重试</a-button></EmptyState>
        <EmptyState v-else :title="sub === 'transfer_review' ? '没有待复核的转入' : '还没有转入记录'" compact />
      </template>
    </a-table>

    <ReviewDrawer v-model:visible="drawer" :req="current" @changed="onChanged" />
    <MarkPaidModal v-model:visible="paidVisible" :req="current" @done="onChanged" />
    <ReasonModal
      v-model:visible="failVisible"
      title="登记付款失败"
      label="说明"
      :options="['账户信息有误', '银行退票', '其他']"
      tip="状态变为「付款失败」并通知卖家；卖家更正账户后点「重试」回到「待付款」。"
      :submit="doFail"
      danger
      ok-text="登记失败"
    />
    <ReasonModal v-model:visible="transferRejectVisible" title="驳回转入" label="驳回原因" tip="驳回后金额退回卖出收入「可用」。" :submit="doTransferReject" danger ok-text="驳回" />
  </div>
</template>

<style scoped>
.rq-sub { margin-bottom: 12px; overflow-x: auto; }
.rq-filter { margin-bottom: 12px; row-gap: 8px; }
.rq-dash { margin: 0 6px; color: var(--st-text-3); }
.rq-sub2 { font-size: 12px; color: var(--st-text-3); }
.rq-warn { font-size: 12px; color: var(--st-warning); }
.rq-mono { font-size: 12px; }
.rq-tag { margin: 0 4px 4px 0; }
</style>
