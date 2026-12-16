<script setup lang="ts">
/**
 * 「调用查询」页签：全局逐请求查询（不含正文），处理争议和风控事件时取证用。时间范围一次最长 31 天。
 * 导出 CSV：GET /api/admin/logs/export，与列表同一套筛选，服务端先写审计再出文件，单次上限 10 万行。
 * 用户详情「相关记录」带 ?user=usr_…（或 ?user_id=）直达，按买家筛、时间取近 30 天；停在本页时地址栏换了用户也跟着重查。
 */
import UserPicker from '@/components/UserPicker.vue'
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import dayjs from 'dayjs'
import { queryStr } from '@/utils/route-query'
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import SourceTag from '@/components/SourceTag.vue'
import CopyText from '@/components/CopyText.vue'
import { listAdminLogs, type AdminCallLog } from '@/api/admin/users'
import type { LogAttempt } from '@/api/console/usage'
import { routeEvidence } from '@/components/tryEvidence'
import { formatNumber, formatTime } from '@/utils/format'
import { logOverheadText } from '@/utils/overhead'
import { callTypeLabel, meterStateLabel, ppmPercent, prettyJson, RECORD_SOURCE, USAGE_SOURCE, type LabelMap } from '../admin2/helpers'
import { usePaged } from '../admin2/usePaged'
import { downloadFile } from '@/utils/download'
import { exportCapHint, exportFileName, exportUrl } from '@/utils/export-url'
import LabelTag from '../admin2/LabelTag.vue'
import { useRowClick } from '@/composables/row-click'
import { useAutoQuery } from '@/composables/auto-query'

const BILLING: LabelMap = {
  charged: { label: '已计费', color: 'green' },
  charged_estimated: { label: '已计费·估算', color: 'orange' },
  charged_platform: { label: '已计费·按平台计数', color: 'orange' },
  failed: { label: '未计费·失败', color: 'gray' },
  blocked: { label: '未计费·拦截', color: 'gray' },
  probe: { label: '平台检测', color: 'blue' },
}

const filters = reactive({
  request_id: '',
  user_id: '',
  seller_id: '',
  model: '',
  status: '' as '' | 'success' | 'failed',
  range: [dayjs().subtract(6, 'day').format('YYYY-MM-DD'), dayjs().format('YYYY-MM-DD')] as string[],
})
const rangeError = ref('')
function logQuery() {
  return {
    request_id: filters.request_id.trim() || undefined,
    user_id: filters.user_id.trim() || undefined,
    seller_id: filters.seller_id.trim() || undefined,
    model: filters.model.trim() || undefined,
    status: filters.status || undefined,
    from: filters.range?.[0] || undefined,
    to: filters.range?.[1] || undefined,
  }
}
const list = usePaged<AdminCallLog>((pq) => listAdminLogs({ ...pq, ...logQuery() }))

/* 按当前筛选导出（服务端记审计：谁、何时、什么筛选、多少行） */
const exporting = ref(false)
async function exportLogs() {
  const [a, b] = filters.range ?? []
  if (a && b && dayjs(b).diff(dayjs(a), 'day') > 30) {
    rangeError.value = '时间范围一次最长 31 天'
    return
  }
  exporting.value = true
  try {
    await downloadFile(exportUrl('/api/admin/logs/export', logQuery()), exportFileName('调用日志_管理端'))
  } finally {
    exporting.value = false
  }
}
function search() {
  const [a, b] = filters.range ?? []
  if (a && b && dayjs(b).diff(dayjs(a), 'day') > 30) {
    rangeError.value = '时间范围一次最长 31 天'
    return
  }
  rangeError.value = ''
  list.reload()
}
function reset() {
  Object.assign(filters, { request_id: '', user_id: '', seller_id: '', model: '', status: '', range: [dayjs().subtract(6, 'day').format('YYYY-MM-DD'), dayjs().format('YYYY-MM-DD')] })
  search()
  filterQuery.sync()
}

const detail = ref<AdminCallLog | null>(null)
const detailVisible = ref(false)
const attemptRows = computed(() => {
  const items = detail.value?.attempts
  return Array.isArray(items) ? items.filter((a): a is LogAttempt => !!a && typeof a === 'object') : []
})
const selection = computed(() => {
  const d = detail.value
  const last = attemptRows.value.at(-1)
  if (!d || !last?.route_receipt || last.model_code !== d.model_code) return []
  return routeEvidence({
    ...last.route_receipt,
    model_code: d.model_code,
    route_mode: d.route_mode === 'pinned' ? 'pinned' : 'smart',
    listing_short_code: d.listing_short_code,
  })
})
function open(r: AdminCallLog) {
  detail.value = r
  detailVisible.value = true
}

