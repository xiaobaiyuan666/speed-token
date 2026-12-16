<script setup lang="ts">
/**
 * 页签「收入流水」：按日汇总（日 × 挂牌，带各状态金额与所属对账单，GET /sell/income/daily）、
 * 按挂牌汇总（GET /sell/revenue，带成功率）、科目变动（GET /sell/ledger）。
 * 按日查归属日下的结算分录，按挂牌查调用日志。两者的日期和调整口径不同。
 */
import { computed, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import Money from '@/components/Money.vue'
import EmptyState from '@/components/EmptyState.vue'
import SourceTag from '@/components/SourceTag.vue'
import { getRevenue, type RevenueItem, type RevenueResp } from '@/api/console/sell-reports'
import { getIncomeDaily, listLedger, type IncomeDailyResp, type IncomeDailyRow, type LedgerEntry, type SellerAccountCode } from '@/api/console/sell-statements'
import { formatNumber, formatPpm, formatTime } from '@/utils/format'
import { ACCOUNT_LABEL, daysAgo, errMsg, LEDGER_TYPE_LABEL, ymd } from './helpers'
import { adjustOf, callQuery, dailyRowKey, statusParts } from './income-daily'
import IncomeEntriesDrawer from './IncomeEntriesDrawer.vue'

const emit = defineEmits<{ (e: 'open-statement', id: string): void }>()
const router = useRouter()
const route = useRoute()

type View = 'day' | 'listing' | 'ledger'
const listingId = ref(typeof route.query.listing_id === 'string' ? route.query.listing_id : '')
const view = ref<View>(listingId.value || route.query.group === 'listing' ? 'listing' : 'day')
const { from, to } = route.query
const range = ref<string[]>(typeof from === 'string' && typeof to === 'string' && /^\d{4}-\d{2}-\d{2}$/.test(from) && /^\d{4}-\d{2}-\d{2}$/.test(to)
  && Number.isFinite(Date.parse(from)) && Number.isFinite(Date.parse(to)) && from <= to ? [from, to] : [daysAgo(29), ymd(new Date())])

// ---- 汇总（按日 / 按挂牌） ----
const loading = ref(false)
const loadError = ref('')
const rev = ref<RevenueResp | null>(null)

async function loadRevenue() {
  loading.value = true
  loadError.value = ''
  try {
    rev.value = await getRevenue({ from: range.value[0], to: range.value[1], group_by: 'listing' }, { silent: true })
  } catch (e) {
    loadError.value = errMsg(e, '收入流水加载失败')
    rev.value = null
  } finally {
    loading.value = false
  }
}

// ---- 按日汇总（日 × 挂牌） ----
const daily = ref<IncomeDailyResp | null>(null)
async function loadDaily() {
  loading.value = true
  loadError.value = ''
  try {
    daily.value = await getIncomeDaily({ from: range.value[0], to: range.value[1] }, { silent: true })
  } catch (e) {
    loadError.value = errMsg(e, '收入流水加载失败')
    daily.value = null
  } finally {
    loading.value = false
  }
}
const dayRows = computed(() => (daily.value?.items ?? []).map((r) => ({ ...r, _key: dailyRowKey(r) })))
const dailySummaryParts = computed(() => statusParts(daily.value?.summary.status))
const listingRows = computed(() =>
  (rev.value?.group_by === 'listing' ? rev.value.items : [])
    .filter((r) => !listingId.value || r.listing?.listing_id === listingId.value)
    .map((r, i) => ({ ...r, _key: r.listing?.listing_id ?? `row-${i}` })),
)
const listingSummary = computed(() => listingId.value ? listingRows.value[0] : rev.value?.summary)
const calls = computed(() => {
  const report = view.value === 'listing' ? rev.value : daily.value
  return report ? callQuery(report, view.value === 'listing' ? listingId.value : undefined) : null
})
function clearListing() {
  listingId.value = ''
  void router.replace({ query: { ...route.query, listing_id: undefined } })
}
const feeTip = computed(() => {
  const rate = rev.value?.fee_rate_ppm
  return `平台服务费逐笔计算：成交额 × 费率（当前费率 ${rate === null || rate === undefined ? '—' : formatPpm(rate)}，以成交时生效的费率为准），本列为逐笔之和。验真与抽检调用不收服务费。`
})

const selectedDay = ref<IncomeDailyRow | null>(null)
function drillDay(rec: unknown) {
  const r = rec as IncomeDailyRow
  if (r.day) selectedDay.value = r
}
function drillListing(rec: unknown) {
  const r = rec as RevenueItem
  if (rev.value) void router.push({ path: '/sell/quality', query: callQuery(rev.value, r.listing?.listing_id) })
}

// ---- 科目变动 ----
const ledger = reactive({ account: '' as SellerAccountCode | '', page: 1, pageSize: 20, total: 0, items: [] as LedgerEntry[] })

async function loadLedger() {
  loading.value = true
  loadError.value = ''
  try {
    const to = new Date(range.value[1])
    to.setDate(to.getDate() + 1)
    const r = await listLedger(
      { page: ledger.page, page_size: ledger.pageSize, account: ledger.account || undefined, from: range.value[0], to: ymd(to) },
      { silent: true },
    )
    ledger.items = r.items ?? []
    ledger.total = r.total
  } catch (e) {
    loadError.value = errMsg(e, '科目变动加载失败')
  } finally {
    loading.value = false
  }
}

function load() {
  if (view.value === 'ledger') return loadLedger()
  if (view.value === 'day') return loadDaily()
  return loadRevenue()
}

function refOf(e: LedgerEntry): { text: string; statement?: string } {
  switch (e.ref_type) {
    case 'statement':
      return { text: '对账单', statement: e.ref_id }
    case 'settlement_request':
      return { text: '结算申请' }
    case 'income_transfer':
      return { text: '转入余额' }
    case 'post_batch':
      return { text: '入账批次' }
    case 'settlement_entry':
      return { text: '结算明细' }
    case 'dispute':
      return { text: '争议' }
    default:
      return { text: '—' }
  }
}

function disabledDate(d?: Date) {
  return !!d && d.getTime() > Date.now()
}

function onRange(v: unknown) {
  const arr = v as (string | number | Date | undefined)[] | undefined
  if (!arr || arr.length !== 2 || !arr[0] || !arr[1]) return
  const [a, b] = arr.map((x) => new Date(x as string))
  const span = (b.getTime() - a.getTime()) / 86400000
  if (span > 91) {
    const start = new Date(b)
    start.setDate(start.getDate() - 91)
    range.value = [ymd(start), ymd(b)]
  }
}

watch(view, () => {
  ledger.page = 1
  void load()
})

defineExpose({ reload: load })
void load()
</script>

<template>
  <div>
    <IncomeEntriesDrawer :row="selectedDay" @close="selectedDay = null" @statement="(id) => { selectedDay = null; emit('open-statement', id) }" />
    <div class="tab-filter">
      <a-radio-group v-model="view" type="button">
        <a-radio value="day">按日汇总</a-radio>
        <a-radio value="listing">按挂牌汇总</a-radio>
        <a-radio value="ledger">科目变动</a-radio>
      </a-radio-group>
      <a-range-picker v-model="range" value-format="YYYY-MM-DD" :allow-clear="false" :disabled-date="disabledDate" style="width: 260px" @change="onRange" />
      <a-select v-if="view === 'ledger'" v-model="ledger.account" placeholder="全部科目" allow-clear style="width: 140px">
        <a-option v-for="(label, k) in ACCOUNT_LABEL" :key="k" :value="k">{{ label }}</a-option>
      </a-select>
      <div class="tab-filter__btns">
        <a-button type="primary" @click="() => { ledger.page = 1; load() }">查询</a-button>
      </div>
    </div>
    <a-alert v-if="loadError" type="error" class="tab-alert">{{ loadError }} <a-link @click="load">重试</a-link></a-alert>
    <div v-if="view !== 'ledger'" class="tab-xlink">
      {{ view === 'day' ? '按对账单归属日汇总，含冲正和调整。' : '按调用开始时间汇总，未计冲正。' }}
      <router-link v-if="calls" :to="{ path: '/sell/quality', query: calls }">逐笔调用（{{ calls.from }} 至 {{ calls.to }}）›</router-link>
      <a-link v-if="view === 'listing' && listingId" @click="clearListing">查看全部挂牌</a-link>
    </div>

    <div v-if="view === 'day' && daily" class="flow-sum">
      <span>区间合计</span>
      <span>请求 <b class="st-num">{{ formatNumber(daily.summary.req_n) }}</b></span>
      <span>成交额 <Money :value="daily.summary.gross_micros" /></span>
      <span>平台服务费 <Money :value="-daily.summary.platform_fee_micros" /></span>
      <span>调整 <Money :value="adjustOf(daily.summary)" /></span>
      <span>应结 <Money :value="daily.summary.income_micros" /></span>
      <span v-for="p in dailySummaryParts" :key="p.key">{{ p.label }} <Money :value="p.micros" /></span>
      <span v-if="daily.summary.probe_income_micros > 0" title="2026 年 11 月 24 日之前的验真与抽检调用按挂牌价结给你，不收平台服务费，已含在成交额和应结里；此后验真与抽检的上游费用由你承担，不再产生">
        其中验真补偿 <Money :value="daily.summary.probe_income_micros" />
      </span>
    </div>
    <a-alert v-if="view === 'day' && daily?.truncated" type="warning" class="tab-alert">这段时间的行数较多，只显示了最近的 5000 行，请缩短日期区间</a-alert>

    <template v-if="view === 'listing' && rev && listingSummary">
      <div class="flow-sum">
        <span>区间合计</span>
        <span>请求 <b class="st-num">{{ formatNumber(listingSummary.req_n) }}</b></span>
        <span>成交额 <Money :value="listingSummary.gross_micros" /></span>
        <span>平台服务费 <Money :value="-listingSummary.platform_fee_micros" /></span>
        <span>应结（未计冲正） <Money :value="listingSummary.income_micros" /></span>
        <span v-if="!listingId && (rev.probe_income_micros ?? 0) > 0" title="2026 年 11 月 24 日之前的验真与抽检调用按挂牌价结给你，不收平台服务费，已含在成交额和应结里；此后验真与抽检的上游费用由你承担，不再产生">
          其中验真补偿 <Money :value="rev.probe_income_micros ?? 0" />
        </span>
      </div>
    </template>

    <a-table v-if="view === 'day'" :data="dayRows" :loading="loading" row-key="_key" :pagination="{ pageSize: 50, showTotal: true }" :scroll="{ x: 1240 }" class="flow-table" @row-click="drillDay">
      <template #empty>
        <EmptyState title="这段时间没有卖出收入" description="挂牌被买家调用并计费后，这里按日、按挂牌汇总成交额、应结金额和所处状态" compact />
      </template>
      <template #columns>
        <a-table-column data-index="day" :width="110">
          <template #title>
            日期 <a-tooltip content="按对账单的期间归属日（调用结束时刻，北京时间）；冲正跟随原成交，原成交已出对账单的按冲正入账日"><icon-question-circle class="tab-q" /></a-tooltip>
          </template>
        </a-table-column>
        <a-table-column title="资产 / 模型" :width="240">
          <template #cell="{ record }">
            <template v-if="record.listing_id">
              {{ record.asset_name ?? '—' }} / {{ record.model_code ?? '—' }}
              <span v-if="record.short_code" class="st-num flow-short">@{{ record.short_code }}</span>
            </template>
            <span v-else class="flow-rev">服务费返还 / 补偿 / 调整</span>
          </template>
        </a-table-column>
        <a-table-column title="请求数" align="right" :width="90">
          <template #cell="{ record }"><span class="st-num">{{ formatNumber(record.req_n) }}</span></template>
        </a-table-column>
        <a-table-column title="成交额" align="right">
          <template #cell="{ record }"><Money :value="record.gross_micros" /></template>
        </a-table-column>
        <a-table-column align="right">
          <template #title>
            平台服务费 <a-tooltip :content="feeTip"><icon-question-circle class="tab-q" /></a-tooltip>
          </template>
          <template #cell="{ record }"><Money :value="-record.platform_fee_micros" /></template>
        </a-table-column>
        <a-table-column align="right">
          <template #title>
            调整 <a-tooltip content="冲正（争议退款、关联交易剔除、按平台计数重算的差额等）与服务费返还、补偿、调整，扣减显示为负数"><icon-question-circle class="tab-q" /></a-tooltip>
          </template>
          <template #cell="{ record }"><Money :value="adjustOf(record)" /></template>
        </a-table-column>
        <a-table-column title="应结金额" align="right">
          <template #cell="{ record }"><Money class="tab-strong" :value="record.income_micros" /></template>
        </a-table-column>
        <a-table-column :width="200">
          <template #title>
            状态 <a-tooltip content="应结金额按每笔明细当前所处的状态拆开：观察期中 → 可用（可转入余额）→ 已出对账单 → 已结清；暂停结算的等人工复核"><icon-question-circle class="tab-q" /></a-tooltip>
          </template>
          <template #cell="{ record }">
            <div class="flow-parts">
              <span v-for="p in statusParts(record.status)" :key="p.key" class="flow-part">
                <a-tag size="small" :color="p.color">{{ p.label }}</a-tag><Money :value="p.micros" />
              </span>
            </div>
          </template>
        </a-table-column>
        <a-table-column title="对账单" :width="170">
          <template #cell="{ record }">
            <template v-if="record.statements.length">
              <a-link v-for="st in record.statements" :key="st.id" class="st-num flow-stmt" @click.stop="emit('open-statement', st.id)">{{ st.statement_no }}</a-link>
            </template>
            <span v-else class="flow-ref">—</span>
          </template>
        </a-table-column>
        <a-table-column title="" :width="90" align="right">
          <template #cell="{ record }"><a-link @click.stop="drillDay(record)">结算明细</a-link></template>
        </a-table-column>
      </template>
    </a-table>

    <a-table v-else-if="view === 'listing'" :data="listingRows" :loading="loading" row-key="_key" :pagination="false" :scroll="{ x: 1100 }" class="flow-table" @row-click="drillListing">
      <template #empty>
        <EmptyState title="这段时间没有卖出收入" compact />
      </template>
      <template #columns>
        <a-table-column title="资产 / 模型" :width="240">
          <template #cell="{ record }">
            <template v-if="record.listing">
              {{ record.listing.asset_name }} / {{ record.listing.model_code }}
              <span class="st-num flow-short">@{{ record.listing.short_code }}</span>
              <SourceTag :source="record.listing.source_tag" />
            </template>
            <span v-else>—</span>
          </template>
        </a-table-column>
        <a-table-column title="请求数" align="right">
          <template #cell="{ record }"><span class="st-num">{{ formatNumber(record.req_n) }}</span></template>
        </a-table-column>
        <a-table-column title="成功率" align="right">
          <template #cell="{ record }"><span class="st-num">{{ formatPpm(record.success_rate_ppm) }}</span></template>
        </a-table-column>
        <a-table-column title="成交额" align="right">
          <template #cell="{ record }"><Money :value="record.gross_micros" /></template>
        </a-table-column>
        <a-table-column title="平台服务费" align="right">
          <template #cell="{ record }"><Money :value="-record.platform_fee_micros" /></template>
        </a-table-column>
        <a-table-column title="应结（未计冲正）" align="right">
          <template #cell="{ record }"><Money class="tab-strong" :value="record.income_micros" /></template>
        </a-table-column>
        <a-table-column title="" :width="100" align="right">
          <template #cell><a-link>成交明细</a-link></template>
        </a-table-column>
      </template>
    </a-table>

    <a-table
      v-else
      :data="ledger.items"
      :loading="loading"
      row-key="id"
      :pagination="{ current: ledger.page, pageSize: ledger.pageSize, total: ledger.total, showTotal: true, showPageSize: true }"
      @page-change="(p: number) => { ledger.page = p; loadLedger() }"
      @page-size-change="(s: number) => { ledger.pageSize = s; ledger.page = 1; loadLedger() }"
    >
      <template #empty>
        <EmptyState title="这段时间没有科目变动" description="成交入账、观察期届满、转入余额、结算付款都会在这里留一条流水" compact />
      </template>
      <template #columns>
        <a-table-column title="时间" :width="170">
          <template #cell="{ record }">{{ formatTime(record.created_at) }}</template>
        </a-table-column>
        <a-table-column title="科目" :width="110">
          <template #cell="{ record }">{{ ACCOUNT_LABEL[record.account] ?? record.account }}</template>
        </a-table-column>
        <a-table-column title="类型" :width="150">
          <template #cell="{ record }">
            <span :class="{ 'flow-rev': record.type === 'reversal' }">{{ LEDGER_TYPE_LABEL[record.type] ?? record.type }}</span>
          </template>
        </a-table-column>
        <a-table-column title="变动" align="right">
          <template #cell="{ record }"><Money :value="record.amount_micros" signed detail /></template>
        </a-table-column>
        <a-table-column title="变动后余额" align="right">
          <template #cell="{ record }"><Money :value="record.balance_after_micros" detail /></template>
        </a-table-column>
        <a-table-column title="关联单据">
          <template #cell="{ record }">
            <a-link v-if="refOf(record).statement" @click="emit('open-statement', refOf(record).statement!)">对账单</a-link>
            <span v-else class="flow-ref">{{ refOf(record).text }}</span>
          </template>
        </a-table-column>
      </template>
    </a-table>
  </div>
</template>

<style scoped>
.tab-filter { display: flex; gap: 12px; margin-bottom: 12px; align-items: center; flex-wrap: wrap; }
.tab-filter__btns { margin-left: auto; display: flex; gap: 8px; }
.tab-alert { margin-bottom: 12px; }
.tab-xlink { font-size: 12px; color: var(--st-text-3); margin-bottom: 8px; }
.tab-q { color: var(--st-text-3); cursor: help; }
.tab-strong { font-weight: 600; }
.flow-sum { display: flex; gap: 20px; flex-wrap: wrap; align-items: baseline; padding: 8px 12px; margin-bottom: 12px; background: var(--st-bg-page); border-radius: var(--st-radius-input); font-size: 13px; color: var(--st-text-2); }
.flow-table :deep(.arco-table-tr) { cursor: pointer; }
.flow-short { color: var(--st-text-3); font-size: 12px; margin: 0 4px; }
.flow-rev { color: var(--st-text-3); }
.flow-ref { font-size: 12px; color: var(--st-text-3); }
.flow-parts { display: flex; flex-direction: column; gap: 2px; font-size: 12px; }
.flow-part { display: inline-flex; align-items: center; gap: 6px; }
.flow-stmt { display: block; font-size: 12px; }
</style>
