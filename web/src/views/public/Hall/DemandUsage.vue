<script setup lang="ts">
import { onUnmounted, ref, shallowRef } from 'vue'
import { getLog, listLogs } from '@/api/console/usage'
import type { BuyerDemand } from '@/api/console/buy-demands'
import { beijingShort } from '@/utils/keyBudget'
import { formatMoneyTrim } from '@/utils/format'
import { repriceWorkload } from '../../user/Usage/reprice'
import type { Workload } from '../ModelDetail/quoteEstimate'
import { matchesUsage } from './demands'

const props = defineProps<{ demand: Pick<BuyerDemand, 'model_code' | 'kind'> }>()
const emit = defineEmits<{ apply: [usage: Workload] }>()
const rows = shallowRef<{ label: string; value: string }[]>([])
const applied = ref('')
const loading = ref(false)
const message = ref('')
const controller = new AbortController()
const { signal } = controller
onUnmounted(() => controller.abort())

// 只有买家主动点选才读账单。只取这个模型的成功请求，按明细的计费分项还原净用量。
async function recent() {
  if (loading.value) return
  loading.value = true
  message.value = ''
  try {
    const now = Date.now()
    const logs = await listLogs({
      model: props.demand.model_code, status: 'success', page_size: 10,
      from: new Date(now - 7 * 86400000).toISOString(), to: new Date(now).toISOString(),
    }, { signal, silent: true })
    if (signal.aborted) return
    rows.value = logs.items.filter(r => matchesUsage(props.demand, r)).map(r => ({
      label: [beijingShort(r.request_time), r.listing_short_code && '@' + r.listing_short_code,
        formatMoneyTrim(r.cost_micros)].filter(Boolean).join(' · '),
      value: r.request_id,
    }))
    if (!rows.value.length) message.value = '近 7 天最近 10 次成功请求中没有可用账单，可手动填写用量。'
  } catch {
    if (!signal.aborted) message.value = '近期账单读取失败，可重试或手动填写用量。'
  } finally {
    if (!signal.aborted) loading.value = false
  }
}

async function apply(id: string) {
  if (loading.value || !rows.value.some(r => r.value === id)) return
  loading.value = true
  message.value = ''
  try {
    const detail = await getLog(id, { signal, silent: true })
    if (signal.aborted) return
    const usage = detail.request_id === id && matchesUsage(props.demand, detail) ? repriceWorkload(detail) : null
    if (!usage) {
      message.value = '这笔账单无法还原用量，请换一笔。'
      return
    }
    applied.value = id
    emit('apply', usage)
  } catch {
    if (!signal.aborted) message.value = '读取账单明细失败，请重试。'
  } finally {
    if (!signal.aborted) loading.value = false
  }
}
</script>

<template>
  <div class="recent">
    <a-link v-if="!rows.length" :disabled="loading" @click="recent">{{ loading ? '读取中…' : '从近期账单带入用量' }}</a-link>
    <template v-else>
      <label>近 7 天 · 最近 10 次成功请求中的已计费账单（北京时间）
        <a-select :model-value="applied || undefined" :loading="loading" :disabled="loading" :options="rows"
          placeholder="选择一笔账单带入用量" @change="apply(String($event))" />
      </label>
      <p v-if="applied">按原单净用量试算一次，已扣除原线路附加量。可调整下方用量，不会重发请求。</p>
    </template>
    <p v-if="message" role="status">{{ message }}</p>
  </div>
</template>

<style scoped>
.recent { margin: 0 0 14px; color: var(--st-text-2); font-size: 13px; }
.recent :deep(.arco-select) { display: flex; margin-top: 6px; max-width: 320px; }
.recent p { margin: 6px 0 0; }
</style>
