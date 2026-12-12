<script setup lang="ts">
/**
 * 「用户」页签：用户列表（运营看金额量级）+ 卖家档案修改（运营、超管）。
 * 调账单（财务、超管；超管在「待复核」复核）是独立页「调账记录」（/admin/adjustments），复用本组件：only = 'adjustments' 时只显示调账单列表，
 * user 预填用户筛选（用户详情「相关记录」带 ?user=usr_…）。
 * 默认显示全部状态（地址栏带 ?status= 时照常按它筛，工作台「调账复核」带 status=pending）；
 * 操作列只在当前页有可复核的单时显示（Users/adjust-view.ts）。
 */
import { computed, onMounted, reactive, ref } from 'vue'
import { useRoute } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import CopyText from '@/components/CopyText.vue'
import {
  listAdjustments,
  listAdminUsers,
  listSellerProfileChanges,
  reviewAdjustment,
  reviewSellerProfile,
  type Adjustment,
  type AdminUser,
  type ApprovalStatus,
  type KycTypeCode,
  type SellerProfileChange,
  type SellerStatusCode,
  type UserStatusCode,
} from '@/api/admin/users'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import { statusOptions } from '@/utils/status'
import { useDrawerId } from '@/utils/drawer-id'
import { queryStr } from '@/utils/route-query'
import { APPROVAL_STATUS, autoApproveText, humanNote, KYC_TYPE, toastErr, up, USER_STATUS } from '../admin2/helpers'
import { usePaged } from '../admin2/usePaged'
import LabelTag from '../admin2/LabelTag.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import FileLink from '../admin2/FileLink.vue'
import AmountCell from './AmountCell.vue'
import UserDrawer from './UserDrawer.vue'
import { initialAdjStatus, showAdjOps } from './adjust-view'
import { useRowClick } from '@/composables/row-click'
import UserPicker from '@/components/UserPicker.vue'
import { showsFormatError, useAutoQuery, type AutoQuerySource } from '@/composables/auto-query'

const session = useAdminSessionStore()
const isSuper = computed(() => session.role === 'super')
const canSeeProfile = computed(() => session.hasRole(['ops']))

type View = 'users' | 'adjustments' | 'profiles'
const props = defineProps<{ only?: 'adjustments'; status?: string; user?: string }>()
const view = ref<View>(props.only ?? 'users')

// ---- 用户 ----
const filters = reactive<{ keyword: string; status: UserStatusCode | ''; kyc_type: KycTypeCode | ''; sell_status: SellerStatusCode | '' }>({
  keyword: '',
  status: '',
  kyc_type: '',
  sell_status: '',
})
const kwError = ref('')
const users = usePaged<AdminUser>((pq) =>
  listAdminUsers({
    ...pq,
    keyword: filters.keyword.trim() || undefined,
    status: filters.status || undefined,
    kyc_type: filters.kyc_type || undefined,
    sell_status: filters.sell_status || undefined,
  }),
)
/** 返回 false 表示关键词格式不合法、没查；防抖 / 下拉触发时不报错（输入可能还没打完），回车或失焦才显示 */
function search(src: AutoQuerySource = 'manual') {
  const kw = filters.keyword.trim()
  // 后端：usr_ 按 ID；11 位按手机号、4 位按尾号；其他按企业名称（包含）或个人实名姓名（完全一致），至少 2 个字
  let err = ''
  if (kw && /^\d+$/.test(kw) && !/^\d{11}$/.test(kw) && !/^\d{4}$/.test(kw)) err = '数字只支持 11 位手机号或手机尾号 4 位'
  else if (kw && !/^\d+$/.test(kw) && !/^usr_/i.test(kw) && [...kw].length < 2) err = '企业名称或姓名至少 2 个字'
  if (err) {
    kwError.value = showsFormatError(src) ? err : ''
    return false
  }
  kwError.value = ''
  users.reload()
}
function reset() {
  Object.assign(filters, { keyword: '', status: '', kyc_type: '', sell_status: '' })
  kwError.value = ''
  users.reload()
  filterQuery.sync()
}
const userStatusOpts = Object.entries(USER_STATUS).map(([value, d]) => ({ value, label: d.label }))
const kycOpts = Object.entries(KYC_TYPE).map(([value, label]) => ({ value, label }))
const sellOpts = statusOptions('sellAbility').map((o) => ({ label: o.label, value: o.value.toLowerCase() }))

