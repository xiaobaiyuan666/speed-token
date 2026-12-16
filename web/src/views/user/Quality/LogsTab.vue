<script setup lang="ts">
/**
 * 页签「成交明细」：逐笔列出时间、记录 ID、模型、token、成交额、平台服务费、应结、计费状态（不含买家身份、买家请求 ID 和正文）。
 * 时间范围一次最长 31 天（后端限制）；对账按用量记录精确查找，不受发起日或结算日限制。
 */
import { CONTENT_BLOCKED_LABEL, CONTENT_BLOCKED_SELLER_HINT } from '@/utils/content-safety'
import { computed, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useIsMobile } from '@/composables/viewport'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import EmptyState from '@/components/EmptyState.vue'
import CopyText from '@/components/CopyText.vue'
import { listSellLogs, type QualityItem, type SellBillingState, type SellLog } from '@/api/console/sell-reports'
import { formatLatency, formatNumber, formatTime } from '@/utils/format'
import { logOverheadText } from '@/utils/overhead'
import IncomeTraceDrawer from '../Statements/IncomeTraceDrawer.vue'
import { daysAgo, errMsg, ymd } from '../Statements/helpers'
import { BILLING_OPTIONS, BILLING_TO_TAG } from './labels'
import { analyticsWindow, failureWindow, hourWindow, qualityLink, readScope } from './links'
import { deliveryPeriod, outcomes } from './delivery'

const props = defineProps<{ listings: QualityItem[]; from?: string; to?: string; listingId?: string; failedAt?: string; hourUntil?: string; analyticsDays?: string }>()
const route = useRoute()
const router = useRouter()
const delivery = computed(() => props.listingId && !props.failedAt && !props.hourUntil && !props.analyticsDays
  ? deliveryPeriod(route.query) : null)
const invalidDelivery = computed(() => !delivery.value && ['delivery_outcome', 'delivery_from', 'delivery_until'].some(key => key in route.query))
const mobile = useIsMobile()
const analysis = computed(() => props.listingId && !props.failedAt && !props.hourUntil
  ? analyticsWindow(props.analyticsDays, props.from, props.to) : null)
const failure = computed(() => props.listingId ? analysis.value ?? failureWindow(props.failedAt) : null)
const period = computed(() => delivery.value ?? failure.value ?? (props.listingId ? hourWindow(props.hourUntil) : null))
const dispute = computed(() => typeof route.query.dispute === 'string' ? route.query.dispute : undefined)
const focused = computed(() => props.listings.find(l => l.listing_id === props.listingId))
const back = computed(() => {
  const to = qualityLink(props.listingId, readScope(route.query.scope), dispute.value)
  return { ...to, query: { ...to.query, delivery_window: delivery.value?.window } }
})

const filter = reactive({
  range: [props.from || daysAgo(6), props.to || ymd(new Date())] as string[],
  listingId: props.listingId ?? '',
  status: '' as '' | 'success' | 'failed',
  billing: '' as SellBillingState | '',
})
const page = reactive({ page: 1, pageSize: 20 })
const loading = ref(false)
const error = ref('')
const items = ref<SellLog[]>([])
const total = ref(0)
const traceId = ref<string>()

watch(
  () => [props.from, props.to, props.listingId, props.failedAt, props.hourUntil, props.analyticsDays, delivery.value, invalidDelivery.value] as const,
  ([f, t, l]) => {
    filter.range = f ? [f, t || f] : [daysAgo(6), ymd(new Date())]
    filter.listingId = l ?? ''
    filter.billing = ''
    filter.status = ''
    traceId.value = undefined
    items.value = []
    total.value = 0
    search()
  },
)

const rangeError = computed(() => {
  const [a, b] = filter.range
  if (!a || !b) return ''
  const span = (new Date(b).getTime() - new Date(a).getTime()) / 86400000
  return span > 30 ? '时间范围一次最长 31 天' : ''
})

