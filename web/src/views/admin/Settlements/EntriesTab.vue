<script setup lang="ts">
/**
 * 「结算流水」页签：settlement_entries 只读视图。明细不可编辑，更正只能生成冲正行。
 * 行操作（财务发起、超管复核）：暂挂 / 解除暂挂（必须选具体标记，解除一个不影响其他）/ 判定不结算（全额冲正 finance_void）。
 * 赠送余额只能消费自营挂牌，第三方卖家的「其中赠送」应恒为 0，非 0 整行标红。
 */
import UserPicker from '@/components/UserPicker.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { queryStr } from '@/utils/route-query'
import { Message } from '@arco-design/web-vue'
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import CopyText from '@/components/CopyText.vue'
import {
  holdEntry,
  listSettlementEntries,
  releaseEntryHold,
  reviewEntryAction,
  voidEntry,
  type EntryStatus,
  type EntryType,
  type HoldFlag,
  type SettlementEntry,
} from '@/api/admin/settlements'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import { dateRangeQuery, ENTRY_ACTION, fourEyesText, ENTRY_STATUS, ENTRY_TYPE, HOLD_FLAG, ppmPercent, REVERSAL_REASON, toastErr } from '../admin2/helpers'
import { usePaged } from '../admin2/usePaged'
import LabelTag from '../admin2/LabelTag.vue'
import { useAutoQuery } from '@/composables/auto-query'

const session = useAdminSessionStore()
const isSuper = computed(() => session.role === 'super')

const route = useRoute()
const filters = reactive({
  seller_id: '',
  listing_id: '',
  request_id: queryStr(route.query.request_id),
  type: '' as EntryType | '',
  status: '' as EntryStatus | '',
  flag: '' as HoldFlag | '',
  pending: false,
  range: [] as string[],
})
const list = usePaged<SettlementEntry>((pq) =>
  listSettlementEntries({
    ...pq,
    seller_id: filters.seller_id.trim() || undefined,
    listing_id: filters.listing_id.trim() || undefined,
    request_id: filters.request_id.trim() || undefined,
    type: filters.type || undefined,
    status: filters.status || undefined,
    flag: filters.flag || undefined,
    pending_action: filters.pending ? 'true' : undefined,
    ...dateRangeQuery(filters.range),
  }),
)
const typeOpts = Object.entries(ENTRY_TYPE).map(([value, label]) => ({ value, label: `${label} ${value}` }))
const statusOpts = Object.entries(ENTRY_STATUS).map(([value, d]) => ({ value, label: `${d.label} ${value}` }))
const flagOpts = Object.entries(HOLD_FLAG).map(([value, label]) => ({ value, label }))
function reset() {
  Object.assign(filters, { seller_id: '', listing_id: '', request_id: '', type: '', status: '', flag: '', pending: false, range: [] })
  list.reload()
  listQuery.sync()
}

const cashPart = (e: SettlementEntry) =>
  e.paid_by_cash_refundable_micros === undefined && e.paid_by_cash_transferred_micros === undefined
    ? null
    : (e.paid_by_cash_refundable_micros ?? 0) + (e.paid_by_cash_transferred_micros ?? 0)
/** 赠送支付 ≠ 0 标红；自营卖家的赠送是正常的（后端 seller_self_operated） */
const giftNonZero = (e: SettlementEntry) => !e.seller_self_operated && (e.paid_by_gift_micros ?? 0) !== 0
const rowClass = (e: SettlementEntry) => (giftNonZero(e) ? 'en-row--bad' : '')