const drawer = ref(false)
const currentUser = ref<string | null>(null)
function openUser(id: string) {
  currentUser.value = id
  drawer.value = true
}
// 链接直达 ?id=usr_…：只由「用户」页签里的用户列表管（调账单页签复用本组件时不管）
const route = useRoute()
useDrawerId({
  visible: () => drawer.value,
  id: () => currentUser.value,
  open: openUser,
  prefixes: ['usr_'],
  active: () => props.only !== 'adjustments' && view.value === 'users' && ['', 'users'].includes(queryStr(route.query.tab)),
})

// ---- 调账单 ----
const ADJ_STATUSES = Object.keys(APPROVAL_STATUS)
const adjStatus = ref<ApprovalStatus | ''>(initialAdjStatus(props.status, ADJ_STATUSES) as ApprovalStatus | '')
const adjUser = ref(props.user ?? '')
const adjs = usePaged<Adjustment>((pq) => listAdjustments({ ...pq, status: adjStatus.value || undefined, user_id: adjUser.value.trim() || undefined }))
const adjOps = computed(() => showAdjOps(adjs.items.value, isSuper.value))
const LEDGER_LABEL: Record<string, string> = {
  cash_refundable: '充值余额·可退',
  cash_transferred: '充值余额·转入',
  gift: '赠送余额',
  pending: '卖出收入·待结算',
  payable: '卖出收入·可用',
  debt: '欠款',
  deposit: '保证金',
}
const adjReviewVisible = ref(false)
const adjApprove = ref(true)
const adjTarget = ref<Adjustment | null>(null)
function openAdjReview(a: Adjustment, approve: boolean) {
  adjTarget.value = a
  adjApprove.value = approve
  adjReviewVisible.value = true
}
async function doAdjReview(note: string) {
  if (!adjTarget.value) return
  try {
    await reviewAdjustment(adjTarget.value.id, { decision: adjApprove.value ? 'approve' : 'reject', note: note || undefined }, { silent: true })
    Message.success(adjApprove.value ? '已复核通过并记账' : '已驳回调账')
    adjs.load()
  } catch (e) {
    toastErr(e)
    throw e
  }
}
/** 四眼规则挡住我（自己发起的单）；单管理员模式下恒为 false */
const isMine = (applicant: string | null) => session.blockedBySelf(applicant)

// ---- 卖家档案修改 ----
const pcStatus = ref<ApprovalStatus | ''>('pending')
const pcs = usePaged<SellerProfileChange>((pq) => listSellerProfileChanges({ ...pq, status: pcStatus.value || undefined }))
const pcReviewVisible = ref(false)
const pcApprove = ref(true)
const pcTarget = ref<SellerProfileChange | null>(null)
function openPcReview(c: SellerProfileChange, approve: boolean) {
  pcTarget.value = c
  pcApprove.value = approve
  pcReviewVisible.value = true
}
async function doPcReview(opinion: string) {
  if (!pcTarget.value) return
  try {
    await reviewSellerProfile(pcTarget.value.user_id, { approve: pcApprove.value, opinion: opinion || undefined }, { silent: true })
    Message.success(pcApprove.value ? '已复核通过，卖家档案已更新' : '已驳回')
    pcs.load()
  } catch (e) {
    toastErr(e)
    throw e
  }
}
const autoText = autoApproveText
function changeText(c: SellerProfileChange) {
  const out: string[] = []
  if (c.changes?.hold_days !== undefined) out.push(`观察期 ${c.before?.hold_days ?? '—'} → ${c.changes.hold_days} 天`)
  if (c.changes?.listing_limit !== undefined) out.push(`挂牌上限 ${c.before?.listing_limit ?? '—'} → ${c.changes.listing_limit}`)
  if (c.changes && 'auto_approve' in c.changes) out.push(`上架审核方式 ${autoText(c.before?.auto_approve)} → ${autoText(c.changes.auto_approve)}`)
  return out.join('；') || '—'
}

function switchView(v: string | number | boolean) {
  view.value = v as View
  if (view.value === 'users') users.reload()
  else if (view.value === 'adjustments') adjs.reload()
  else pcs.reload()
}

