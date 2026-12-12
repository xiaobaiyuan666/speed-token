<script setup lang="ts">
/**
 * 运行监控（/admin/system-status，菜单「系统 › 运行监控」）。运营、财务、超管。
 * 由原自动处理（/admin/automation）与运营总览的「引擎与对账」（Overview/EngineTab.vue）合并而成；旧地址重定向到这里（utils/admin-nav.ts）。
 * 页签（?tab=）：engine 引擎与对账（引擎状态、对账水位与核对不平）、overview 概况（系统内置规则今天 / 近 7 天处理次数、三组资金类单日熔断当天情况）、
 * reviews 人工复核申请（用户对系统自动不利结论申请复核，人工结论覆盖系统结论）、log 自动处理记录。
 * 规则一律内置、没有开关，原每周 5% 抽查页签已删除（旧地址 ?tab=samples 落到概况）；阈值在「系统设置 › 业务规则」修改。
 * 不带页签参数时按需要处理的事项选默认页签——有待复核申请打开复核申请，有红色异常打开运行与对账，其余打开自动处理
 * （Overview/egress.ts defaultSystemStatusTab）；「系统设置 › 自动化」页签取消，其「资金类」「用户可申请人工复核」标签与规则搜索搬到自动处理页签，
 * 旧地址 /admin/settings?tab=automation 重定向到这里（utils/admin-nav.ts settingsAutomationTarget）。
 * 「运行与对账」页签顶部加一行「财务口径」入口（运营总览、充值与退款、对账单、结算流水、调账记录、会计分录，按角色过滤；Overview/finance-links.ts）。
 */
import TabCount from '@/components/TabCount.vue'
import { computed, h, onBeforeUnmount, onMounted, reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Button, Message, Notification } from '@arco-design/web-vue'
import { autoObjectTarget } from '@/utils/admin-search'
import { settingRuleLink } from '@/utils/settings-nav'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import {
  decideAutoReview,
  getAutomationSummary,
  listAutoActions,
  listAutoReviews,
  type AutoAction,
  type AutoReview,
  type AutomationSummary,
} from '@/api/admin/automation'
import { formatMoney, formatTime } from '@/utils/format'
import { toastErr } from './admin2/helpers'
import AutoBasisView from '@/components/AutoBasisView.vue'
import { objectTypeLabel } from '@/utils/auto-basis'
import EngineTab from './Overview/EngineTab.vue'
import { defaultSystemStatusTab, hasTone, statusRows } from './Overview/egress'
import { getEngineStatus } from '@/api/admin/overview'
import { useAdminSessionStore } from '@/stores/admin-session'
import { SYSTEM_STATUS_TABS } from '@/utils/admin-nav'
import { filterAutoRules } from '@/utils/auto-basis'
import { usePaged } from './admin2/usePaged'
import { financeLinks } from './Overview/finance-links'
import { useAutoQuery } from '@/composables/auto-query'

type Tab = (typeof SYSTEM_STATUS_TABS)[number]
const TABS: readonly Tab[] = SYSTEM_STATUS_TABS
const route = useRoute()
const router = useRouter()
const admin = useAdminSessionStore()
const finLinks = computed(() => financeLinks((r) => admin.hasRole(r), admin.modules.accounting === true))
// 旧地址 ?tab=samples（删除的每周抽查）落到概况；不带页签参数时先为空，读到复核申请数与运行状态后再定（pickDefaultTab）
const tab = ref<Tab | ''>(TABS.includes(route.query.tab as Tab) ? (route.query.tab as Tab) : route.query.tab === 'samples' ? 'overview' : '')
const SELF = '/admin/system-status'
let left = false
onBeforeUnmount(() => {
  left = true
})
async function pickDefaultTab() {
  let red = false
  if (admin.hasRole(['ops', 'finance'])) {
    try {
      red = hasTone(statusRows(await getEngineStatus({ silent: true }), null, Date.now()), 'red')
    } catch {
      red = true // 运行状态读不到也按异常处理，打开运行与对账
    }
  }
  // 用户已自行切换，或等待期间已离开本页（此时 route 已指向新页面，不能再改地址）
  if (tab.value || left || route.path !== SELF) return
  tab.value = defaultSystemStatusTab(summary.value?.pending_reviews ?? 0, red)
  router.replace({ path: SELF, query: { ...route.query, tab: tab.value } })
  if (tab.value !== 'overview') load() // 概况数据进页时已读过
}
function onTab(k: string | number) {
  tab.value = k as Tab
  router.replace({ query: { ...route.query, tab: tab.value } })
  load()
}