let seq = 0
async function load() {
  const run = ++seq
  if (invalidDelivery.value) {
    loading.value = false
    return
  }
  if (!period.value && rangeError.value) {
    loading.value = false
    error.value = rangeError.value
    return
  }
  loading.value = true
  error.value = ''
  try {
    const r = await listSellLogs(
      {
        page: page.page,
        page_size: page.pageSize,
        from: period.value?.from ?? filter.range[0],
        to: period.value?.to ?? filter.range[1],
        listing_id: filter.listingId || undefined,
        status: delivery.value ? undefined : failure.value ? 'failed' : filter.status || undefined,
        delivery_outcome: delivery.value?.outcome,
        billing_state: period.value ? undefined : filter.billing || undefined,
      },
      { silent: true },
    )
    if (run !== seq) return
    if (delivery.value && r.items?.some(row => row.listing_id !== props.listingId || !row.delivery_outcome ||
      !Object.hasOwn(outcomes, row.delivery_outcome) || (delivery.value?.outcome !== 'all' && delivery.value?.outcome !== row.delivery_outcome))) {
      error.value = '交付明细与筛选条件不符，请重试。'
      items.value = []
      total.value = 0
      return
    }
    items.value = r.items ?? []
    total.value = r.total
  } catch (e) {
    if (run !== seq) return
    items.value = []
    total.value = 0
    error.value = errMsg(e, '成交明细加载失败')
  } finally {
    if (run === seq) loading.value = false
  }
}
function search() {
  page.page = 1
  void load()
}
function reset() {
  filter.range = [daysAgo(6), ymd(new Date())]
  filter.listingId = ''
  filter.status = ''
  filter.billing = ''
  search()
}

function disabledDate(d?: Date) {
  return !!d && d.getTime() > Date.now()
}

const deliveryLabels = { disconnected: '客户端断开', interrupted: '已计费断流', error: '响应异常' }
const issueLabel = (r: SellLog) => {
  if (delivery.value && r.delivery_outcome) return outcomes[r.delivery_outcome]
  return r.delivery_issue ? deliveryLabels[r.delivery_issue] : ''
}

const listingName = (r: SellLog) => {
  const l = props.listings.find((x) => x.listing_id === r.listing_id)
  return l ? l.asset_name : ''
}

void load()
</script>

