<script setup lang="ts">
/**
 * 页签「卖出明细」：逐笔列出时间、记录 ID、模型、token、成交额、平台服务费、应结、计费状态（不含买家身份、买家请求 ID 和正文）。
 * 时间范围一次最长 31 天（后端限制）；收入流水点行带日期和挂牌筛选下钻到这里。
 */
import { CONTENT_BLOCKED_LABEL, CONTENT_BLOCKED_SELLER_HINT } from '@/utils/content-safety'
import { computed, reactive, ref, watch } from 'vue'
import Money from '@/components/Money.vue'
import Term from '@/components/Term.vue'
import StatusTag from '@/components/StatusTag.vue'
import EmptyState from '@/components/EmptyState.vue'
import CopyText from '@/components/CopyText.vue'
import { listSellLogs, type QualityItem, type SellBillingState, type SellLog } from '@/api/console/sell-reports'
import { formatLatency, formatNumber, formatTime } from '@/utils/format'
import { logOverheadText } from '@/utils/overhead'
import { daysAgo, errMsg, ymd } from '../Statements/helpers'
import { BILLING_OPTIONS, BILLING_TO_TAG } from './labels'

const props = defineProps<{ listings: QualityItem[]; from?: string; to?: string; listingId?: string }>()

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

watch(
  () => [props.from, props.to, props.listingId] as const,
  ([f, t, l]) => {
    if (f) filter.range = [f, t || f]
    if (l !== undefined) filter.listingId = l
    search()
  },
)

const rangeError = computed(() => {
  const [a, b] = filter.range
  if (!a || !b) return ''
  const span = (new Date(b).getTime() - new Date(a).getTime()) / 86400000
  return span > 30 ? '时间范围一次最长 31 天' : ''
})

async function load() {
  if (rangeError.value) {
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
        from: filter.range[0],
        to: filter.range[1],
        listing_id: filter.listingId || undefined,
        status: filter.status || undefined,
        billing_state: filter.billing || undefined,
      },
      { silent: true },
    )
    items.value = r.items ?? []
    total.value = r.total
  } catch (e) {
    error.value = errMsg(e, '卖出明细加载失败')
  } finally {
    loading.value = false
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

const listingName = (r: SellLog) => {
  const l = props.listings.find((x) => x.listing_id === r.listing_id)
  return l ? l.asset_name : ''
}

void load()
</script>

<template>
  <div>
    <!-- 与收入与结算 → 收入明细互相指路，逐笔看这里、按天汇总看那边 -->
    <div class="tab-xlink">按天汇总的成交额与<Term k="应结金额" />见 <router-link to="/sell/statements?tab=flow">收入与结算 → 收入明细 ›</router-link></div>
    <div class="tab-filter">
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
    <div class="tab-tip">只显示调用元数据，不含买家身份、买家请求 ID 和请求 / 响应正文。验真与抽检请求经你的上游发出，上游费用由你承担，不向买家收费；2026 年 11 月 24 日之前的验真与抽检调用按挂牌价结给你（标「验真补偿」）。</div>
    <a-table
      :data="items"
      :loading="loading"
      row-key="id"
      :scroll="{ x: 1370 }"
      :pagination="{ current: page.page, pageSize: page.pageSize, total, showTotal: true, showPageSize: true }"
      @page-change="(p: number) => { page.page = p; load() }"
      @page-size-change="(s: number) => { page.pageSize = s; page.page = 1; load() }"
    >
      <template #empty>
        <EmptyState title="暂无卖出记录" description="可调整时间范围或挂牌后重新查询" compact />
      </template>
      <template #columns>
        <a-table-column title="时间" :width="170">
          <template #cell="{ record }">{{ formatTime(record.request_time) }}</template>
        </a-table-column>
        <a-table-column title="记录 ID" :width="200">
          <template #cell="{ record }"><CopyText :text="record.id" /></template>
        </a-table-column>
        <a-table-column title="模型 / 挂牌" :width="200">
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
        <a-table-column title="应结" align="right" :width="110">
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
          </template>
        </a-table-column>
        <a-table-column title="状态码 / 耗时" align="right" :width="130">
          <template #cell="{ record }">
            <span class="st-num" :class="{ 'tab-bad': record.status_code && record.status_code >= 400 }">{{ record.status_code ?? '—' }}</span>
            <a-tooltip v-if="record.content_blocked" :content="CONTENT_BLOCKED_SELLER_HINT">
              <a-tag size="small" class="st-tag st-tag--orange tab-cs">{{ CONTENT_BLOCKED_LABEL }}</a-tag>
            </a-tooltip>
            <div class="tab-sub st-num">{{ formatLatency(record.duration_ms) }}<template v-if="record.ttft_ms"> · 首字 {{ formatLatency(record.ttft_ms) }}</template></div>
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
.tab-tip { font-size: 12px; color: var(--st-text-3); margin-bottom: 12px; }
.tab-sub { font-size: 12px; color: var(--st-text-3); margin-top: 2px; }
.tab-bad { color: var(--st-danger); }
.tab-cs { margin-left: 4px; }
</style>