/* 全局搜索落点：?tab=logs&id=req_…[&date=YYYY-MM-DD] 按请求 ID 查，日期取前后各一天；只有一条时直接打开详情 */
const route = useRoute()
/* ?user=usr_…（用户详情「相关记录」）按买家筛、?seller=usr_…（卖家的「作为卖家被调用的记录」）按卖家筛，时间取近 30 天（一次最长 31 天） */
let userApplied = ''
function applyUserLink(): boolean {
  const uid = queryStr(route.query.user)
  const sid = queryStr(route.query.seller)
  const key = `${uid}|${sid}`
  if ((!uid.startsWith('usr_') && !sid.startsWith('usr_')) || key === userApplied) return false
  userApplied = key
  // 按地址栏设一个时清空另一个：后退 / 前进在 ?user= 与 ?seller= 之间切换时不会同时按买家和卖家筛
  filters.user_id = uid.startsWith('usr_') ? uid : ''
  filters.seller_id = sid.startsWith('usr_') ? sid : ''
  filters.range = [dayjs().subtract(30, 'day').format('YYYY-MM-DD'), dayjs().format('YYYY-MM-DD')]
  return true
}
watch(
  () => [route.query.user, route.query.seller],
  () => applyUserLink() && search(),
)
let deepOpened = ''
let pendingOpen = ''
function applyDeepLink(): boolean {
  const rid = queryStr(route.query.id)
  if (!rid.startsWith('req_') || rid === deepOpened) return false
  deepOpened = rid
  pendingOpen = rid
  const d = dayjs(queryStr(route.query.date))
  filters.request_id = rid
  filters.range = d.isValid()
    ? [d.subtract(1, 'day').format('YYYY-MM-DD'), d.add(1, 'day').format('YYYY-MM-DD')]
    : [dayjs().subtract(30, 'day').format('YYYY-MM-DD'), dayjs().format('YYYY-MM-DD')]
  return true
}
watch(
  () => list.items.value,
  (rows) => {
    if (!pendingOpen) return
    if (rows.length === 1 && rows[0].request_id === pendingOpen) open(rows[0])
    pendingOpen = ''
  },
)
watch(
  () => route.query.id,
  () => applyDeepLink() && search(),
)

onMounted(() => {
  applyUserLink()
  applyDeepLink()
  list.reload()
})
/** 整行点开详情 */
const rowClick = useRowClick((r: any) => open(r))
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const filterQuery = useAutoQuery({ instant: () => [filters.user_id, filters.seller_id, filters.status, filters.range], text: () => [filters.request_id, filters.model], run: () => search() })
</script>