<template>
  <a-alert v-if="invalidDelivery" type="warning">
    交付时段或筛选条件无效。<router-link :to="back">返回挂牌质量</router-link>
  </a-alert>
  <div v-else>
    <!-- 与收入与结算 → 收入明细互相指路，逐笔看这里、按天汇总看那边 -->
    <div v-if="period && listingId" class="tab-failure">
      <strong>{{ delivery ? '买家交付' : failure ? '失败调用' : '时段调用' }} · {{ focused ? focused.model_code + '@' + focused.short_code : listingId }}</strong>
      <span v-if="analysis">{{ analysis.from }} 至 {{ analysis.to }} · 北京时间</span>
      <span v-else>{{ formatTime(period.from) }} 至 {{ formatTime(period.to) }}</span>
      <router-link v-if="analysis" :to="{ path: '/sell/analytics', query: {
        days: analyticsDays, model: route.query.analytics_model, listing: listingId,
      } }">返回挂牌经营分析</router-link>
      <router-link :to="back">挂牌质量</router-link>
      <router-link :to="{ path: '/sell/quality', query: { tab: 'logs', listing_id: listingId } }">{{ delivery ? '退出交付筛选' : '查看全部结果' }}</router-link>
    </div>
    <div v-else class="tab-xlink">
      <router-link v-if="listingId" :to="qualityLink(listingId, readScope(route.query.scope), dispute)">返回挂牌质量</router-link>
      <router-link :to="{ path: '/sell/statements', query: { tab: 'flow', group: 'listing', from: filter.range[0], to: filter.range[1], listing_id: filter.listingId || undefined } }">
        查看所选时段的挂牌收入 ›
      </router-link>
    </div>
    <div v-if="delivery" class="tab-failure">
      <a-select :model-value="delivery.outcome" aria-label="交付结果" size="small" style="width: 140px"
        @change="value => router.replace({ query: { ...route.query, delivery_outcome: String(value) } })">
        <a-option value="all">全部结果</a-option>
        <a-option v-for="(name, key) in outcomes" :key="key" :value="key">{{ name }}</a-option>
      </a-select>
      <span class="tab-sub">按最终结果统计，排除拦截和探针。<template v-if="!loading && !error">共 {{ formatNumber(total) }} 次</template></span>
    </div>
    <div v-else-if="period && !failure" class="tab-failure">
      <a-radio-group v-model="filter.status" type="button" size="small" @change="search">
        <a-radio value="">全部调用</a-radio>
        <a-radio value="failed">只看失败</a-radio>
      </a-radio-group>
      <span class="tab-sub">明细按最终记录展示，质量统计包含归属该挂牌的智能路由失败，并剔除买家侧错误。</span>
    </div>
    <div v-if="analysis" class="tab-tip">明细包括未计费失败与已计费中断。经营分析排除了参数错误、请求过大和内容审核等买家侧原因。</div>
    <div v-if="!period" class="tab-filter">
      <a-range-picker v-model="filter.range" value-format="YYYY-MM-DD" :allow-clear="false" :disabled-date="disabledDate" style="width: 260px" />
      <a-select v-model="filter.listingId" placeholder="全部挂牌" allow-clear style="width: 260px">
        <a-option v-for="l in listings" :key="l.listing_id" :value="l.listing_id">{{ l.asset_name }} / {{ l.model_code }} @{{ l.short_code }}</a-option>
      </a-select>
      <a-select v-model="filter.status" placeholder="全部结果" allow-clear style="width: 120px">
        <a-option value="success">成功</a-option>
        <a-option value="failed">失败</a-option>
      </a-select>
      <a-select v-model="filter.billing" placeholder="全部计费状态" allow-clear style="width: 180px">
        <a-option v-for="o in BILLING_OPTIONS" :key="o.value" :value="o.value">{{ o.label }}</a-option>
      </a-select>
      <div class="tab-filter__btns">
        <a-button type="primary" @click="search">查询</a-button>
        <a-button @click="reset">重置</a-button>
      </div>
    </div>
    <a-alert v-if="error" type="error" class="tab-alert">{{ error }} <a-link v-if="!rangeError" @click="load">重试</a-link></a-alert>
    <div v-if="!period" class="tab-tip">只显示调用元数据，不含买家身份、买家请求 ID 和请求 / 响应正文。验真与抽检请求经你的上游发出，上游费用由你承担，不向买家收费；2026 年 11 月 24 日之前的验真与抽检调用按挂牌价结给你（标「验真补偿」）。</div>
    <a-spin v-if="period && mobile" class="tab-mobile" :loading="loading">
      <EmptyState v-if="!loading && !error && !items.length" title="这段时间没有对应的成交记录" compact />
      <article v-for="record in items" :key="record.id" class="tab-row">
        <div>
          <strong :class="{ 'tab-bad': !record.status_code || record.status_code >= 400 }">{{ record.status_code ?? '无响应' }}</strong>
          <time :datetime="record.request_time">{{ formatTime(record.request_time, 'MM-DD HH:mm:ss') }}</time>
          <StatusTag kind="billing" :value="BILLING_TO_TAG[record.billing_state] ?? record.billing_state" />
        </div>
        <div>首字 {{ formatLatency(record.ttft_ms) }} · 耗时 {{ formatLatency(record.duration_ms) }}
          <span v-if="record.stream">流式</span>
          <span v-if="issueLabel(record)" :class="{ 'tab-bad': record.delivery_outcome !== 'delivered' }">{{ issueLabel(record) }}</span>
          <span v-if="record.content_blocked">{{ CONTENT_BLOCKED_LABEL }}</span>
        </div>
        <div v-if="record.input_tokens || record.output_tokens">
          输入 {{ formatNumber(record.input_tokens) }} · 输出 {{ formatNumber(record.output_tokens) }} tokens
        </div>
        <div>
          <CopyText :text="record.id" />
          <a-link v-if="record.billing_state === 'probe' || record.billing_state?.startsWith('charged')" @click="traceId = record.id">逐笔对账</a-link>
        </div>
      </article>
      <a-pagination v-if="total > page.pageSize" simple :current="page.page" :page-size="page.pageSize"
        :total="total" :disabled="loading" @change="(p: number) => { page.page = p; load() }" />
    </a-spin>
    <a-table v-else
      :data="items"
      :loading="loading"
      row-key="id"
      :scroll="{ x: period ? 1340 : 1480 }"
      :pagination="{ current: page.page, pageSize: page.pageSize, total, showTotal: true, showPageSize: true }"
      @page-change="(p: number) => { page.page = p; load() }"
      @page-size-change="(s: number) => { page.pageSize = s; page.page = 1; load() }"
    >
      <template #empty>
        <EmptyState title="暂无卖出记录" description="可调整时间范围或挂牌后重新查询" compact />
      </template>
      <template #columns>
        <a-table-column v-if="period" :title="delivery ? '交付 / 状态码' : '状态码'" :width="delivery ? 118 : 90">
          <template #cell="{ record }">
            <div v-if="delivery" :class="{ 'tab-bad': record.delivery_outcome !== 'delivered' }">{{ issueLabel(record) }}</div>
            <span class="st-num" :class="{ 'tab-bad': !record.status_code || record.status_code >= 400 }">{{ record.status_code ?? '无响应' }}</span>
          </template>
        </a-table-column>
        <a-table-column v-if="period" title="首字 / 耗时" :width="160">
          <template #cell="{ record }">
            <span class="st-num">{{ formatLatency(record.ttft_ms) }} / {{ formatLatency(record.duration_ms) }}</span>
            <div v-if="record.stream" class="tab-sub">流式</div>
            <a-tooltip v-if="record.content_blocked" :content="CONTENT_BLOCKED_SELLER_HINT">
              <a-tag size="small" class="st-tag st-tag--orange">{{ CONTENT_BLOCKED_LABEL }}</a-tag>
            </a-tooltip>
          </template>
        </a-table-column>
        <a-table-column title="时间" :width="190">
          <template #cell="{ record }">{{ formatTime(record.request_time) }}</template>
        </a-table-column>
        <a-table-column title="记录 ID" :width="200">
          <template #cell="{ record }"><CopyText :text="record.id" /></template>
        </a-table-column>
        <a-table-column v-if="!period" title="模型 / 挂牌" :width="220">
          <template #cell="{ record }">
            <span class="st-num">{{ record.model_code }}<template v-if="record.listing_short_code">@{{ record.listing_short_code }}</template></span>
            <div class="tab-sub">{{ listingName(record) }}{{ record.stream ? ' · 流式' : '' }}</div>
          </template>
        </a-table-column>
        <a-table-column title="输入 / 输出 tokens" align="right" :width="150">
          <template #cell="{ record }">
            <span class="st-num">{{ formatNumber(record.input_tokens) }} / {{ formatNumber(record.output_tokens) }}</span>
            <div v-if="logOverheadText(record.overhead_bearer, record.overhead_tokens)" class="tab-sub">{{ logOverheadText(record.overhead_bearer, record.overhead_tokens) }}</div>
            <div v-if="record.cache_read_tokens || record.cache_write_tokens" class="tab-sub st-num">
              缓存 读 {{ formatNumber(record.cache_read_tokens) }} / 写 {{ formatNumber(record.cache_write_tokens) }}
            </div>
          </template>
        </a-table-column>
        <a-table-column title="成交额" align="right" :width="120">
          <template #cell="{ record }"><Money :value="record.gross_micros" detail /></template>
        </a-table-column>
        <a-table-column title="平台服务费" align="right" :width="120">
          <template #cell="{ record }"><Money :value="record.platform_fee_micros" detail /></template>
        </a-table-column>
        <a-table-column title="原应结" align="right" :width="110">
          <template #cell="{ record }"><Money :value="record.seller_income_micros" detail /></template>
        </a-table-column>
        <a-table-column title="计费状态" :width="170">
          <template #cell="{ record }">
            <a-tag v-if="record.billing_state === 'probe'" size="small" class="st-tag st-tag--blue" title="2026 年 11 月 24 日之前的验真与抽检调用按挂牌价结给你，不是买家成交；此后不再产生">验真补偿</a-tag>
            <a-tooltip
              v-else-if="record.billing_state === 'charged_platform'"
              :content="`上游 ${record.meter.upstream_input_tokens ?? '—'} / ${record.meter.upstream_output_tokens ?? '—'}，平台计数 ${record.meter.platform_input_tokens ?? '—'} / ${record.meter.platform_output_tokens ?? '—'}（输入 / 输出）`"
            >
              <span><StatusTag kind="billing" :value="BILLING_TO_TAG[record.billing_state]" /></span>
            </a-tooltip>
            <StatusTag v-else kind="billing" :value="BILLING_TO_TAG[record.billing_state] ?? record.billing_state" />
            <div v-if="!delivery && issueLabel(record)" class="tab-bad">{{ issueLabel(record) }}</div>
          </template>
        </a-table-column>
        <a-table-column v-if="!period" title="状态码 / 耗时" align="right" :width="130">
          <template #cell="{ record }">
            <span class="st-num" :class="{ 'tab-bad': record.status_code && record.status_code >= 400 }">{{ record.status_code ?? '—' }}</span>
            <a-tooltip v-if="record.content_blocked" :content="CONTENT_BLOCKED_SELLER_HINT">
              <a-tag size="small" class="st-tag st-tag--orange tab-cs">{{ CONTENT_BLOCKED_LABEL }}</a-tag>
            </a-tooltip>
            <div class="tab-sub st-num">{{ formatLatency(record.duration_ms) }}<template v-if="record.ttft_ms"> · 首字 {{ formatLatency(record.ttft_ms) }}</template></div>
          </template>
        </a-table-column>
        <a-table-column v-if="!failure" title="结算" fixed="right" :width="98">
          <template #cell="{ record }">
            <a-link v-if="record.billing_state === 'probe' || record.billing_state?.startsWith('charged')" @click="traceId = record.id">逐笔对账</a-link>
            <span v-else>—</span>
          </template>
        </a-table-column>
      </template>
    </a-table>
    <IncomeTraceDrawer v-if="traceId" :usage-id="traceId" @close="traceId = undefined" />
  </div>
</template>

<style scoped>
.tab-mobile { display: block; }
.tab-row { border-top: 1px solid var(--st-table-line); display: grid; gap: 5px; padding: 10px 0; font-size: 12px; color: var(--st-text-2); }
.tab-row > div { display: flex; align-items: center; flex-wrap: wrap; gap: 6px; }
.tab-row time { margin-right: auto; }
.tab-failure { display: flex; align-items: center; gap: 6px 14px; margin-bottom: 12px; flex-wrap: wrap; font-size: 13px; overflow-wrap: anywhere; }
.tab-filter { display: flex; gap: 12px; margin-bottom: 12px; align-items: center; flex-wrap: wrap; }
.tab-filter__btns { margin-left: auto; display: flex; gap: 8px; }
.tab-alert { margin-bottom: 12px; }
.tab-xlink { display: flex; gap: 6px 16px; flex-wrap: wrap; font-size: 12px; color: var(--st-text-3); margin-bottom: 8px; }
.tab-tip { font-size: 12px; color: var(--st-text-3); margin-bottom: 12px; }
.tab-sub { font-size: 12px; color: var(--st-text-3); margin-top: 2px; }
.tab-bad { color: var(--st-danger); }
.tab-cs { margin-left: 4px; }
</style>
