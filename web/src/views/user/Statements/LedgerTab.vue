<script setup lang="ts">
/** 收入与结算 › 收入流水 › 按科目（GET /sell/ledger，可按科目、时间筛选） */
import { onMounted, reactive } from 'vue'
import Money from '@/components/Money.vue'
import EmptyState from '@/components/EmptyState.vue'
import { listLedger, type LedgerEntry, type SellerAccountCode } from '@/api/console/sell-statements'
import { formatTime } from '@/utils/format'
import { errText } from '../Wallet/helpers'
import { ACCOUNT_LABEL, LEDGER_TYPE_LABEL } from './helpers'

const emit = defineEmits<{ go: [tab: 'statements' | 'requests' | 'transfers' | 'flow'] }>()

const filter = reactive<{ account: SellerAccountCode | ''; range: string[] }>({ account: '', range: [] })
const st = reactive({ items: [] as LedgerEntry[], total: 0, page: 1, pageSize: 20, loading: false, error: '' })
async function load() {
  st.loading = true
  try {
    const r = await listLedger(
      { page: st.page, page_size: st.pageSize, account: filter.account || undefined, from: filter.range[0] || undefined, to: filter.range[1] || undefined },
      { silent: true },
    )
    st.items = r.items
    st.total = r.total
    st.error = ''
  } catch (e) {
    st.error = errText(e)
  } finally {
    st.loading = false
  }
}
function query() {
  st.page = 1
  void load()
}
function reset() {
  filter.account = ''
  filter.range = []
  query()
}
/** 关联单据落到本页的哪个页签 */
function linkTab(r: LedgerEntry): 'statements' | 'requests' | 'transfers' | 'flow' | null {
  if (r.ref_type === 'statement') return 'statements'
  if (r.ref_type === 'settlement_request') return 'requests'
  if (r.ref_type === 'income_transfer') return 'transfers'
  if (r.ref_type === 'post_batch' || r.ref_type === 'settlement_entry') return 'flow'
  return null
}
const LINK_LABEL = { statements: '对账单', requests: '结算申请', transfers: '转入记录', flow: '成交入账' }
onMounted(load)
defineExpose({ reload: load })
</script>

<template>
  <div class="lt__filter">
    <a-select v-model="filter.account" placeholder="全部科目" allow-clear style="width: 150px">
      <a-option value="">全部科目</a-option>
      <a-option v-for="(label, k) in ACCOUNT_LABEL" :key="k" :value="k">{{ label }}</a-option>
    </a-select>
    <a-range-picker v-model="filter.range" value-format="YYYY-MM-DD" style="width: 260px" />
    <span class="lt__gap" />
    <a-button type="primary" @click="query">查询</a-button>
    <a-button @click="reset">重置</a-button>
  </div>
  <a-alert v-if="st.error" type="error" class="lt__err">{{ st.error }} <a-link @click="load">重试</a-link></a-alert>
  <a-table
    :data="st.items"
    :loading="st.loading"
    row-key="id"
    :pagination="{ current: st.page, pageSize: st.pageSize, total: st.total, showTotal: true, showPageSize: true }"
    @page-change="(p: number) => { st.page = p; load() }"
    @page-size-change="(s: number) => { st.pageSize = s; st.page = 1; load() }"
  >
    <template #columns>
      <a-table-column title="时间" :width="170">
        <template #cell="{ record }"><span class="st-num">{{ formatTime(record.created_at, 'YYYY-MM-DD HH:mm:ss') }}</span></template>
      </a-table-column>
      <a-table-column title="科目" :width="130">
        <template #cell="{ record }">{{ ACCOUNT_LABEL[record.account] ?? record.account }}</template>
      </a-table-column>
      <a-table-column title="类型" :width="160">
        <template #cell="{ record }">{{ LEDGER_TYPE_LABEL[record.type] ?? record.type }}</template>
      </a-table-column>
      <a-table-column title="金额" align="right" :width="140">
        <template #cell="{ record }"><Money :value="record.amount_micros" signed detail /></template>
      </a-table-column>
      <a-table-column title="变动后余额" align="right" :width="140">
        <template #cell="{ record }"><Money :value="record.balance_after_micros" detail /></template>
      </a-table-column>
      <a-table-column title="关联">
        <template #cell="{ record }">
          <a-link v-if="linkTab(record)" @click="emit('go', linkTab(record)!)">{{ LINK_LABEL[linkTab(record)!] }}</a-link>
          <span v-else class="lt__mini">—</span>
        </template>
      </a-table-column>
    </template>
    <template #empty>
      <EmptyState compact title="暂无收入科目流水" description="成交入账、观察期届满、转入余额、结算都会在这里记一笔，流水不可修改。" />
    </template>
  </a-table>
</template>

<style scoped>
.lt__filter { display: flex; align-items: center; gap: 8px; margin-bottom: 12px; flex-wrap: wrap; }
.lt__gap { flex: 1; }
.lt__err { margin-bottom: 12px; }
.lt__mini { font-size: 12px; color: var(--st-text-3); }
</style>
