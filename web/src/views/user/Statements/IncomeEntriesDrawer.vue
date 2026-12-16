<script setup lang="ts">
import { ref, watch } from 'vue'
import CopyText from '@/components/CopyText.vue'
import Money from '@/components/Money.vue'
import EmptyState from '@/components/EmptyState.vue'
import { listIncomeEntries, type IncomeDailyRow, type Statement, type StatementEntry } from '@/api/console/sell-statements'
import { formatTime } from '@/utils/format'
import { ENTRY_TYPE_LABEL, errMsg } from './helpers'
import IncomeTraceDrawer from './IncomeTraceDrawer.vue'
import { drillQuery } from './income-daily'

const props = defineProps<{ row?: IncomeDailyRow | null; statement?: Statement | null }>()
const emit = defineEmits<{ close: []; statement: [id: string] }>()
const page = ref(1)
const pageSize = 20
const entries = ref<StatementEntry[]>([])
const total = ref(0)
const loading = ref(false)
const error = ref('')
const traceId = ref<string>()
let seq = 0

async function load(n: number) {
  const { row, statement } = props
  const call = ++seq
  entries.value = []
  error.value = ''
  page.value = n
  if (!row && !statement) return
  const query = row ? drillQuery(row) : { statement_id: statement!.id }
  loading.value = true
  try {
    const data = await listIncomeEntries({ ...query, page: n, page_size: pageSize }, { silent: true })
    if (call !== seq) return
    entries.value = data.items
    total.value = data.total
  } catch (e) {
    if (call === seq) error.value = errMsg(e, '结算明细加载失败')
  } finally {
    if (call === seq) loading.value = false
  }
}
watch(() => [props.row, props.statement], () => {
  traceId.value = undefined
  total.value = 0
  void load(1)
}, { immediate: true })
</script>

<template>
  <a-drawer :visible="!!row || !!statement" title="结算明细" width="min(980px, 100vw)" :footer="false" @cancel="emit('close')">
    <template v-if="row || statement">
      <div v-if="row" class="entries-summary">
        <strong>{{ row.day }}</strong>
        <span v-if="row.model_code">{{ row.model_code }} <template v-if="row.short_code">@{{ row.short_code }}</template></span>
        <span v-else>服务费返还 / 补偿 / 调整</span>
        <span>当日应结 <Money :value="row.income_micros" detail /></span>
      </div>
      <div v-else-if="statement" class="entries-summary">
        <strong>{{ statement.period }} · {{ statement.statement_no }}</strong>
        <span>共 {{ statement.entry_count }} 笔分录</span>
      </div>
      <p v-if="row" class="entries-hint">按对账单归属日计入。跨日调用以结束时间为准，冲正跟随原成交，已出单的按冲正入账日计入。</p>
      <p v-else class="entries-hint">按实际出单范围列示，包含本期收录的往期分录。</p>
      <a-alert v-if="error" type="error">{{ error }} <a-link @click="load(page)">重试</a-link></a-alert>
      <a-table v-else row-key="id" :data="entries" :loading="loading" :scroll="{ x: 900 }"
        :pagination="{ current: page, pageSize, total, showTotal: true }" @page-change="load">
        <template #empty><EmptyState title="暂无结算明细" description="分录状态可能已变化，请刷新收入汇总。" compact /></template>
        <template #columns>
          <a-table-column title="归属时间 / 类型" :width="166">
            <template #cell="{ record }">
              <div>{{ formatTime(record.settle_at ?? record.created_at) }}</div>
              {{ ENTRY_TYPE_LABEL[record.type] ?? record.type }}
            </template>
          </a-table-column>
          <a-table-column title="用量记录 / 分录" :width="240">
            <template #cell="{ record }">
              <div v-if="record.usage_record_id"><CopyText :text="record.usage_record_id" /></div>
              <div class="entry-id"><CopyText :text="record.id" /></div>
              <div v-if="record.reverses_entry_id" class="entry-id">原分录 <CopyText :text="record.reverses_entry_id" /></div>
            </template>
          </a-table-column>
          <a-table-column title="成交 / 冲正" align="right" :width="120">
            <template #cell="{ record }"><Money v-if="['deal', 'probe', 'reversal'].includes(record.type)" :value="record.gross_amount_micros" detail /><span v-else>—</span></template>
          </a-table-column>
          <a-table-column title="服务费变动" align="right" :width="120">
            <template #cell="{ record }"><Money :value="-record.platform_fee_micros" signed detail /></template>
          </a-table-column>
          <a-table-column title="应结变动" align="right" :width="120">
            <template #cell="{ record }"><Money :value="record.seller_income_micros" signed detail /></template>
          </a-table-column>
          <a-table-column v-if="row" title="对账单" :width="160">
            <template #cell="{ record }">
              <a-link v-if="record.statement_id" @click="emit('statement', record.statement_id)">{{ record.statement_no }}</a-link>
              <span v-else>未出单</span>
            </template>
          </a-table-column>
          <a-table-column title="结算" fixed="right" :width="98">
            <template #cell="{ record }">
              <a-link v-if="record.usage_record_id" @click="traceId = record.usage_record_id">逐笔对账</a-link>
              <span v-else>—</span>
            </template>
          </a-table-column>
        </template>
      </a-table>
      <IncomeTraceDrawer v-if="traceId" :usage-id="traceId" @close="traceId = undefined" />
    </template>
  </a-drawer>
</template>

<style scoped>
.entries-summary { display: flex; flex-wrap: wrap; gap: 6px 16px; align-items: baseline; }
.entries-hint, .entry-id { color: var(--st-text-3); font-size: 12px; }
.entries-hint { margin: 8px 0 16px; line-height: 1.6; }
</style>
