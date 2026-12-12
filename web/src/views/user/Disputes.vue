<script setup lang="ts">
/**
 * 争议记录。分在两个工作台，同一个组件按路由 meta.workspace 区分：
 * - 买家端 /buy/disputes「争议记录」：我发起的——查看、撤回、补充材料、申请复核。
 * - 卖家中心 /sell/disputes「收到的争议」（原「我收到的」页签，不在侧栏）：期限内回应一次并上传材料、申请复核（不显示买家身份）。
 * 旧链接 /buy/disputes?tab=received 由路由重定向到 /sell/disputes（保留 ?id=）。
 * 接口：GET /api/console/buy/disputes、/{id}、POST …/withdraw、/appeal、/evidence；GET /api/console/sell/disputes、/{id}、POST …/reply、/appeal。
 */
import { computed, onMounted, reactive, ref } from 'vue'
import { useRoute } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import CopyText from '@/components/CopyText.vue'
import {
  DISPUTE_REASON_LABEL,
  disputeTagValue,
  getMyDispute,
  getReceivedDispute,
  listMyDisputes,
  listReceivedDisputes,
  withdrawDispute,
  type Dispute,
  type DisputeReason,
  type DisputeStatusCode,
} from '@/api/console/disputes'
import { getLog } from '@/api/console/usage'
import { statusOptions } from '@/utils/status'
import { formatFromNow, formatTime } from '@/utils/format'
import { useSessionStore } from '@/stores/session'
import DisputeDrawer from './Disputes/DisputeDrawer.vue'
import { errMsg } from './Usage/util'
import { queryStr } from '@/utils/route-query'

const PAGE_SIZE = 20
const route = useRoute()
const session = useSessionStore()

type Tab = 'mine' | 'received'
const tab = computed<Tab>(() => (route.meta.workspace === 'seller' ? 'received' : 'mine'))

const STATUS_OPTIONS = statusOptions('dispute').map((o) => ({ label: o.label, value: o.value.toLowerCase() }))
const REASON_OPTIONS = (Object.entries(DISPUTE_REASON_LABEL) as [DisputeReason, string][]).map(([value, label]) => ({ value, label }))

// 待办直达（「卖家已回应」带 ?status=arbitrating）：进页面按地址栏的状态筛选
const initStatus = (STATUS_OPTIONS.find((o) => o.value === queryStr(route.query.status))?.value ?? '') as '' | DisputeStatusCode
const filters = reactive({ status: initStatus, reason: '' as '' | DisputeReason })
const applied = reactive({ status: initStatus, reason: '' as '' | DisputeReason })
const page = ref(1)
const rows = ref<Dispute[]>([])
const total = ref(0)
const loading = ref(false)
const loaded = ref(false)
const loadError = ref('')
let seq = 0

/** 买家侧「卖家」列：优先用争议接口的 seller_name；旧接口没有该字段时用第一笔请求的调用记录补 */
const sellerNames = reactive<Record<string, string | null>>({})
async function fillSellerNames(list: Dispute[]) {
  const ids = [
    ...new Set(
      list
        .filter((d) => d.seller_name === undefined)
        .map((d) => d.items[0]?.request_id)
        .filter((x): x is string => !!x && !(x in sellerNames)),
    ),
  ]
  await Promise.all(
    ids.map(async (rid) => {
      sellerNames[rid] = null
      try {
        const l = await getLog(rid, { silent: true })
        sellerNames[rid] = l.seller_name
      } catch {
        /* 显示「—」 */
      }
    }),
  )
}
const sellerOf = (d: Dispute) =>
  d.seller_name !== undefined ? d.seller_name : d.items[0] ? (sellerNames[d.items[0].request_id] ?? null) : null

async function load() {
  const my = ++seq
  loading.value = true
  loadError.value = ''
  try {
    const q = { page: page.value, page_size: PAGE_SIZE, status: applied.status || undefined, reason: applied.reason || undefined }
    const r = tab.value === 'mine' ? await listMyDisputes(q, { silent: true }) : await listReceivedDisputes(q, { silent: true })
    if (my !== seq) return
    rows.value = r.items ?? []
    total.value = r.total
    loaded.value = true
    if (tab.value === 'mine') fillSellerNames(rows.value)
    openFromQuery()
  } catch (e) {
    if (my === seq) loadError.value = errMsg(e, '加载失败，请重试')
  } finally {
    if (my === seq) loading.value = false
  }
}