// ---- 发起操作 ----
const reviewNoteText = computed(() => fourEyesText('财务发起、超管复核后生效。', '提交即生效。'))
type Act = 'hold' | 'release_hold' | 'void'
const actVisible = ref(false)
const act = ref<Act>('hold')
const target = ref<SettlementEntry | null>(null)
const actForm = reactive({ flag: '' as HoldFlag | '', reason: '' })
const actErrors = reactive<Record<string, string>>({})
const actLoading = ref(false)
const actFlagOpts = computed(() =>
  act.value === 'release_hold'
    ? (target.value?.hold_flags ?? []).map((f) => ({ value: f, label: HOLD_FLAG[f] ?? f }))
    : flagOpts.filter((o) => !(target.value?.hold_flags ?? []).includes(o.value as HoldFlag)),
)
function openAct(e: SettlementEntry, a: Act) {
  target.value = e
  act.value = a
  actForm.flag = a === 'release_hold' ? (e.hold_flags[0] ?? '') : ''
  actForm.reason = ''
  Object.keys(actErrors).forEach((k) => delete actErrors[k])
  actVisible.value = true
}
async function submitAct() {
  const e = target.value
  if (!e) return false
  Object.keys(actErrors).forEach((k) => delete actErrors[k])
  if (act.value !== 'void' && !actForm.flag) actErrors.flag = '请选择暂挂标记'
  if (!actForm.reason.trim()) actErrors.reason = '请填写原因'
  if (Object.keys(actErrors).length) return false
  actLoading.value = true
  try {
    const reason = actForm.reason.trim()
    if (act.value === 'hold') await holdEntry(e.id, { flag: actForm.flag as HoldFlag, reason }, { silent: true })
    else if (act.value === 'release_hold') await releaseEntryHold(e.id, { flag: actForm.flag as HoldFlag, reason }, { silent: true })
    else await voidEntry(e.id, { reason }, { silent: true })
    const action = act.value
    list.load()
    // 单管理员模式下提交即生效（不再弹第二步核对）
    Message.success(session.singleAdmin ? `${ENTRY_ACTION[action]}已生效` : '已提交，等待超管复核后生效')
    return true
  } catch (err) {
    toastErr(err)
    return false
  } finally {
    actLoading.value = false
  }
}

// ---- 超管复核 ----
const reviewVisible = ref(false)
const reviewDecision = ref<'approve' | 'reject'>('approve')
function openReview(e: SettlementEntry, d: 'approve' | 'reject') {
  target.value = e
  reviewDecision.value = d
  reviewVisible.value = true
}
async function submitReview(note: string) {
  const e = target.value
  if (!e?.pending_action) return
  try {
    await reviewEntryAction(e.id, e.pending_action, { decision: reviewDecision.value, note: note || undefined }, { silent: true })
  } catch (err) {
    toastErr(err)
    throw err
  }
  Message.success(reviewDecision.value === 'approve' ? '复核通过，已生效' : '已驳回')
  list.load()
}

onMounted(() => list.reload())
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const listQuery = useAutoQuery({ instant: () => [filters.seller_id, filters.type, filters.status, filters.flag, filters.range, filters.pending], text: () => [filters.listing_id, filters.request_id], run: () => list.reload() })

watch(() => route.query.request_id, (id) => {
  const requestId = queryStr(id)
  if (requestId === filters.request_id) return
  filters.request_id = requestId
  listQuery.sync()
  list.reload()
})
</script>

