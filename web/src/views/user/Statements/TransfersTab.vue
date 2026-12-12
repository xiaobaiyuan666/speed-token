<script setup lang="ts">
/** 收入与结算 › 转入记录（GET /wallet/income-transfers） */
import { onMounted, reactive } from 'vue'
import Money from '@/components/Money.vue'
import EmptyState from '@/components/EmptyState.vue'
import { listIncomeTransfers, type IncomeTransfer } from '@/api/console/wallet'
import { formatTime } from '@/utils/format'
import { errText, TRANSFER_STATUS } from '../Wallet/helpers'
import AutoTransferCard from './AutoTransferCard.vue' // 余额不足时自动转入

defineProps<{ transferBlocked: string }>()
const emit = defineEmits<{ transfer: [] }>()

const st = reactive({ items: [] as IncomeTransfer[], total: 0, page: 1, pageSize: 20, loading: false, error: '' })
async function load() {
  st.loading = true
  try {
    const r = await listIncomeTransfers({ page: st.page, page_size: st.pageSize }, { silent: true })
    st.items = r.items
    st.total = r.total
    st.error = ''
  } catch (e) {
    st.error = errText(e)
  } finally {
    st.loading = false
  }
}
onMounted(load)
defineExpose({ reload: load })
</script>

<template>
  <AutoTransferCard />
  <a-alert v-if="st.error" type="error" class="tt__err">{{ st.error }} <a-link @click="load">重试</a-link></a-alert>
  <a-table
    :data="st.items"
    :loading="st.loading"
    row-key="id"
    :pagination="{ current: st.page, pageSize: st.pageSize, total: st.total, showTotal: true }"
    @page-change="(p: number) => { st.page = p; load() }"
  >
    <template #columns>
      <a-table-column title="时间" :width="170">
        <template #cell="{ record }"><span class="st-num">{{ formatTime(record.created_at, 'YYYY-MM-DD HH:mm') }}</span></template>
      </a-table-column>
      <a-table-column title="转入单号" :width="230">
        <template #cell="{ record }">
          <span class="st-num">{{ record.transfer_no }}</span>
          <div class="tt__mini">{{ record.mode === 'statement' ? '整单转入' : record.auto ? '自动转入（余额低于阈值）' : '随时转入' }}</div>
        </template>
      </a-table-column>
      <a-table-column title="金额" align="right" :width="130">
        <template #cell="{ record }"><Money :value="record.amount_micros" /></template>
      </a-table-column>
      <a-table-column title="转入前可用收入" align="right" :width="150">
        <template #cell="{ record }"><Money :value="record.available_before_micros" /></template>
      </a-table-column>
      <a-table-column title="转入后充值余额" align="right" :width="150">
        <template #cell="{ record }"><Money :value="record.cash_after_micros" /></template>
      </a-table-column>
      <a-table-column title="状态">
        <template #cell="{ record }">
          <a-tag size="small" class="st-tag" :class="`st-tag--${TRANSFER_STATUS[record.status]?.color ?? 'gray'}`">
            {{ TRANSFER_STATUS[record.status]?.label ?? record.status }}
          </a-tag>
          <div v-if="record.status === 'rejected' && record.reject_reason" class="tt__mini">{{ record.reject_reason }}</div>
          <div v-else-if="record.status === 'pending_review'" class="tt__mini">复核结果会通过站内信通知你</div>
        </template>
      </a-table-column>
    </template>
    <template #empty>
      <EmptyState compact title="还没有转入记录" description="卖出收入过了观察期即可转入余额，即时到账，只能用于本平台消费。">
        <a-button type="primary" :disabled="!!transferBlocked" @click="emit('transfer')">转入余额</a-button>
      </EmptyState>
    </template>
  </a-table>
</template>

<style scoped>
.tt__err { margin-bottom: 12px; }
.tt__mini { font-size: 12px; color: var(--st-text-3); line-height: 18px; }
</style>