const OUTCOME: Record<string, { label: string; color: string }> = {
  done: { label: '已自动处理', color: 'blue' },
  repeat: { label: '反复出现转人工', color: 'red' },
  tripped: { label: '超出单日限额转人工', color: 'orange' },
}
const REVIEW_STATUS: Record<string, { label: string; color: string }> = {
  pending: { label: '待复核', color: 'orange' },
  upheld: { label: '维持系统结论', color: 'gray' },
  overturned: { label: '已改判', color: 'green' },
}
const t = (v: string | null | undefined) => (v ? formatTime(v, 'YYYY-MM-DD HH:mm') : '—')
/** 对象编号的办理页（当前角色进不去的页面不给链接） */
function objLink(type: string | null | undefined, id: string | null | undefined): string | null {
  const to = autoObjectTarget(type, id)
  return to && admin.hasRole(router.resolve(to).meta.roles) ? to : null
}
/** 自动处理页签的规则搜索（原「系统设置 › 自动化」） */
const ruleKeyword = ref('')
const shownRules = computed(() => filterAutoRules(summary.value?.rules ?? [], ruleKeyword.value))

// ---- 概况 ----
const summary = ref<AutomationSummary | null>(null)
async function loadSummary() {
  try {
    summary.value = await getAutomationSummary({ silent: true })
  } catch {
    summary.value = null
  }
}

// ---- 人工复核申请 ----
const reviewFilter = ref<'pending' | 'upheld' | 'overturned' | 'all'>('pending')
const reviews = usePaged<AutoReview>((pq) => listAutoReviews({ ...pq, status: reviewFilter.value }))
const decide = reactive({ visible: false, row: null as AutoReview | null, decision: 'uphold' as 'uphold' | 'overturn' })
function openDecide(row: AutoReview, decision: 'uphold' | 'overturn') {
  Object.assign(decide, { visible: true, row, decision })
}
/** 维持系统结论预填常用说明（可改）；改判不预填，仍要求至少 5 字，因为结论原文会发给用户 */
const UPHOLD_NOTE = '经人工复核，系统处理依据充分、结果无误，维持系统结论。如有新的证据，可再次提交申诉。'
async function doDecide(conclusion: string) {
  if (!decide.row) return
  const row = decide.row
  const overturn = decide.decision === 'overturn'
  try {
    await decideAutoReview(row.id, { decision: decide.decision, conclusion }, { silent: true })
    // 改判只登记结论，恢复、退款等要到对应业务页办理；有办理页的对象在提示里直接给「去办理」
    const to = overturn ? objLink(row.object_type, row.object_id) : null
    if (to) {
      const n = Notification.success({
        title: '已登记改判结论并通知用户',
        content: `恢复、重新查验、退款等请到${objectTypeLabel(row.object_type)}页面办理（${row.object_id}）。`,
        duration: 10000,
        closable: true,
        footer: () =>
          h(Button, { type: 'primary', size: 'small', onClick: () => { n.close(); void router.push(to) } }, () => '去办理'),
      })
    } else {
      Message.success('已登记复核结论并通知用户')
    }
    reviews.load()
    loadSummary()
  } catch (e) {
    toastErr(e)
    throw e
  }
}

// ---- 记录 ----
// 待办「上月集中度自动放行汇总」带 ?rule= 直达这条规则的记录
const logFilter = reactive<{ rule: string; outcome: '' | 'done' | 'repeat' | 'tripped'; object_id: string }>({
  rule: typeof route.query.rule === 'string' ? route.query.rule : '',
  outcome: '',
  object_id: '',
})
const logs = usePaged<AutoAction>((pq) =>
  listAutoActions({ ...pq, rule: logFilter.rule || undefined, outcome: logFilter.outcome || undefined, object_id: logFilter.object_id.trim() || undefined }),
)

