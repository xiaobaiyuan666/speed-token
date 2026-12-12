<script setup lang="ts">
/**
 * 成本变动记录（GET /console/sell/assets/{id}/cost-history，分页）。
 * 平台详情分组表的「成本变动记录」抽屉与资产详情「成本与同步」页签共用。
 */
import { onMounted, ref, watch } from 'vue'
import { getCostHistory, type CostChange } from '@/api/console/sell-platforms'
import { formatTime } from '@/utils/format'
import { errText } from '../AssetDetail/sell-utils'
import { ppmDecimal } from '../PlatformImport/import-utils'
import { COST_SOURCE_TEXT, OUTCOME_TEXT } from './platform-utils'

const props = defineProps<{ assetId: string; refreshKey?: number }>()

const items = ref<CostChange[]>([])
const total = ref(0)
const page = ref(1)
const pageSize = 20
const loading = ref(false)
const err = ref('')

async function load() {
  loading.value = true
  err.value = ''
  try {
    const r = await getCostHistory(props.assetId, { page: page.value, page_size: pageSize }, { silent: true })
    items.value = r.items ?? []
    total.value = r.total
  } catch (e) {
    err.value = errText(e)
  } finally {
    loading.value = false
  }
}
onMounted(load)
watch(
  () => [props.assetId, props.refreshKey],
  () => {
    page.value = 1
    load()
  },
)
function onPage(p: number) {
  page.value = p
  load()
}

const multText = (m: number | null, peak: number | null) => (m === null ? '—' : `${ppmDecimal(m)}${peak && peak > 1_000_000 ? ` × 峰时 ${ppmDecimal(peak)}` : ''}`)
const resultsText = (c: CostChange) => {
  const rs = c.results ?? []
  if (!rs.length) return ''
  return rs.map((r) => r.note || r.action).join('；')
}
</script>

<template>
  <div>
    <a-alert v-if="err" type="error" class="ch__mb">{{ err }} <a-link @click="load">重试</a-link></a-alert>
    <a-table
      row-key="id"
      :data="items"
      :loading="loading"
      size="small"
      :pagination="total > pageSize ? { total, current: page, pageSize, size: 'small' } : false"
      :scroll="{ x: 760 }"
      @page-change="onPage"
    >
      <template #columns>
        <a-table-column title="确认时间" :width="140"><template #cell="{ record: c }">{{ formatTime(c.confirmed_at, 'MM-DD HH:mm') }}</template></a-table-column>
        <a-table-column title="倍率变化" :width="170">
          <template #cell="{ record: c }">
            <span class="st-num">{{ multText(c.old_mult_ppm, c.old_peak_ppm) }} → {{ multText(c.new_mult_ppm, c.new_peak_ppm) }}</span>
          </template>
        </a-table-column>
        <a-table-column title="来源" :width="110"><template #cell="{ record: c }">{{ COST_SOURCE_TEXT[c.source as keyof typeof COST_SOURCE_TEXT] ?? c.source }}</template></a-table-column>
        <a-table-column title="处理结果" :width="160">
          <template #cell="{ record: c }">
            {{ c.outcome ? (OUTCOME_TEXT[c.outcome as keyof typeof OUTCOME_TEXT] ?? c.outcome) : '—' }}
            <a-tooltip v-if="c.anomaly" :content="c.anomaly_ack_at ? `已于 ${formatTime(c.anomaly_ack_at, 'MM-DD HH:mm')} 确认` : '倍率比上次确认值下降超过 50%，确认前不按此值暂停或恢复挂牌'">
              <a-tag size="small" :color="c.anomaly_ack_at ? 'gray' : 'red'" class="ch__ml">降幅异常{{ c.anomaly_ack_at ? '（已确认）' : '' }}</a-tag>
            </a-tooltip>
          </template>
        </a-table-column>
        <a-table-column title="说明"><template #cell="{ record: c }"><span class="ch__muted">{{ resultsText(c) || '—' }}</span></template></a-table-column>
      </template>
      <template #empty><span class="ch__muted">还没有成本变动</span></template>
    </a-table>
  </div>
</template>

<style scoped>
.ch__mb { margin-bottom: 8px; }
.ch__ml { margin-left: 6px; }
.ch__muted { color: var(--st-text-3); font-size: 12px; }
</style>