onMounted(() => (props.only === 'adjustments' ? adjs.reload() : users.reload()))
/** 整行点开详情 */
const rowClick = useRowClick((r: any) => openUser(r.id))
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const filterQuery = useAutoQuery({ instant: () => [filters.status, filters.kyc_type, filters.sell_status], text: () => [filters.keyword], run: (src) => search(src) })
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const adjsQuery = useAutoQuery({ instant: () => [adjStatus.value, adjUser.value], run: () => adjs.reload() })
</script>

<template>
  <div>
    <div v-if="!props.only && canSeeProfile" class="ut-view">
      <a-radio-group :model-value="view" type="button" @change="switchView">
        <a-radio value="users">用户列表</a-radio>
        <a-radio v-if="canSeeProfile" value="profiles">卖家档案修改</a-radio>
      </a-radio-group>
    </div>

    <template v-if="view === 'users'">
      <a-form :model="filters" layout="inline" class="ut-filter" @submit="filterQuery.flush()" @keydown.enter="filterQuery.flush()">
        <a-form-item label="搜索" :validate-status="kwError ? 'error' : undefined" :help="kwError || undefined">
          <a-input v-model="filters.keyword" allow-clear placeholder="用户 ID / 手机号 / 尾号 4 位 / 企业名称" style="width: 260px" @blur="filterQuery.blur()" />
        </a-form-item>
        <a-form-item label="账号状态"><a-select v-model="filters.status" :options="userStatusOpts" allow-clear placeholder="全部" style="width: 110px" /></a-form-item>
        <a-form-item label="实名"><a-select v-model="filters.kyc_type" :options="kycOpts" allow-clear placeholder="全部" style="width: 110px" /></a-form-item>
        <a-form-item label="卖出能力"><a-select v-model="filters.sell_status" :options="sellOpts" allow-clear placeholder="全部" style="width: 110px" /></a-form-item>
        <a-form-item>
          <a-space>
            <a-button @click="reset">重置</a-button>
          </a-space>
        </a-form-item>
      </a-form>
      <a-table :row-class="rowClick.rowClass" @row-click="rowClick.onRowClick" size="small"
        row-key="id"
        :data="users.items.value"
        :loading="users.loading.value"
        :pagination="users.pager"
        :scroll="{ x: 1120 }"
        @page-change="users.onPageChange"
        @page-size-change="users.onPageSizeChange"
      >
        <template #columns>
          <!-- 首列显示企业名或手机号，用户 ID 收成复制图标（悬停看完整编号） -->
          <a-table-column title="用户" :width="220">
            <template #cell="{ record }">
              <span class="ut-name">{{ record.enterprise_name || record.phone_masked }}</span>
              <a-tooltip :content="`复制用户 ID ${record.id}`"><CopyText :text="record.id" display="" success-text="已复制用户 ID" /></a-tooltip>
              <div v-if="record.enterprise_name" class="ut-ent">{{ record.phone_masked }}</div>
            </template>
          </a-table-column>
          <!-- 账号状态（正常 / 禁用）紧跟用户列；原来排在注册时间后，1280 宽时在屏幕外 -->
          <a-table-column title="状态" :width="80"><template #cell="{ record }"><LabelTag :map="USER_STATUS" :value="record.status" /></template></a-table-column>
          <a-table-column title="实名" :width="80"><template #cell="{ record }">{{ KYC_TYPE[record.kyc_type] ?? record.kyc_type }}</template></a-table-column>
          <a-table-column title="卖出能力" :width="100"><template #cell="{ record }"><StatusTag kind="sellAbility" :value="up(record.sell_status)" /></template></a-table-column>
          <a-table-column title="在售挂牌" align="right" :width="90"><template #cell="{ record }">{{ record.listed_count }}</template></a-table-column>
          <a-table-column title="余额（充值 / 赠送）" align="right" :width="170">
            <template #cell="{ record }"><AmountCell :amounts="record.amounts" k="cash_micros" /> / <AmountCell :amounts="record.amounts" k="gift_micros" /></template>
          </a-table-column>
          <a-table-column title="卖出收入（待结算 / 可用）" align="right" :width="190">
            <template #cell="{ record }">
              <AmountCell :amounts="record.amounts" k="income_pending_micros" /> / <AmountCell :amounts="record.amounts" k="income_payable_micros" />
            </template>
          </a-table-column>
          <a-table-column title="注册日期" :width="110"><template #cell="{ record }"><a-tooltip :content="formatTime(record.created_at)" mini>{{ formatTime(record.created_at, 'YYYY-MM-DD') }}</a-tooltip></template></a-table-column>
          <a-table-column title="操作" :width="80" fixed="right">
            <template #cell="{ record }"><a-button type="text" size="small" @click="openUser(record.id)">详情</a-button></template>
          </a-table-column>
        </template>
        <template #empty>
          <EmptyState v-if="users.error.value" title="加载失败"><a-button @click="users.load()">重试</a-button></EmptyState>
          <EmptyState v-else title="没有符合条件的用户" compact />
        </template>
      </a-table>
    </template>

    <template v-else-if="view === 'adjustments'">
      <a-form :model="{}" layout="inline" class="ut-filter" @submit="adjsQuery.flush()" @keydown.enter="adjsQuery.flush()">
        <a-form-item label="状态">
          <a-select v-model="adjStatus" :options="Object.entries(APPROVAL_STATUS).map(([value, d]) => ({ value, label: d.label }))" allow-clear placeholder="全部" style="width: 120px" />
        </a-form-item>
        <a-form-item label="用户"><UserPicker v-model="adjUser" /></a-form-item>
        <a-form-item v-if="!session.singleAdmin"><span class="ut-sub">调账单经超管复核后生效。</span></a-form-item>
      </a-form>
      <a-table size="small"
        row-key="id"
        :data="adjs.items.value"
        :loading="adjs.loading.value"
        :pagination="adjs.pager"
        :scroll="{ x: 1180 }"
        @page-change="adjs.onPageChange"
        @page-size-change="adjs.onPageSizeChange"
      >
        <template #columns>
          <a-table-column title="调账单" :width="160"><template #cell="{ record }"><span class="st-num ut-mono">{{ record.id }}</span></template></a-table-column>
          <a-table-column title="用户" :width="150">
            <template #cell="{ record }"><a class="ut-link st-num" @click="openUser(record.target_id)">{{ record.target_id }}</a></template>
          </a-table-column>
          <a-table-column title="科目" :width="120"><template #cell="{ record }">{{ LEDGER_LABEL[record.ledger] ?? record.ledger }}</template></a-table-column>
          <a-table-column title="金额" align="right" :width="120"><template #cell="{ record }"><Money :value="record.amount_micros" signed detail /></template></a-table-column>
          <a-table-column title="原因 / 凭证" :width="200">
            <template #cell="{ record }">
              {{ record.reason }}
              <div v-if="record.voucher_keys?.length"><FileLink :file-keys="record.voucher_keys" text="凭证" /></div>
            </template>
          </a-table-column>
          <a-table-column v-if="!session.singleAdmin" title="发起 / 复核" :width="150">
            <template #cell="{ record }">
              <div>{{ record.applicant_name || '—' }}</div>
              <div class="ut-sub">{{ record.reviewer_name || '—' }}</div>
            </template>
          </a-table-column>
          <!-- 时间并入状态列 -->
          <a-table-column title="状态 / 时间" :width="150">
            <template #cell="{ record }">
              <LabelTag :map="APPROVAL_STATUS" :value="record.status" />
              <div v-if="humanNote(record.review_note)" class="ut-sub">{{ humanNote(record.review_note) }}</div>
              <div class="ut-sub">{{ formatTime(record.created_at) }}</div>
            </template>
          </a-table-column>
          <a-table-column v-if="adjOps" title="操作" :width="130" fixed="right">
            <template #cell="{ record }">
              <template v-if="record.status === 'pending' && isSuper">
                <a-tooltip v-if="isMine(record.applicant_id)" content="发起人不可复核本人提交的调账单"><span class="ut-sub">待复核</span></a-tooltip>
                <a-space v-else :size="2">
                  <a-button type="text" size="small" @click="openAdjReview(record, true)">通过</a-button>
                  <a-button type="text" size="small" status="danger" @click="openAdjReview(record, false)">驳回</a-button>
                </a-space>
              </template>
              <span v-else class="ut-sub">—</span>
            </template>
          </a-table-column>
        </template>
        <template #empty>
          <EmptyState v-if="adjs.error.value" title="加载失败"><a-button @click="adjs.load()">重试</a-button></EmptyState>
          <EmptyState v-else title="没有调账记录" compact />
        </template>
      </a-table>
    </template>

    <template v-else>
      <a-form :model="{}" layout="inline" class="ut-filter">
        <a-form-item label="状态">
          <a-select v-model="pcStatus" :options="Object.entries(APPROVAL_STATUS).map(([value, d]) => ({ value, label: d.label }))" allow-clear placeholder="全部" style="width: 120px" @change="pcs.reload()" />
        </a-form-item>
        <a-form-item v-if="!session.singleAdmin"><span class="ut-sub">卖家档案修改经超管复核后生效。</span></a-form-item>
      </a-form>
      <a-table size="small" row-key="id" :data="pcs.items.value" :loading="pcs.loading.value" :pagination="pcs.pager" @page-change="pcs.onPageChange" @page-size-change="pcs.onPageSizeChange">
        <template #columns>
          <a-table-column title="用户" :width="170">
            <template #cell="{ record }"><a class="ut-link st-num" @click="openUser(record.user_id)">{{ record.user_id }}</a></template>
          </a-table-column>
          <a-table-column title="修改内容"><template #cell="{ record }">{{ changeText(record) }}</template></a-table-column>
          <a-table-column title="原因" :width="200" data-index="reason" />
          <a-table-column :title="session.singleAdmin ? '提交时间' : '发起'" :width="190">
            <template #cell="{ record }">
              <div v-if="!session.singleAdmin">{{ record.requested_by_name || '—' }}</div>
              <div class="ut-sub">{{ formatTime(record.requested_at) }}</div>
            </template>
          </a-table-column>
          <a-table-column title="状态" :width="140">
            <template #cell="{ record }">
              <LabelTag :map="APPROVAL_STATUS" :value="record.status" />
              <div v-if="humanNote(record.review_opinion)" class="ut-sub">{{ humanNote(record.review_opinion) }}</div>
            </template>
          </a-table-column>
          <a-table-column title="操作" :width="130">
            <template #cell="{ record }">
              <template v-if="record.status === 'pending' && isSuper">
                <span v-if="isMine(record.requested_by)" class="ut-sub">待复核</span>
                <a-space v-else :size="2">
                  <a-button type="text" size="small" @click="openPcReview(record, true)">通过</a-button>
                  <a-button type="text" size="small" status="danger" @click="openPcReview(record, false)">驳回</a-button>
                </a-space>
              </template>
              <span v-else class="ut-sub">—</span>
            </template>
          </a-table-column>
        </template>
        <template #empty>
          <EmptyState v-if="pcs.error.value" title="加载失败"><a-button @click="pcs.load()">重试</a-button></EmptyState>
          <EmptyState v-else title="没有卖家档案修改" compact />
        </template>
      </a-table>
    </template>

    <UserDrawer v-model:visible="drawer" :user-id="currentUser" @changed="users.load()" />
    <ReasonModal
      v-model:visible="adjReviewVisible"
      :title="adjApprove ? '复核通过调账' : '驳回调账'"
      label="复核意见"
      :required="!adjApprove"
      :tip="adjApprove ? '通过后立即记账（生成新流水），不可撤销；如需更正请再发起反向调账。' : undefined"
      :submit="doAdjReview"
      :danger="!adjApprove"
      :ok-text="adjApprove ? '通过并记账' : '驳回'"
    />
    <ReasonModal
      v-model:visible="pcReviewVisible"
      :title="pcApprove ? '复核通过卖家档案修改' : '驳回卖家档案修改'"
      label="复核意见"
      :required="!pcApprove"
      :submit="doPcReview"
      :danger="!pcApprove"
      :ok-text="pcApprove ? '通过' : '驳回'"
    />
  </div>
</template>

<style scoped>
.ut-view { margin-bottom: 12px; }
.ut-filter { margin-bottom: 12px; row-gap: 8px; }
.ut-sub { font-size: 12px; color: var(--st-text-3); }
.ut-mono { font-size: 12px; }
.ut-link { color: var(--st-primary); cursor: pointer; font-size: 12px; }
.ut-name { font-weight: 500; }
.ut-ent { font-size: 12px; color: var(--st-text-3); }
</style>