function search() {
  applied.status = filters.status
  applied.reason = filters.reason
  page.value = 1
  load()
}
function resetFilters() {
  filters.status = ''
  filters.reason = ''
  search()
}
function onPage(p: number) {
  page.value = p
  load()
}
const filtered = computed(() => !!applied.status || !!applied.reason)

onMounted(() => {
  session.ensureLoaded()
  load()
})

/* ---------------- 详情 ---------------- */

const drawerVisible = ref(false)
const current = ref<Dispute | null>(null)
function openDetail(d: Dispute) {
  current.value = d
  drawerVisible.value = true
}
let queryOpened = false
function openFromQuery() {
  if (queryOpened || typeof route.query.id !== 'string') return
  queryOpened = true
  const q = route.query.id
  const hit = rows.value.find((r) => r.id === q || r.dispute_no === q)
  if (hit) return openDetail(hit)
  // 不在当前页：按 ID 读单条（dsp_…；站内信、调用日志带来的都是 ID）
  if (!q.startsWith('dsp_')) return
  const get = tab.value === 'mine' ? getMyDispute : getReceivedDispute
  get(q, { silent: true })
    .then(openDetail)
    .catch(() => Message.warning('没有找到这笔争议'))
}
function onChanged(d: Dispute) {
  const i = rows.value.findIndex((r) => r.id === d.id)
  if (i >= 0) rows.value[i] = { ...rows.value[i], ...d }
  current.value = rows.value[i] ?? d
}

function confirmWithdraw(d: Dispute) {
  Modal.warning({
    title: `撤回争议 ${d.dispute_no}？`,
    content: '撤回后争议结束，相关请求的结算暂挂随之解除。之后仍可在争议期内重新发起。',
    hideCancel: false,
    okText: '撤回',
    cancelText: '取消',
    onBeforeOk: async () => {
      try {
        onChanged(await withdrawDispute(d.id, { silent: true }))
        Message.success('已撤回')
        return true
      } catch (e) {
        const m = errMsg(e, '撤回失败，请重试')
        if (m) Message.error(m)
        return false
      }
    },
  })
}

const ACTIVE = new Set(['open', 'seller_reply', 'arbitrating'])
const needReply = (d: Dispute) =>
  d.status === 'seller_reply' && !d.seller_reply && !!d.seller_reply_deadline && new Date(d.seller_reply_deadline) > new Date()
</script>