<template>
  <div>
    <a-form :model="filters" layout="inline" class="en-filter" @submit="listQuery.flush()" @keydown.enter="listQuery.flush()">
      <a-form-item label="卖家"><UserPicker v-model="filters.seller_id" query-key="seller_id" /></a-form-item>
      <a-form-item label="挂牌"><a-input v-model="filters.listing_id" allow-clear placeholder="挂牌短码或 ID" style="width: 160px" /></a-form-item>
      <a-form-item label="请求 ID"><a-input v-model="filters.request_id" allow-clear placeholder="请求 ID" style="width: 180px" /></a-form-item>
      <a-form-item label="类型"><a-select v-model="filters.type" :options="typeOpts" allow-clear placeholder="全部" style="width: 150px" /></a-form-item>
      <a-form-item label="状态"><a-select v-model="filters.status" :options="statusOpts" allow-clear placeholder="全部" style="width: 160px" /></a-form-item>
      <a-form-item label="暂挂标记"><a-select v-model="filters.flag" :options="flagOpts" allow-clear placeholder="全部" style="width: 130px" /></a-form-item>
      <a-form-item label="时间"><a-range-picker v-model="filters.range" value-format="YYYY-MM-DD" style="width: 240px" /></a-form-item>
      <a-form-item><a-checkbox v-model="filters.pending">只看待复核</a-checkbox></a-form-item>
      <a-form-item>
        <a-space>
          <a-button @click="reset">重置</a-button>
        </a-space>
      </a-form-item>
    </a-form>

    <a-table size="small"
      row-key="id"
      :data="list.items.value"
      :loading="list.loading.value"
      :pagination="list.pager"
      :row-class="rowClass"
      :scroll="{ x: 2180 }"
      @page-change="list.onPageChange"
      @page-size-change="list.onPageSizeChange"
    >
      <template #columns>
        <a-table-column title="时间" :width="170">
          <template #cell="{ record }">{{ formatTime(record.created_at) }}</template>
        </a-table-column>
        <a-table-column title="类型" :width="90">
          <template #cell="{ record }">{{ ENTRY_TYPE[record.type] ?? record.type }}</template>
        </a-table-column>
        <a-table-column title="请求 ID" :width="200">
          <template #cell="{ record }"><CopyText v-if="record.request_id" :text="record.request_id" /><span v-else>—</span></template>
        </a-table-column>
        <a-table-column title="卖家 / 买家" :width="170">
          <template #cell="{ record }">
            <div><CopyText :text="record.seller_id" :display="record.seller_name || record.seller_id" :mono="!record.seller_name" /></div>
            <div class="en-sub"><CopyText v-if="record.buyer_id" :text="record.buyer_id" /><span v-else>—</span></div>
          </template>
        </a-table-column>
        <a-table-column title="挂牌 / 模型" :width="170">
          <template #cell="{ record }">
            <div class="st-num en-mono" :title="record.listing_id || ''">{{ record.listing_short_code || record.listing_id || '—' }}</div>
            <div class="en-sub">{{ record.model_code || '' }}</div>
          </template>
        </a-table-column>
        <a-table-column title="买家支付" align="right" :width="120">
          <template #cell="{ record }"><Money :value="record.gross_amount_micros" detail /></template>
        </a-table-column>
        <a-table-column title="其中充值 / 赠送" align="right" :width="150">
          <template #cell="{ record }">
            <Money :value="cashPart(record)" detail />
            <div :class="giftNonZero(record) ? 'en-bad' : 'en-sub'"><Money :value="record.paid_by_gift_micros" detail /></div>
          </template>
        </a-table-column>
        <a-table-column title="平台服务费" align="right" :width="120">
          <template #cell="{ record }"><Money :value="record.platform_fee_micros" detail /></template>
        </a-table-column>
        <a-table-column title="费率" align="right" :width="70">
          <template #cell="{ record }">{{ ppmPercent(record.fee_rate_ppm) }}</template>
        </a-table-column>
        <a-table-column title="卖家应结" align="right" :width="120">
          <template #cell="{ record }"><Money :value="record.seller_income_micros" detail /></template>
        </a-table-column>
        <a-table-column title="状态" :width="110">
          <template #cell="{ record }"><LabelTag :map="ENTRY_STATUS" :value="record.status" :strike="record.status === 'reversed'" /></template>
        </a-table-column>
        <a-table-column title="暂挂标记" :width="150">
          <template #cell="{ record }">
            <a-tag v-for="f in record.hold_flags" :key="f" size="small" class="st-tag st-tag--red en-tag">{{ HOLD_FLAG[f] ?? f }}</a-tag>
            <span v-if="!record.hold_flags.length" class="en-sub">—</span>
          </template>
        </a-table-column>
        <a-table-column title="冲正原因 / 指向" :width="170">
          <template #cell="{ record }">
            <template v-if="record.reversal_reason || record.reverses_entry_id">
              <div>{{ record.reversal_reason ? REVERSAL_REASON[record.reversal_reason] ?? record.reversal_reason : '' }}</div>
              <div v-if="record.reverses_entry_id" class="en-sub"><CopyText :text="record.reverses_entry_id" display="原明细" :mono="false" /></div>
            </template>
            <span v-else class="en-sub">—</span>
          </template>
        </a-table-column>
        <a-table-column title="对账单" :width="170">
          <template #cell="{ record }"><span class="st-num en-mono">{{ record.statement_no || '—' }}</span></template>
        </a-table-column>
        <a-table-column title="操作" :width="200" fixed="right">
          <template #cell="{ record }">
            <template v-if="record.pending_action">
              <a-tag size="small" class="st-tag st-tag--orange">待复核：{{ ENTRY_ACTION[record.pending_action] }}</a-tag>
              <a-space v-if="isSuper" :size="2">
                <a-button type="text" size="small" @click="openReview(record, 'approve')">通过</a-button>
                <a-button type="text" size="small" status="danger" @click="openReview(record, 'reject')">驳回</a-button>
              </a-space>
            </template>
            <a-space v-else :size="2" wrap>
              <a-button v-if="record.type !== 'reversal'" type="text" size="small" @click="openAct(record, 'hold')">暂挂</a-button>
              <a-button v-if="record.hold_flags.length" type="text" size="small" @click="openAct(record, 'release_hold')">解除暂挂</a-button>
              <a-button v-if="(record.type === 'deal' || record.type === 'probe') && record.status !== 'reversed'" type="text" size="small" status="danger" @click="openAct(record, 'void')">判定不结算</a-button>
            </a-space>
          </template>
        </a-table-column>
      </template>
      <template #empty>
        <EmptyState v-if="list.error.value" title="加载失败"><a-button @click="list.load()">重试</a-button></EmptyState>
        <EmptyState v-else title="没有符合条件的结算明细" compact />
      </template>
    </a-table>

    <a-modal :mask-closable="false" v-model:visible="actVisible" :title="ENTRY_ACTION[act]" :width="520" :ok-text="act === 'void' ? '提交' : fourEyesText('提交复核', '提交')" :ok-loading="actLoading" :ok-button-props="act === 'void' ? { status: 'danger' } : undefined" :on-before-ok="submitAct" unmount-on-close>
      <a-alert :type="act === 'void' ? 'warning' : 'info'" class="en-alert">
        <template v-if="act === 'void'">判定不结算后，该笔收入全额冲正，买家款项与服务费原路退回。{{ reviewNoteText }}</template>
        <template v-else-if="act === 'hold'">暂挂后该明细不进入对账单、不能转入余额。{{ reviewNoteText }}</template>
        <template v-else>只解除所选标记，其他标记不受影响。{{ reviewNoteText }}</template>
      </a-alert>
      <a-form layout="vertical" :model="actForm">
        <a-form-item v-if="act !== 'void'" label="暂挂标记" required :validate-status="actErrors.flag ? 'error' : undefined" :help="actErrors.flag || undefined">
          <a-select v-model="actForm.flag" :options="actFlagOpts" placeholder="选择具体标记" />
        </a-form-item>
        <a-form-item label="原因" required :validate-status="actErrors.reason ? 'error' : undefined" :help="actErrors.reason || undefined">
          <a-textarea v-model="actForm.reason" :max-length="500" :auto-size="{ minRows: 3 }" />
        </a-form-item>
      </a-form>
    </a-modal>

    <ReasonModal v-model:visible="reviewVisible" :title="reviewDecision === 'approve' ? '复核通过' : '驳回'" :width="480" label="复核意见" :placeholder="reviewDecision === 'reject' ? '驳回意见（必填）' : '复核意见（选填）'" :required="reviewDecision === 'reject'" :max-length="500" :danger="reviewDecision === 'reject'" :submit="submitReview">
      <p v-if="target?.pending_action">待复核操作：{{ ENTRY_ACTION[target.pending_action] }}（明细 <span class="st-num">{{ target.id }}</span>）。{{ fourEyesText('发起人不能复核自己的单。', '') }}</p>
    </ReasonModal>
  </div>
</template>

<style scoped>
.en-filter { margin-bottom: 12px; row-gap: 8px; }
.en-mono { font-size: 12px; }
.en-sub { font-size: 12px; color: var(--st-text-3); }
.en-bad { font-size: 12px; color: var(--st-danger); font-weight: 600; }
.en-tag { margin: 0 4px 4px 0; }
.en-alert { margin-bottom: 12px; }
:deep(.en-row--bad .arco-table-td) { background: var(--st-danger-light); }
.en-name { font-size: 13px; color: var(--st-text-1); }
</style>
