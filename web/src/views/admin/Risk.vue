<script setup lang="ts">
/**
 * 风控事件及其自动处置复核。
 * 风控事件：运营、超管处理（必填处理结论），财务只读。
 * 关联交易线索：财务确认或排除（单管理员模式下发起即生效；关掉该模式时超管复核）；确认后生成全额冲正（related_party），卖家不结算、买家按原来源退回。
 * 对账差异不在这里，在「引擎与对账」页签。
 * 风控事件默认看「待人工复核」（暂停挂牌 / 暂停结算 / 拦截 Key），告警类单独一栏（由系统自动关闭），
 * 都按处置严重程度排序；涉及对象做成链接（用户、Key、资产打开用户抽屉，挂牌打开挂牌详情）；处理弹窗按事件给一键操作，与结论一次提交。
 * 告警类只通知运营（员工通知推一次），由系统自动关闭，删除批量「已知悉关闭」。关联交易线索的卖家 / 买家用用户选择器，筛选写进地址栏。
 * 风控事件可按用户筛（?user=usr_…，事件对象所属用户：用户本人 / 资产与挂牌的卖家 / Key 的持有人）；带 user 进入时落在「全部」页签、全部状态。
 */
import StreamReview from '@/components/StreamReview.vue'
import { streamReview } from '@/components/streamReview'
import TabCount from '@/components/TabCount.vue'
import { listCounts } from '@/api/admin/list-counts'
import { computed, onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import { queryStr, useQueryTab } from '@/utils/route-query'
import { useDrawerId } from '@/utils/drawer-id'
import SampleReview from './SampleReview.vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import CopyText from '@/components/CopyText.vue'
import AutoTag from '@/components/AutoTag.vue'
import UserPicker from '@/components/UserPicker.vue'
import { getAdminListing, type AdminListing } from '@/api/admin/reviews'
import { useRoute } from 'vue-router'
import {
  confirmRelatedParty,
  dismissRelatedParty,
  listRelatedParties,
  listRiskEvents,
  reviewRelatedParty,
  reviewRiskEvent,
  type RelatedPartyLead,
  type RelatedSignal,
  type RiskAction,
  type RiskEvent,
  type RiskQuickOp,
  type RiskStatus,
} from '@/api/admin/risk'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import { dateRangeQuery, EVIDENCE_KEY, fourEyesText, humanNote, prettyJson, RELATED_SIGNAL, RISK_ACTION, RISK_RULE, RISK_STATUS, RISK_SUBJECT, riskActionText, toastErr } from './admin2/helpers'
import { usePaged } from './admin2/usePaged'
import { CONCLUSION_TEXT, pickQuickOp, QUICK_OP } from '@/utils/risk-quick-op'
import LabelTag from './admin2/LabelTag.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import UserDrawer from './Users/UserDrawer.vue'
import ReviewDrawer from './Reviews/ReviewDrawer.vue'
import { useAutoQuery } from '@/composables/auto-query'

const session = useAdminSessionStore()
const isSuper = computed(() => session.role === 'super')
const canReviewEvent = computed(() => session.hasRole(['ops']))
const canSeeLinks = computed(() => session.hasRole(['finance']))

// 地址栏 ?tab=events|links（待办直达带 tab=events）；看不到关联交易的角色一律落在事件页签
const tab = useQueryTab<'events' | 'links'>(['events', 'links'] as const, 'events', { clear: ['id'] })
if (tab.value === 'links' && !canSeeLinks.value) tab.value = 'events'
const counts = reactive<{ events: number | null; links: number | null }>({ events: null, links: null })

/** 事件类型（rule_code → 中文）；后端也会给 summary */
const RULES = RISK_RULE

// ---- 风控事件 ----
const route = useRoute()
// 待办直达：?status=pending&human=true（只看需要人判断的，与待办同口径）。
// 从菜单进来也默认勾「只看需人判断」，页签角标同样按这个口径算，三处数字一致；取消勾选才看全部待复核。
// 用户详情「相关记录」带 ?user=usr_…（只看这个用户的事件）且没带 status 时看全部状态
const qUser = queryStr(route.query.user).startsWith('usr_') ? queryStr(route.query.user) : ''
const ef = reactive<{ status: RiskStatus | ''; rule_code: string; action: RiskAction | ''; range: string[]; human: boolean; user_id: string }>({
  // 合并告警的事件状态不一时链接带 status=all：读作「全部状态」（不向后端传 status）
  status: (route.query.status === 'all' || (qUser && !queryStr(route.query.status))
    ? ''
    : ['pending', 'confirmed', 'dismissed'].includes(route.query.status as string)
      ? route.query.status
      : 'pending') as RiskStatus | '',
  // 财务待办直达带 rule_code（「采购单台账核对不平」「疑似重复退回」），同时带 human=false（「只看需人判断」不含它们）
  rule_code: typeof route.query.rule_code === 'string' ? route.query.rule_code : '',
  action: '',
  range: [],
  human: route.query.human !== 'false',
  user_id: qUser,
})
// 默认页签 review（系统已处置、需你复核）/ alert（告警）/ all（全部，原来的筛选）。
// 地址栏带了 status / human / rule_code（待办直达）而没带 view 的，落在「全部」，与待办同口径。
type EventView = 'review' | 'alert' | 'all'
const VIEWS = ['review', 'alert', 'all'] as const
// user 只认 usr_ 开头的合法值（UserPicker 回填同口径），非法值忽略、不改变落点页签
const explicitFilter = qUser !== '' || ['status', 'human', 'rule_code'].some((k) => queryStr(route.query[k]) !== '')
const view = useQueryTab<EventView>(VIEWS, explicitFilter ? 'all' : 'review', { key: 'view', clear: ['id'] })
const viewCounts = reactive<{ review: number | null; alert: number | null }>({ review: null, alert: null })
const events = usePaged<RiskEvent>((pq) =>
  view.value === 'all'
    ? listRiskEvents({
        ...pq,
        view: 'all',
        status: ef.status || undefined,
        rule_code: ef.rule_code || undefined,
        action: ef.action || undefined,
        // 「只看需人判断」只对待复核有意义（后端会加 status = 待复核），选了其他状态时不带
        human: ef.human && ef.status === 'pending' ? 'true' : undefined,
        user_id: ef.user_id || undefined,
        ...dateRangeQuery(ef.range),
      })
    : listRiskEvents({ ...pq, view: view.value, sort: 'severity', rule_code: ef.rule_code || undefined, user_id: ef.user_id || undefined, ...dateRangeQuery(ef.range) }),
)
function onView(v: string | number | boolean) {
  view.value = v as EventView
  events.reload()
}

// ---- 涉及对象做成链接 ----
const userDrawer = ref(false)
const userId = ref<string | null>(null)
const listingDrawer = ref(false)
const listingObj = ref<AdminListing | null>(null)
function openUser(id: string | null | undefined) {
  if (!id) return
  userId.value = id
  userDrawer.value = true
}
async function openSubject(e: RiskEvent) {
  if (e.subject_type === 'user') return openUser(e.subject_id)
  if (e.subject_type === 'listing') {
    try {
      listingObj.value = await getAdminListing(e.subject_id)
      listingDrawer.value = true
    } catch {
      /* 接口层已提示（挂牌可能已删除） */
    }
    return
  }
  // 资产、Key 没有单独的抽屉：打开所属用户（用户抽屉里有挂牌与 Key 数）
  openUser(e.subject_user_id)
}
const statusOpts = Object.entries(RISK_STATUS).map(([value, d]) => ({ value, label: value === 'confirmed' ? '已处理·确认' : value === 'dismissed' ? '已处理·排除' : d.label }))
const ruleOpts = Object.entries(RULES).map(([value, label]) => ({ value, label }))
const actionOpts = Object.entries(RISK_ACTION).map(([value, label]) => ({ value, label }))
function resetEvents() {
  Object.assign(ef, { status: 'pending', rule_code: '', action: '', range: [], human: true, user_id: '' })
  events.reload()
  eventsQuery.sync()
}
const evDetail = (e: RiskEvent) => {
  const d = e.evidence as Record<string, unknown> | null | undefined
  return (d && typeof d.detail === 'string' ? d.detail : '') || ''
}
const evRefs = (e: RiskEvent) => {
  const d = (e.evidence ?? {}) as Record<string, unknown>
  return Object.entries(d)
    .filter(([k, v]) => typeof v === 'string' && v !== '' && k in EVIDENCE_KEY)
    .map(([k, v]) => ({ k, label: EVIDENCE_KEY[k], v: v as string }))
}

const drawer = ref(false)
const current = ref<RiskEvent | null>(null)
const rv = reactive<{ status: 'confirmed' | 'dismissed'; note: string; op: RiskQuickOp | '' }>({ status: 'confirmed', note: '', op: '' })
/** 一键操作（utils/risk-quick-op.ts）：选了操作后结论由操作决定、不再单独选择，处理说明按操作预填（可改） */
function pickOp(op: RiskQuickOp | '') {
  Object.assign(rv, pickQuickOp(rv, op))
  rvError.value = ''
}
const rvError = ref('')
const rvLoading = ref(false)
function openEvent(e: RiskEvent) {
  current.value = e
  Object.assign(rv, { status: 'confirmed', note: '', op: '' })
  rvError.value = ''
  drawer.value = true
}
// 链接直达 ?id=rsk_…：先在当前列表里找，没有就按编号取
async function openEventById(id: string) {
  try {
    const e = events.items.value.find((x) => x.id === id) ?? (await listRiskEvents({ id, page_size: 1 })).items?.[0]
    if (e) openEvent(e)
    else Message.warning('没有找到这条风控事件')
  } catch {
    /* http 已提示 */
  }
}
useDrawerId({ visible: () => drawer.value, id: () => current.value?.id, open: openEventById, prefixes: ['rsk_'], active: () => tab.value === 'events' })
async function submitReview() {
  if (!current.value) return
  if (!rv.note.trim()) {
    rvError.value = '请填写处理结论'
    return
  }
  rvLoading.value = true
  try {
    const r = await reviewRiskEvent(current.value.id, { status: rv.status, note: rv.note.trim(), op: rv.op || undefined }, { silent: true })
    current.value = r
    Message.success(rv.op ? `已${QUICK_OP[rv.op].label}并登记处理结论` : '已登记处理结论')
    events.load()
    loadCounts()
  } catch (e) {
    toastErr(e)
  } finally {
    rvLoading.value = false
  }
}

// ---- 关联交易线索 ----
const lf = reactive<{ status: RiskStatus | ''; kind: '' | 'auto' | 'suspect'; signal: RelatedSignal | ''; seller_id: string; buyer_id: string; pending: boolean }>({
  status: 'pending',
  kind: '',
  signal: '',
  seller_id: queryStr(route.query.seller_id),
  buyer_id: queryStr(route.query.buyer_id),
  pending: false,
})
const links = usePaged<RelatedPartyLead>((pq) =>
  listRelatedParties({
    ...pq,
    status: lf.status || undefined,
    kind: lf.kind || undefined,
    signal: lf.signal || undefined,
    seller_id: lf.seller_id.trim() || undefined,
    buyer_id: lf.buyer_id.trim() || undefined,
    pending_review: lf.pending ? 'true' : undefined,
  }),
)
const signalOpts = Object.entries(RELATED_SIGNAL).map(([value, label]) => ({ value, label }))
function resetLinks() {
  Object.assign(lf, { status: 'pending', kind: '', signal: '', seller_id: '', buyer_id: '', pending: false })
  links.reload()
  linksQuery.sync()
}

type LinkOp = 'confirm' | 'dismiss' | 'approve' | 'reject'
const linkOpVisible = ref(false)
const linkOp = ref<LinkOp>('confirm')
const linkTarget = ref<RelatedPartyLead | null>(null)
const LINK_META: Record<LinkOp, { title: string; tip: string; ok: string; danger: boolean; required: boolean }> = {
  confirm: {
    title: '确认关联交易',
    get tip() {
      return fourEyesText('提交后需超管复核。复核通过将', '提交后立即生效，将') + '生成全额冲正：卖家不予结算，平台服务费同比例退回，款项按原扣费来源退回买家。'
    },
    ok: '提交确认',
    danger: true,
    required: true,
  },
  dismiss: {
    title: '排除关联',
    get tip() {
      return fourEyesText('提交后需超管复核。复核通过后', '提交后立即生效，') + '该线索的暂挂解除，明细回到正常结算。'
    },
    ok: '提交排除',
    danger: false,
    required: true,
  },
  approve: {
    title: '复核通过',
    get tip() {
      return fourEyesText('复核人不能是发起人。', '复核通过后按发起的结论生效。')
    },
    ok: '通过',
    danger: false,
    required: false,
  },
  reject: { title: '驳回', tip: '驳回后线索回到待处理，可重新发起。', ok: '驳回', danger: true, required: true },
}
function openLinkOp(l: RelatedPartyLead, op: LinkOp) {
  linkTarget.value = l
  linkOp.value = op
  linkOpVisible.value = true
}
async function doLinkOp(note: string) {
  const l = linkTarget.value
  if (!l) return
  try {
    const op = linkOp.value
    let decided = false
    if (op === 'confirm' || op === 'dismiss') {
      const r = await (op === 'confirm' ? confirmRelatedParty : dismissRelatedParty)(l.id, { note }, { silent: true })
      // 单管理员模式下发起即生效，返回的线索已是终态
      decided = r.status !== 'pending'
    } else if (l.pending_action) await reviewRelatedParty(l.id, l.pending_action, { decision: op, note: note || undefined }, { silent: true })
    if (op === 'confirm' || op === 'dismiss') Message.success(decided ? '已生效' : fourEyesText('已提交，等待超管复核', '已提交，待复核'))
    else Message.success('复核已完成')
    links.load()
    loadCounts()
  } catch (e) {
    toastErr(e)
    throw e
  }
}
/** 四眼规则挡住我（自己发起的单）；单管理员模式下恒为 false */
const isMine = (id: string | null) => session.blockedBySelf(id)

/** 页签数字一次取齐（GET /admin/list-counts，口径同各列表） */
async function loadCounts() {
  const n = await listCounts({
    // 角标与总览待办同口径：只算需要人判断的待复核
    events: ['/admin/risk-events', { status: 'pending', human: 'true' }],
    links: canSeeLinks.value ? ['/admin/related-parties', { status: 'pending' }] : null,
    review: ['/admin/risk-events', { view: 'review' }],
    alert: ['/admin/risk-events', { view: 'alert' }],
  })
  const [e, l, vr, va] = [n.events, n.links, n.review, n.alert]
  Object.assign(counts, { events: e, links: l })
  Object.assign(viewCounts, { review: vr, alert: va })
}
function onTab(k: string | number) {
  tab.value = k as 'events' | 'links'
  if (tab.value === 'events') events.reload()
  else links.reload()
}

onMounted(() => {
  if (tab.value === 'links') links.reload()
  else events.reload()
  loadCounts()
})
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const eventsQuery = useAutoQuery({ instant: () => [ef.status, ef.rule_code, ef.user_id, ef.action, ef.range, ef.human], run: () => events.reload() })
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const linksQuery = useAutoQuery({ instant: () => [lf.status, lf.kind, lf.signal, lf.seller_id, lf.buyer_id, lf.pending], run: () => links.reload() })
</script>

<template>
  <div class="st-page">
    <PageHeader description="看系统命中的事件并登记处理结论，确认或排除关联交易线索。" :help="fourEyesText('关联交易线索由财务发起确认或排除、超管复核。告警类只通知，由系统自动关闭（带「系统自动」标签）。', '关联交易线索确认或排除后立即生效。告警类只通知，由系统自动关闭（带「系统自动」标签）。')">
      <template #extra><SampleReview /></template>
    </PageHeader>
    <div class="st-card">
      <a-tabs :active-key="tab" @change="onTab">
        <a-tab-pane key="events">
          <template #title>风控事件 <TabCount :count="counts.events" /></template>
        </a-tab-pane>
        <a-tab-pane v-if="canSeeLinks" key="links">
          <template #title>关联交易线索 <TabCount :count="counts.links" /></template>
        </a-tab-pane>
      </a-tabs>

      <template v-if="tab === 'events'">
        <a-radio-group :model-value="view" type="button" class="rk-views" @change="onView">
          <a-radio value="review">待人工复核<TabCount :count="viewCounts.review" /></a-radio>
          <a-radio value="alert">告警<TabCount :count="viewCounts.alert" kind="total" /></a-radio>
          <a-radio value="all">全部</a-radio>
        </a-radio-group>
        <div v-if="view !== 'all'" class="rk-view-tip">
          <template v-if="view === 'review'">按严重程度排序。持续断流需核查交付情况，系统不会因此自动停单。</template>
          <template v-else>系统将跟踪恢复情况。断流告警复查后仍连续两小时异常，会转入待人工复核。</template>
        </div>
        <a-form :model="ef" layout="inline" class="rk-filter" @submit="eventsQuery.flush()" @keydown.enter="eventsQuery.flush()">
          <a-form-item v-if="view === 'all'" label="状态"><a-select v-model="ef.status" :options="statusOpts" allow-clear placeholder="全部" style="width: 130px" /></a-form-item>
          <a-form-item label="类型"><a-select v-model="ef.rule_code" :options="ruleOpts" allow-clear allow-search placeholder="全部" style="width: 180px" /></a-form-item>
          <a-form-item label="用户"><UserPicker v-model="ef.user_id" query-key="user" width="200px" /></a-form-item>
          <a-form-item v-if="view === 'all'" label="系统处置"><a-select v-model="ef.action" :options="actionOpts" allow-clear placeholder="全部" style="width: 130px" /></a-form-item>
          <a-form-item label="时间"><a-range-picker v-model="ef.range" value-format="YYYY-MM-DD" style="width: 240px" /></a-form-item>
          <a-form-item v-if="view === 'all'">
            <a-tooltip content="不含由系统自动关闭的仅记录类与告警类事件，以及在业务队列处理的关联交易、集中度事件">
              <a-checkbox v-model="ef.human" :disabled="ef.status !== 'pending'">仅看需人工处理</a-checkbox>
            </a-tooltip>
          </a-form-item>
          <a-form-item>
            <a-space>
              <a-button @click="resetEvents">重置</a-button>
            </a-space>
          </a-form-item>
        </a-form>
        <a-table size="small"
          row-key="id"
          :data="events.items.value"
          :loading="events.loading.value"
          :pagination="events.pager"
          :scroll="{ x: 1150 }"
          @page-change="events.onPageChange"
          @page-size-change="events.onPageSizeChange"
        >
          <template #columns>
            <a-table-column title="时间" :width="150"><template #cell="{ record }">{{ formatTime(record.created_at) }}</template></a-table-column>
            <a-table-column title="类型" :width="150">
              <template #cell="{ record }">
                <div>{{ RULES[record.rule_code] ?? record.summary }}</div>
                <div v-if="record.rule_code === 'stream_delivery_risk'" class="rk-sub">{{ streamReview(record.evidence, record.subject_id)?.label }}</div>
              </template>
            </a-table-column>
            <a-table-column title="涉及用户" :width="150">
              <template #cell="{ record }">
                <template v-if="record.subject_user_id">
                  <a class="rk-link" @click="openUser(record.subject_user_id)">{{ record.subject_user_name || record.subject_user_id }}</a>
                  <div class="st-num rk-mono rk-sub">{{ record.subject_user_id }}</div>
                </template>
                <span v-else class="rk-sub">—</span>
              </template>
            </a-table-column>
            <a-table-column title="涉及对象" :width="180">
              <template #cell="{ record }">
                <div class="rk-sub">{{ RISK_SUBJECT[record.subject_type] ?? record.subject_type }}</div>
                <a class="rk-link" @click="openSubject(record)">{{ record.subject_label || record.subject_id }}</a>
                <CopyText v-if="record.subject_label" :text="record.subject_id" />
              </template>
            </a-table-column>
            <a-table-column title="摘要"><template #cell="{ record }">{{ evDetail(record) || record.summary }}</template></a-table-column>
            <!-- 「系统已做的处置」并入状态列第二行 -->
            <a-table-column title="状态 / 系统处置" :width="150">
              <template #cell="{ record }">
                <LabelTag :map="RISK_STATUS" :value="record.status" />
                <div><a-tag size="small" class="st-tag" :class="record.action === 'record_only' || record.action === 'alert' ? 'st-tag--gray' : 'st-tag--orange'">{{ riskActionText(record) }}</a-tag></div>
                <AutoTag v-if="record.auto_rule" :label="record.auto_rule_label" :rule="record.auto_rule" />
                <AutoTag v-else-if="record.auto_repeat_at && record.status === 'pending'" repeat />
              </template>
            </a-table-column>
            <a-table-column title="操作" :width="90" fixed="right">
              <template #cell="{ record }">
                <a-button type="text" size="small" @click="openEvent(record)">{{ record.status === 'pending' && canReviewEvent ? '处理' : '查看' }}</a-button>
              </template>
            </a-table-column>
          </template>
          <template #empty>
            <EmptyState v-if="events.error.value" title="加载失败"><a-button @click="events.load()">重试</a-button></EmptyState>
            <EmptyState v-else title="没有符合条件的风控事件" compact />
          </template>
        </a-table>
      </template>

      <template v-else>
        <a-form :model="lf" layout="inline" class="rk-filter" @submit="linksQuery.flush()" @keydown.enter="linksQuery.flush()">
          <a-form-item label="状态"><a-select v-model="lf.status" :options="statusOpts" allow-clear placeholder="全部" style="width: 130px" /></a-form-item>
          <a-form-item label="类别">
            <a-select v-model="lf.kind" allow-clear placeholder="全部" style="width: 130px" :options="[{ value: 'auto', label: '自动暂挂' }, { value: 'suspect', label: '抽查线索' }]" />
          </a-form-item>
          <a-form-item label="关联依据"><a-select v-model="lf.signal" :options="signalOpts" allow-clear placeholder="全部" style="width: 150px" /></a-form-item>
          <a-form-item label="卖家"><UserPicker v-model="lf.seller_id" query-key="seller_id" width="200px" /></a-form-item>
          <a-form-item label="买家"><UserPicker v-model="lf.buyer_id" query-key="buyer_id" width="200px" /></a-form-item>
          <a-form-item><a-checkbox v-model="lf.pending">只看待复核</a-checkbox></a-form-item>
          <a-form-item>
            <a-space>
              <a-button @click="resetLinks">重置</a-button>
            </a-space>
          </a-form-item>
        </a-form>
        <a-table size="small" row-key="id" :data="links.items.value" :loading="links.loading.value" :pagination="links.pager" :scroll="{ x: 1130 }" @page-change="links.onPageChange" @page-size-change="links.onPageSizeChange">
          <template #columns>
            <a-table-column title="发现时间" :width="150"><template #cell="{ record }">{{ formatTime(record.detected_at) }}</template></a-table-column>
            <a-table-column title="卖家 / 买家" :width="170">
              <template #cell="{ record }">
                <div>卖家：<a class="rk-link" @click="openUser(record.seller_id)">{{ record.seller_name || record.seller_id }}</a></div>
                <div class="rk-sub">买家：<a class="rk-link" @click="openUser(record.buyer_id)">{{ record.buyer_name || record.buyer_id }}</a></div>
              </template>
            </a-table-column>
            <a-table-column title="关联依据" :width="150">
              <template #cell="{ record }">
                <div>{{ RELATED_SIGNAL[record.signal] ?? record.signal }}</div>
                <div class="rk-sub">{{ record.auto_hold ? '自动暂挂' : '仅列入抽查' }}</div>
              </template>
            </a-table-column>
            <a-table-column title="暂挂明细" align="right" :width="150">
              <template #cell="{ record }">
                {{ record.held_entries }} 笔 · <Money :value="record.held_gross_micros" />
                <div v-if="record.reversed_entries" class="rk-sub">已冲正 {{ record.reversed_entries }} 笔</div>
              </template>
            </a-table-column>
            <a-table-column title="状态" :width="170">
              <template #cell="{ record }">
                <LabelTag :map="RISK_STATUS" :value="record.status" />
                <div v-if="record.pending_action" class="rk-warn">待复核：{{ record.pending_action === 'confirm' ? '确认关联' : '排除' }}<template v-if="!session.singleAdmin && record.applicant_name">（{{ record.applicant_name }} 发起）</template></div>
                <div v-if="humanNote(record.requested_note)" class="rk-sub">{{ humanNote(record.requested_note) }}</div>
                <div v-if="humanNote(record.review_note)" class="rk-sub">复核：{{ humanNote(record.review_note) }}<template v-if="!session.singleAdmin && record.reviewer_name">（{{ record.reviewer_name }}）</template></div>
              </template>
            </a-table-column>
            <a-table-column title="证据" :width="170">
              <template #cell="{ record }"><span class="rk-sub">{{ (record.evidence as any)?.detail ?? '—' }}</span></template>
            </a-table-column>
            <a-table-column title="操作" :width="170" fixed="right">
              <template #cell="{ record }">
                <template v-if="record.status === 'pending'">
                  <template v-if="record.pending_action">
                    <template v-if="isSuper">
                      <span v-if="isMine(record.applicant_id)" class="rk-sub">待复核</span>
                      <a-space v-else :size="2">
                        <a-button type="text" size="small" @click="openLinkOp(record, 'approve')">通过</a-button>
                        <a-button type="text" size="small" status="danger" @click="openLinkOp(record, 'reject')">驳回</a-button>
                      </a-space>
                    </template>
                    <span v-else class="rk-sub">{{ fourEyesText('待超管复核', '待复核') }}</span>
                  </template>
                  <a-space v-else :size="2">
                    <a-button type="text" size="small" status="danger" @click="openLinkOp(record, 'confirm')">确认关联</a-button>
                    <a-button type="text" size="small" @click="openLinkOp(record, 'dismiss')">排除</a-button>
                  </a-space>
                </template>
                <span v-else class="rk-sub">—</span>
              </template>
            </a-table-column>
          </template>
          <template #empty>
            <EmptyState v-if="links.error.value" title="加载失败"><a-button @click="links.load()">重试</a-button></EmptyState>
            <EmptyState v-else title="没有符合条件的关联交易线索" compact />
          </template>
        </a-table>
      </template>
    </div>

    <a-drawer :mask-closable="false" v-model:visible="drawer" width="min(560px, 100vw)" :footer="false" unmount-on-close>
      <template #title>风控事件 <span v-if="current" class="st-num">{{ current.id }}</span></template>
      <template v-if="current">
        <a-descriptions :column="2" size="small" bordered>
          <a-descriptions-item label="类型" :span="2">{{ RULES[current.rule_code] ?? current.summary }}</a-descriptions-item>
          <a-descriptions-item label="涉及对象">{{ RISK_SUBJECT[current.subject_type] ?? current.subject_type }}<template v-if="current.subject_label"> · {{ current.subject_label }}</template></a-descriptions-item>
          <a-descriptions-item label="对象 ID"><a class="rk-link st-num" @click="openSubject(current)">{{ current.subject_id }}</a></a-descriptions-item>
          <a-descriptions-item v-if="current.subject_user_id" label="涉及用户" :span="2">
            <a class="rk-link" @click="openUser(current.subject_user_id)">{{ current.subject_user_name || '—' }}</a> <CopyText :text="current.subject_user_id" />
          </a-descriptions-item>
          <a-descriptions-item label="系统处置">{{ riskActionText(current) }}</a-descriptions-item>
          <a-descriptions-item label="状态"><LabelTag :map="RISK_STATUS" :value="current.status" /></a-descriptions-item>
          <a-descriptions-item label="发生时间" :span="2">{{ formatTime(current.created_at) }}</a-descriptions-item>
          <a-descriptions-item v-if="evDetail(current)" label="摘要" :span="2">{{ evDetail(current) }}</a-descriptions-item>
        </a-descriptions>
        <template v-if="evRefs(current).length">
          <div class="st-section-title rk-gap">关联单据</div>
          <div v-for="r in evRefs(current)" :key="r.k" class="rk-ref"><span class="rk-sub">{{ r.label }}</span> <CopyText :text="r.v" /></div>
        </template>
        <StreamReview v-if="current.rule_code === 'stream_delivery_risk'" :evidence="current.evidence" :listing-id="current.subject_id" :closed="current.status !== 'pending'" />
        <a-collapse v-if="current.evidence" :bordered="false" class="rk-gap">
          <a-collapse-item key="raw" header="原始数据">
            <pre class="rk-json">{{ prettyJson(current.evidence) }}</pre>
          </a-collapse-item>
        </a-collapse>

        <template v-if="current.status !== 'pending'">
          <div class="st-section-title rk-gap">处理结论</div>
          <div class="rk-quote">{{ current.review_note || '—' }}<div class="rk-sub">{{ current.auto_rule ? `系统自动（${current.auto_rule_label ?? current.auto_rule}）` : current.reviewer_name || '—' }} · {{ formatTime(current.reviewed_at) }}</div></div>
        </template>
        <template v-else-if="canReviewEvent">
          <div class="st-section-title rk-gap">登记处理结论</div>
          <a-form layout="vertical" :model="rv">
            <a-form-item v-if="current.quick_ops?.length" label="处置操作" extra="与处理结论一并提交">
              <a-radio-group :model-value="rv.op" type="button" @change="(v) => pickOp(v as RiskQuickOp | '')">
                <a-radio value="">只登记结论</a-radio>
                <a-radio v-for="op in current.quick_ops" :key="op" :value="op">{{ QUICK_OP[op].label }}</a-radio>
              </a-radio-group>
              <div v-if="rv.op" class="rk-sub rk-op-tip">{{ QUICK_OP[rv.op].tip }}；结论登记为「{{ CONCLUSION_TEXT[rv.status] }}」。</div>
            </a-form-item>
            <a-form-item v-if="!rv.op" label="结论" required>
              <a-radio-group v-model="rv.status" type="button">
                <a-radio value="confirmed">确认（属实）</a-radio>
                <a-radio value="dismissed">排除（误报）</a-radio>
              </a-radio-group>
            </a-form-item>
            <a-form-item label="处理结论" required :validate-status="rvError ? 'error' : undefined" :help="rvError || '写明核查过程与处理结果'">
              <a-textarea v-model="rv.note" :max-length="1000" :auto-size="{ minRows: 3 }" @input="rvError = ''" />
            </a-form-item>
            <div class="rk-btns"><a-button type="primary" :status="rv.op === 'delist' || rv.op === 'disable_key' ? 'danger' : undefined" :loading="rvLoading" @click="submitReview">{{ rv.op ? `${QUICK_OP[rv.op].label}并提交` : '提交' }}</a-button></div>
          </a-form>
        </template>
        <a-alert v-else type="info" class="rk-gap">财务只读：风控事件由运营或超管处理。</a-alert>
      </template>
    </a-drawer>

    <UserDrawer v-model:visible="userDrawer" :user-id="userId" />
    <ReviewDrawer v-model:visible="listingDrawer" mode="listing" :listing="listingObj" @changed="events.load()" />

    <ReasonModal
      v-model:visible="linkOpVisible"
      :title="LINK_META[linkOp].title"
      :tip="LINK_META[linkOp].tip"
      :label="linkOp === 'confirm' || linkOp === 'dismiss' ? '依据' : '复核意见'"
      :required="LINK_META[linkOp].required"
      :danger="LINK_META[linkOp].danger"
      :ok-text="LINK_META[linkOp].ok"
      :submit="doLinkOp"
    />
  </div>
</template>

<style scoped>
.rk-filter { margin-bottom: 12px; row-gap: 8px; }
.rk-sub { font-size: 12px; color: var(--st-text-3); }
.rk-warn { font-size: 12px; color: var(--st-warning); }
.rk-mono { font-size: 12px; }
.rk-gap { margin-top: 16px; }
.rk-ref { margin: 4px 0; }
.rk-json { background: var(--st-bg-page); border: 1px solid var(--st-table-line); border-radius: 4px; padding: 10px; font-size: 12px; font-family: var(--st-mono); white-space: pre-wrap; word-break: break-all; max-height: 320px; overflow: auto; }
.rk-quote { background: var(--st-bg-page); padding: 8px 10px; border-radius: 4px; }
.rk-btns { display: flex; justify-content: flex-end; }
.rk-views { margin-bottom: 8px; }
.rk-view-tip { font-size: 12px; color: var(--st-text-3); margin-bottom: 12px; }
.rk-link { color: var(--st-primary); cursor: pointer; }
.rk-op-tip { margin-top: 4px; }
</style>