<template>
  <div class="st-page">
    <PageHeader
      :description="
        tab === 'mine'
          ? '对调用扣费提出异议并跟踪处理进度。'
          : '买家对你的挂牌发起的争议，请在期限内回应并上传材料。'
      "
    >
      <template v-if="tab === 'mine'" #extra>
        <router-link to="/buy/usage"><a-button type="primary">前往用量明细</a-button></router-link>
      </template>
    </PageHeader>

    <div class="st-card">

      <div class="dp__filters">
        <a-select v-model="filters.status" :options="STATUS_OPTIONS" placeholder="状态" allow-clear style="width: 150px" />
        <a-select v-model="filters.reason" :options="REASON_OPTIONS" placeholder="原因" allow-clear style="width: 170px" />
        <div class="dp__filters-right">
          <a-button type="primary" @click="search">查询</a-button>
          <a-button @click="resetFilters">重置</a-button>
        </div>
      </div>

      <a-alert v-if="tab === 'received'" type="info" class="dp__tip">
        这里只列出指向你挂牌的争议，不显示买家身份。平台初筛后会通知你回应：期限内可回应一次并上传材料；期限过后进入待裁决，不会自动判任何一方胜。
      </a-alert>

      <a-alert v-if="loadError" type="error" class="dp__tip">
        {{ loadError }}
        <template #action><a-button size="mini" @click="load">重试</a-button></template>
      </a-alert>

      <a-table
        v-else
        :data="rows"
        :loading="loading"
        row-key="id"
        :bordered="false"
        :pagination="total > PAGE_SIZE ? { current: page, pageSize: PAGE_SIZE, total, showTotal: true } : false"
        @page-change="onPage"
      >
        <template #empty>
          <EmptyState v-if="filtered" compact title="无匹配结果" />
          <EmptyState
            v-else-if="tab === 'mine'"
            title="暂无争议记录"
          >
            <router-link to="/buy/usage"><a-button type="primary">前往用量明细</a-button></router-link>
          </EmptyState>
          <EmptyState v-else title="没有收到争议" description="买家对你挂牌的扣费有疑问时，争议会出现在这里。" />
        </template>
        <template #columns>
          <a-table-column title="争议号" :width="210">
            <template #cell="{ record }"><CopyText :text="record.dispute_no" /></template>
          </a-table-column>
          <a-table-column title="请求 ID" :width="190">
            <template #cell="{ record }">
              <template v-if="record.items.length">
                <a-tooltip :content="record.items.map((i: { request_id: string }) => i.request_id).join('\n')">
                  <span class="st-num dp__rid">{{ record.items[0].request_id.slice(0, 16) }}</span>
                </a-tooltip>
                <span v-if="record.items.length > 1" class="dp__muted"> 等 {{ record.items.length }} 个</span>
                <div class="dp__muted">{{ record.items[0].model_code }}</div>
              </template>
              <span v-else>—</span>
            </template>
          </a-table-column>
          <a-table-column v-if="tab === 'mine'" title="卖家" :width="140">
            <template #cell="{ record }">{{ sellerOf(record) ?? '—' }}</template>
          </a-table-column>
          <a-table-column title="原因" :width="120">
            <template #cell="{ record }">{{ DISPUTE_REASON_LABEL[record.reason as DisputeReason] ?? record.reason }}</template>
          </a-table-column>
          <a-table-column title="争议金额" :width="120" align="right">
            <template #cell="{ record }">
              <Money :value="record.amount_micros" detail />
              <div v-if="record.refund_amount_micros" class="dp__refund">退 <Money :value="record.refund_amount_micros" detail /></div>
            </template>
          </a-table-column>
          <a-table-column title="状态" :width="130">
            <template #cell="{ record }">
              <StatusTag kind="dispute" :value="disputeTagValue(record.status)" />
              <div v-if="tab === 'received' && needReply(record)" class="dp__due">{{ formatFromNow(record.seller_reply_deadline) }}截止回应</div>
              <div v-else-if="record.can_appeal" class="dp__muted">可申请复核</div>
            </template>
          </a-table-column>
          <a-table-column title="提交时间" :width="150">
            <template #cell="{ record }"><span class="st-num">{{ formatTime(record.created_at, 'YYYY-MM-DD HH:mm') }}</span></template>
          </a-table-column>
          <a-table-column title="操作" :width="120" fixed="right">
            <template #cell="{ record }">
              <a-button type="text" size="small" @click="openDetail(record)">查看</a-button>
              <a-button v-if="tab === 'mine' && ACTIVE.has(record.status)" type="text" size="small" status="danger" @click="confirmWithdraw(record)">撤回</a-button>
              <a-button v-if="tab === 'received' && needReply(record)" type="text" size="small" @click="openDetail(record)">回应</a-button>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </div>

    <DisputeDrawer
      v-model:visible="drawerVisible"
      :side="tab === 'mine' ? 'buyer' : 'seller'"
      :dispute="current"
      :seller-name="current ? sellerOf(current) : null"
      :can-sell="session.canSell"
      @changed="onChanged"
    />
  </div>
</template>

<style scoped>
.dp__filters { display: flex; gap: 12px; align-items: center; margin-bottom: 12px; flex-wrap: wrap; }
.dp__filters-right { margin-left: auto; display: flex; gap: 8px; }
.dp__tip { margin-bottom: 12px; }
.dp__rid { font-size: 12px; }
.dp__muted { font-size: 12px; color: var(--st-text-3); }
.dp__refund { font-size: 12px; color: var(--st-success); }
.dp__due { font-size: 12px; color: var(--st-warning); }
</style>