<template>
  <div>
    <a-form :model="filters" layout="inline" class="lg-filter" @submit="filterQuery.flush()" @keydown.enter="filterQuery.flush()">
      <a-form-item label="请求 ID"><a-input v-model="filters.request_id" allow-clear placeholder="req_…" style="width: 190px" /></a-form-item>
      <a-form-item label="买家"><UserPicker v-model="filters.user_id" query-key="user_id" /></a-form-item>
      <a-form-item label="卖家"><UserPicker v-model="filters.seller_id" query-key="seller_id" /></a-form-item>
      <a-form-item label="模型"><a-input v-model="filters.model" allow-clear placeholder="统一模型名" style="width: 140px" /></a-form-item>
      <a-form-item label="结果">
        <a-select v-model="filters.status" allow-clear placeholder="全部" style="width: 100px" :options="[{ value: 'success', label: '成功' }, { value: 'failed', label: '失败' }]" />
      </a-form-item>
      <a-form-item label="时间" :validate-status="rangeError ? 'error' : undefined" :help="rangeError || undefined">
        <a-range-picker v-model="filters.range" value-format="YYYY-MM-DD" style="width: 240px" />
      </a-form-item>
      <a-form-item>
        <a-space>
          <a-button @click="reset">重置</a-button>
          <a-tooltip content="按当前筛选导出，导出会记入操作审计">
            <a-button :loading="exporting" @click="exportLogs">导出 CSV</a-button>
          </a-tooltip>
        </a-space>
      </a-form-item>
    </a-form>
    <div v-if="exportCapHint(list.pager.total)" class="lg-cap">{{ exportCapHint(list.pager.total) }}</div>
    <a-table :row-class="rowClick.rowClass" @row-click="rowClick.onRowClick" size="small"
      row-key="id"
      :data="list.items.value"
      :loading="list.loading.value"
      :pagination="list.pager"
      :scroll="{ x: 1520 }"
      @page-change="list.onPageChange"
      @page-size-change="list.onPageSizeChange"
    >
      <template #columns>
        <a-table-column title="时间" :width="170"><template #cell="{ record }">{{ formatTime(record.request_time) }}</template></a-table-column>
        <a-table-column title="请求 ID" :width="200"><template #cell="{ record }"><CopyText :text="record.request_id" /></template></a-table-column>
        <a-table-column title="买家 / 卖家" :width="170">
          <template #cell="{ record }">
            <div><CopyText :text="record.user_id" /></div>
            <div class="lg-sub">{{ record.seller_name || '—' }}<CopyText v-if="record.seller_id" :text="record.seller_id" /></div>
          </template>
        </a-table-column>
        <a-table-column title="模型 / 挂牌" :width="190">
          <template #cell="{ record }">
            <div>{{ record.model_code }}</div>
            <div class="lg-sub">
              <span class="st-num">{{ record.listing_short_code || '—' }}</span>
              <SourceTag v-if="record.source_tag" :source="record.source_tag" :self-operated="record.self_operated" />
            </div>
          </template>
        </a-table-column>
        <a-table-column title="状态码 / 错误" :width="130">
          <template #cell="{ record }">
            <span :class="record.success ? '' : 'lg-bad'">{{ record.status_code ?? '—' }}</span>
            <div v-if="record.error_code" class="lg-sub">{{ record.error_code }}</div>
          </template>
        </a-table-column>
        <a-table-column title="Token 用量（输入 / 输出 / 缓存）" align="right" :width="190">
          <template #cell="{ record }">{{ formatNumber(record.input_tokens) }} / {{ formatNumber(record.output_tokens) }} / {{ formatNumber(record.cache_read_tokens + record.cache_write_tokens) }}</template>
        </a-table-column>
        <a-table-column title="费用" align="right" :width="120"><template #cell="{ record }"><Money :value="record.cost_micros" detail /></template></a-table-column>
        <a-table-column title="计费" :width="140"><template #cell="{ record }"><LabelTag :map="BILLING" :value="record.billing_state" /></template></a-table-column>
        <a-table-column title="耗时 / 首字" :width="120"><template #cell="{ record }">{{ record.duration_ms ?? '—' }} / {{ record.ttft_ms ?? '—' }} ms</template></a-table-column>
        <a-table-column title="操作" :width="80" fixed="right"><template #cell="{ record }"><a-button type="text" size="small" @click="open(record)">详情</a-button></template></a-table-column>
      </template>
      <template #empty>
        <EmptyState v-if="list.error.value" title="加载失败"><a-button @click="list.load()">重试</a-button></EmptyState>
        <EmptyState v-else title="该时间范围内没有调用" compact />
      </template>
    </a-table>

    <a-drawer v-model:visible="detailVisible" width="min(560px, 100vw)" :footer="false" unmount-on-close>
      <template #title>调用详情 <span v-if="detail" class="st-num">{{ detail.request_id }}</span></template>
      <a-descriptions v-if="detail" :column="2" size="small" bordered>
        <a-descriptions-item label="开始">{{ formatTime(detail.request_time) }}</a-descriptions-item>
        <a-descriptions-item label="结束">{{ formatTime(detail.ended_at) }}</a-descriptions-item>
        <a-descriptions-item label="接口">{{ callTypeLabel(detail.call_type) }}{{ detail.stream ? ' · 流式' : '' }}</a-descriptions-item>
        <a-descriptions-item label="路由">{{ detail.route_mode === 'pinned' ? '指定挂牌' : '智能路由' }}</a-descriptions-item>
        <a-descriptions-item label="API Key">{{ detail.api_key_name || '—' }}</a-descriptions-item>
        <a-descriptions-item label="客户端 IP">{{ detail.client_ip || '—' }}{{ detail.client_disconnected ? '（客户端中断）' : '' }}</a-descriptions-item>
        <a-descriptions-item label="买家支付"><Money :value="detail.cost_micros" trim /></a-descriptions-item>
        <a-descriptions-item label="其中赠送"><Money :value="detail.paid_by_gift_micros" trim /></a-descriptions-item>
        <a-descriptions-item label="平台服务费"><Money :value="detail.platform_fee_micros" trim /></a-descriptions-item>
        <a-descriptions-item label="费率">{{ ppmPercent(detail.fee_rate_ppm) }}</a-descriptions-item>
        <a-descriptions-item label="卖家应结"><Money :value="detail.seller_income_micros" trim /></a-descriptions-item>
        <a-descriptions-item label="上游计费"><Money :value="detail.engine_cost_micros" trim /></a-descriptions-item>
        <a-descriptions-item label="用量来源">{{ USAGE_SOURCE[detail.usage_source] ?? '—' }}</a-descriptions-item>
        <a-descriptions-item label="记录来源">{{ RECORD_SOURCE[detail.record_source] ?? '—' }}</a-descriptions-item>
        <a-descriptions-item v-if="detail.meter" label="计量校验" :span="2">
          上游 {{ formatNumber(detail.meter.upstream_input_tokens) }} / {{ formatNumber(detail.meter.upstream_output_tokens) }} ·
          平台 {{ formatNumber(detail.meter.platform_input_tokens) }} / {{ formatNumber(detail.meter.platform_output_tokens) }} ·
          {{ meterStateLabel(detail.meter.meter_state) }}{{ detail.meter.count_skipped ? '（未计数）' : '' }}{{
            detail.meter.in_uncalibrated || detail.meter.out_uncalibrated
              ? `（${detail.meter.in_uncalibrated && detail.meter.out_uncalibrated ? '输入、输出' : detail.meter.in_uncalibrated ? '输入' : '输出'}侧未校准，仅记录）`
              : ''
          }}
        </a-descriptions-item>
        <a-descriptions-item v-if="detail.overhead_tokens" label="附加提示词" :span="2">
          {{ logOverheadText(detail.overhead_bearer, detail.overhead_tokens) }}（{{ detail.overhead_bearer === 'seller' ? '纯净计费' : '买家承担' }}）
        </a-descriptions-item>
        <a-descriptions-item v-if="detail.failure_attribution" label="失败归因" :span="2">
          计入 {{ detail.failure_attribution.listings.join('、') || '—' }} 的成功率统计（{{ detail.failure_attribution.source === 'engine_callback' ? '上游返回失败' : '系统判定' }}）
        </a-descriptions-item>
        <a-descriptions-item v-for="row in selection" :key="row.label" :label="row.label" :span="2">{{ row.text }}</a-descriptions-item>
        <a-descriptions-item label="调用尝试" :span="2">
          <template v-if="attemptRows.length">
            <a-table size="mini" :data="attemptRows" :pagination="false" row-key="attempt" :bordered="false">
              <template #columns>
                <a-table-column title="序号" data-index="attempt" :width="60" />
                <a-table-column title="模型 / 报价"><template #cell="{ record }">{{ record.model_code || '' }}{{ record.listing_short_code ? '@' + record.listing_short_code : record.model_code ? '' : '—' }}</template></a-table-column>
                <a-table-column title="状态码" :width="80"><template #cell="{ record }">{{ record.status_code ?? '—' }}</template></a-table-column>
                <a-table-column title="错误码"><template #cell="{ record }">{{ record.error_code || '—' }}</template></a-table-column>
              </template>
            </a-table>
            <a-collapse :bordered="false" class="lg-raw">
              <a-collapse-item key="raw" header="原始数据"><pre class="lg-json">{{ prettyJson(detail.attempts) }}</pre></a-collapse-item>
            </a-collapse>
          </template>
          <span v-else>—</span>
        </a-descriptions-item>
      </a-descriptions>
    </a-drawer>
  </div>
</template>

<style scoped>
.lg-filter { margin-bottom: 12px; row-gap: 8px; }
.lg-cap { font-size: 12px; color: var(--st-warning, #d97706); margin: -4px 0 8px; }
.lg-mono { font-size: 12px; }
.lg-sub { font-size: 12px; color: var(--st-text-3); display: flex; gap: 6px; align-items: center; }
.lg-bad { color: var(--st-danger); }
.lg-json { margin: 0; font-size: 12px; font-family: var(--st-mono); white-space: pre-wrap; word-break: break-all; max-height: 200px; overflow: auto; }
.lg-raw { margin-top: 4px; }
</style>