function load() {
  if (!tab.value || tab.value === 'engine') return
  if (tab.value === 'overview') loadSummary()
  else if (tab.value === 'reviews') reviews.reload()
  else logs.reload()
}
onMounted(async () => {
  if (!tab.value) {
    await loadSummary()
    await pickDefaultTab()
    return
  }
  loadSummary()
  if (tab.value !== 'overview' && tab.value !== 'engine') load()
})
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const logsQuery = useAutoQuery({ instant: () => [logFilter.rule, logFilter.outcome], text: () => [logFilter.object_id], run: () => logs.reload() })
</script>

<template>
  <div class="st-page">
    <PageHeader description="运行与对账状态，系统自动处理的事项与复核申请。" help="系统自动处理的每项操作均记入审计日志。" />
    <a-tabs :active-key="tab" type="rounded" class="au-tabs" @change="onTab">
      <a-tab-pane key="engine" title="运行与对账" />
      <a-tab-pane key="overview" title="自动处理" />
      <a-tab-pane key="reviews">
        <template #title>自动处理复核申请 <TabCount :count="summary?.pending_reviews" /></template>
      </a-tab-pane>
      <a-tab-pane key="log" title="处理记录" />
    </a-tabs>
    <div v-if="!tab" class="st-card au-pick"><a-spin /></div>
    <template v-else-if="tab === 'engine'">
      <div class="st-card au-fin">
        <span class="au-fin__label">财务口径</span>
        <a-tooltip v-for="l in finLinks" :key="l.to" :content="l.hint"><router-link :to="l.to" class="au-fin__link">{{ l.label }}</router-link></a-tooltip>
        <span class="au-sub">本页核对调用、计费与引擎记录是否一致；收支、结算与调账金额以这些页面为准。</span>
      </div>
      <EngineTab />
    </template>
    <div v-else class="st-card">

      <template v-if="tab === 'overview'">
        <a-alert type="info" class="au-alert">
          以下规则为系统内置，按设定条件自动执行并记入审计日志；同一对象 {{ summary?.repeat_window_days ?? 7 }} 天内被同类规则自动处理满 {{ summary?.repeat_max ?? 3 }} 次，
          第 {{ (summary?.repeat_max ?? 3) + 1 }} 次起转人工。金额上限、天数等阈值在<router-link v-if="admin.role === 'super'" :to="settingRuleLink('auto_repeat_window_days')">「系统设置 › 业务规则」</router-link><template v-else>「系统设置 › 业务规则」</template>中设置。
        </a-alert>
        <div class="st-section-title">资金类单日限额（次日 0 点重置）</div>
        <div class="au-cards">
          <div v-for="b in summary?.breakers ?? []" :key="b.group" class="st-card au-card" :class="{ 'is-tripped': b.tripped }">
            <div class="au-card__label">{{ b.label }}</div>
            <div class="au-card__v">{{ formatMoney(b.used_micros) }} <span class="au-sub">/ {{ formatMoney(b.cap_micros) }}</span></div>
            <div class="au-sub">{{ b.tripped ? '已达上限，今日其余事项转人工' : '正常' }}</div>
          </div>
        </div>
        <div class="st-section-title au-rules-head">
          <span>系统内置规则</span>
          <a-input-search v-model="ruleKeyword" allow-clear placeholder="搜索规则" size="small" style="width: 220px" />
        </div>
        <a-table size="small" row-key="name" :data="shownRules" :pagination="false">
          <template #columns>
            <a-table-column title="规则">
              <template #cell="{ record }">
                <div class="au-name">
                  {{ record.label }}
                  <a-tag v-if="record.fund" size="small" class="st-tag st-tag--orange">资金类</a-tag>
                  <a-tag v-if="record.adverse" size="small" class="st-tag st-tag--gray">用户可申请人工复核</a-tag>
                </div>
                <div v-if="record.desc" class="au-sub">{{ record.desc }}</div>
              </template>
            </a-table-column>
            <a-table-column title="今日自动处理" :width="120" align="right"><template #cell="{ record }">{{ record.done_today }}</template></a-table-column>
            <a-table-column title="近 7 天自动处理" :width="140" align="right"><template #cell="{ record }">{{ record.done_7d }}</template></a-table-column>
            <a-table-column title="近 7 天转人工" :width="130" align="right"><template #cell="{ record }">{{ record.manual_7d }}</template></a-table-column>
            <a-table-column title="最近一次" :width="150"><template #cell="{ record }">{{ t(record.last_at) }}</template></a-table-column>
          </template>
          <template #empty><EmptyState :title="ruleKeyword.trim() ? '没有符合条件的规则' : '还没有登记的自动处理规则'" compact /></template>
        </a-table>
      </template>

      <template v-else-if="tab === 'reviews'">
        <a-radio-group v-model="reviewFilter" type="button" class="au-bar" @change="reviews.reload()">
          <a-radio value="pending">待复核</a-radio>
          <a-radio value="upheld">维持</a-radio>
          <a-radio value="overturned">已改判</a-radio>
          <a-radio value="all">全部</a-radio>
        </a-radio-group>
        <a-table size="small" row-key="id" :data="reviews.items.value" :loading="reviews.loading.value" :pagination="reviews.pager" :scroll="{ x: 1100 }"
          @page-change="reviews.onPageChange" @page-size-change="reviews.onPageSizeChange">
          <template #columns>
            <a-table-column title="申请号" :width="190"><template #cell="{ record }"><span class="st-num">{{ record.request_no }}</span><div class="au-sub">{{ t(record.created_at) }}</div></template></a-table-column>
            <a-table-column title="用户" :width="150"><template #cell="{ record }">{{ record.user_name || record.user_id }}<div class="au-sub">{{ record.user_id }}</div></template></a-table-column>
            <a-table-column title="系统结论" :width="200"><template #cell="{ record }">{{ record.rule_label }}<div class="au-sub">{{ objectTypeLabel(record.object_type) }} · <router-link v-if="objLink(record.object_type, record.object_id)" class="st-num" :to="objLink(record.object_type, record.object_id)!">{{ record.object_id }}</router-link><template v-else>{{ record.object_id }}</template></div></template></a-table-column>
            <a-table-column title="用户理由"><template #cell="{ record }">{{ record.reason }}</template></a-table-column>
            <a-table-column title="状态" :width="160">
              <template #cell="{ record }">
                <a-tag size="small" class="st-tag" :class="`st-tag--${REVIEW_STATUS[record.status]?.color}`">{{ REVIEW_STATUS[record.status]?.label }}</a-tag>
                <div v-if="record.conclusion" class="au-sub">{{ record.conclusion }}</div>
                <div v-if="record.handler_name" class="au-sub">{{ record.handler_name }} · {{ t(record.handled_at) }}</div>
              </template>
            </a-table-column>
            <a-table-column title="操作" :width="150" fixed="right">
              <template #cell="{ record }">
                <a-space v-if="record.status === 'pending'" :size="2">
                  <a-button type="text" size="small" @click="openDecide(record, 'uphold')">维持</a-button>
                  <a-button type="text" size="small" status="warning" @click="openDecide(record, 'overturn')">改判</a-button>
                </a-space>
              </template>
            </a-table-column>
          </template>
          <template #expand-row="{ record }">
            <AutoBasisView :basis="record.auto_basis" title="系统处理依据" />
          </template>
          <template #empty>
            <EmptyState v-if="reviews.error.value" title="加载失败"><a-button @click="reviews.load()">重试</a-button></EmptyState>
            <EmptyState v-else title="没有自动处理复核申请" compact />
          </template>
        </a-table>
        <p class="au-sub">改判仅登记结论并通知用户；恢复、重新查验、退款等请在对应业务页面办理（点对象编号直达）。</p>
      </template>

      <template v-else>
        <a-form :model="logFilter" layout="inline" class="au-bar" @submit="logsQuery.flush()" @keydown.enter="logsQuery.flush()">
          <a-form-item label="规则">
            <a-select v-model="logFilter.rule" allow-clear placeholder="全部" style="width: 260px"
              :options="(summary?.rules ?? []).map((r) => ({ value: r.name, label: r.label }))" />
          </a-form-item>
          <a-form-item label="结果">
            <a-select v-model="logFilter.outcome" allow-clear placeholder="全部" style="width: 160px"
              :options="Object.entries(OUTCOME).map(([value, d]) => ({ value, label: d.label }))" />
          </a-form-item>
          <a-form-item label="对象"><a-input v-model="logFilter.object_id" allow-clear placeholder="订单号 / 挂牌编号 / 编号" style="width: 190px" /></a-form-item>
        </a-form>
        <a-table size="small" row-key="id" :data="logs.items.value" :loading="logs.loading.value" :pagination="logs.pager" :scroll="{ x: 1000 }"
          @page-change="logs.onPageChange" @page-size-change="logs.onPageSizeChange">
          <template #columns>
            <a-table-column title="时间" :width="150"><template #cell="{ record }">{{ t(record.created_at) }}</template></a-table-column>
            <a-table-column title="规则"><template #cell="{ record }">{{ record.rule_label }}</template></a-table-column>
            <a-table-column title="对象" :width="210"><template #cell="{ record }"><div class="au-sub">{{ objectTypeLabel(record.object_type) }}</div><div class="st-num"><router-link v-if="objLink(record.object_type, record.object_id)" :to="objLink(record.object_type, record.object_id)!">{{ record.object_id }}</router-link><template v-else>{{ record.object_id }}</template></div></template></a-table-column>
            <a-table-column title="结果" :width="150">
              <template #cell="{ record }"><a-tag size="small" class="st-tag" :class="`st-tag--${OUTCOME[record.outcome]?.color}`">{{ OUTCOME[record.outcome]?.label }}</a-tag></template>
            </a-table-column>
            <a-table-column title="金额" :width="120" align="right"><template #cell="{ record }">{{ record.fund ? formatMoney(record.amount_micros) : '—' }}</template></a-table-column>
          </template>
          <template #expand-row="{ record }"><AutoBasisView :basis="record.basis" title="处理依据" /></template>
          <template #empty>
            <EmptyState v-if="logs.error.value" title="加载失败"><a-button @click="logs.load()">重试</a-button></EmptyState>
            <EmptyState v-else title="没有自动处理记录" compact />
          </template>
        </a-table>
      </template>
    </div>

    <ReasonModal v-model:visible="decide.visible" :title="decide.decision === 'uphold' ? '复核结论：维持系统结论' : '复核结论：改判'"
      label="复核结论" placeholder="复核结论（5～2000 字）" :min-length="5" :max-length="2000" ok-text="提交"
      :initial="decide.decision === 'uphold' ? UPHOLD_NOTE : ''" :submit="doDecide">
      <p class="au-sub">{{ decide.row?.rule_label }} · {{ decide.row?.object_id }}；结论原文会站内信发给用户。</p>
    </ReasonModal>
  </div>
</template>

<style scoped>
.au-alert { margin-bottom: 12px; }
.au-fin { display: flex; align-items: center; flex-wrap: wrap; gap: 6px 16px; padding: 10px 16px; margin-bottom: 12px; }
.au-fin__label { font-weight: 600; }
.au-fin__link { color: var(--st-primary); }
.au-pick { padding: 40px; text-align: center; }
.au-rules-head { display: flex; align-items: center; justify-content: space-between; gap: 8px; flex-wrap: wrap; }
.au-name { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.au-bar { margin-bottom: 12px; row-gap: 8px; }
.au-sub { font-size: 12px; color: var(--st-text-3); }
.au-cards { display: grid; grid-template-columns: repeat(auto-fit, minmax(220px, 1fr)); gap: 12px; margin-bottom: 16px; }
.au-card { padding: 12px 16px; }
.au-card.is-tripped { border-color: var(--st-danger); }
.au-card__label { font-size: 13px; color: var(--st-text-2); }
.au-card__v { font-size: 18px; font-weight: 600; margin: 4px 0; }
</style>
