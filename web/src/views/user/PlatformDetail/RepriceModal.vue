<script setup lang="ts">
/**
 * 上游平台详情 · 批量改价：改了充值汇率或加价比例后，按 PATCH 返回的 reprice_preview 列出每个挂牌的当前价与目标价、
 * 服务费率，卖家勾选后 POST /platforms/{id}/reprice。降价下一个整分钟生效；涨价公示后生效；计入每 24 小时改价次数。
 * 已有待生效涨价的挂牌按三种情况说明（platform-utils.pendingCase）：默认保留原涨价，勾选「重新提交」时撤销原涨价、重新公示。
 */
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import UnitPrice from '@/components/UnitPrice.vue'
import { repricePlatform, type ApplyResult, type RepriceRow } from '@/api/console/sell-platforms'
import { formatPpm, formatTime } from '@/utils/format'
import { errText } from '../AssetDetail/sell-utils'
import { applyResultText, applySummary, pendingCase, pendingCaseText, REPRICE_KIND_TEXT } from './platform-utils'

const props = defineProps<{ platformId: string; rows: RepriceRow[]; feeRatePpm: number }>()
const visible = defineModel<boolean>('visible', { required: true })
const emit = defineEmits<{ done: [] }>()

const selected = ref<string[]>([])
const force = ref(false)
const saving = ref(false)
const results = ref<ApplyResult[] | null>(null)

const selectable = (r: RepriceRow) => !!r.target && (r.kind === 'decrease' || r.kind === 'increase') && r.changes_left > 0
watch(
  () => [visible.value, props.rows] as const,
  ([v]) => {
    if (!v) return
    selected.value = props.rows.filter(selectable).map((r) => r.listing_id)
    force.value = false
    results.value = null
  },
  { immediate: true },
)

const caseOf = (r: RepriceRow) => (r.target ? pendingCase(r.target, r.current, r.pending_increase?.prices ?? null) : null)
const anyKeep = computed(() => props.rows.some((r) => selected.value.includes(r.listing_id) && caseOf(r) === 'keep'))
const resultOf = (id: string) => results.value?.find((x) => x.listing_id === id)

function rowNote(r: RepriceRow): string[] {
  const out: string[] = []
  if (!r.target) out.push('成本未知，不改价')
  if (r.capped.length) out.push('成本超过模型限价，按限价上限给出，按此价售卖会亏损')
  if (r.below_floor) out.push('目标价低于模型限价下限，提交后进入低价观察')
  if (!r.cache_known) out.push('缓存成本未知，缓存价沿用当前值')
  if (r.changes_left <= 0) out.push('今日改价次数已用完')
  const c = caseOf(r)
  if (c && c !== 'normal') out.push(pendingCaseText(c))
  return out
}

async function submit() {
  if (!selected.value.length) {
    Message.warning('请至少勾选一个挂牌')
    return false
  }
  saving.value = true
  try {
    const r = await repricePlatform(props.platformId, { listing_ids: selected.value, force_resubmit: force.value }, { silent: true })
    results.value = r.results
    Message.success(applySummary(r.results))
    emit('done')
  } catch (e) {
    Message.error(errText(e))
  } finally {
    saving.value = false
  }
  return false
}
</script>

<template>
  <a-modal v-model:visible="visible" title="批量改价" width="1080px" :ok-text="results ? '关闭' : '确认改价'" :ok-loading="saving" :on-before-ok="results ? undefined : submit" :hide-cancel="!!results" unmount-on-close>
    <p class="rm__tip">
      已按新的充值汇率与加价比例重新计算目标价（服务费率 {{ formatPpm(feeRatePpm) }}）。降价在下一个整分钟生效；任一项上涨按涨价处理，公示后生效并通知买家。每次改价计入每 24 小时的改价次数。
    </p>
    <a-table
      row-key="listing_id"
      :data="rows"
      :pagination="false"
      size="small"
      :scroll="{ x: 1000, y: 420 }"
      :row-selection="{ type: 'checkbox', showCheckedAll: true, selectedRowKeys: selected }"
      :row-class="(r: any) => (selectable(r as RepriceRow) ? '' : 'rm__disabled')"
      @selection-change="(keys: (string | number)[]) => (selected = keys.map(String).filter((k) => rows.some((r) => r.listing_id === k && selectable(r))))"
    >
      <template #columns>
        <a-table-column title="分组 · 模型" :width="220">
          <template #cell="{ record: r }"><div>{{ r.group_name }}</div><div class="rm__muted st-num">{{ r.model_code }}</div></template>
        </a-table-column>
        <a-table-column title="当前价（输入 / 输出）" :width="170">
          <template #cell="{ record: r }"><UnitPrice :value="r.current.price_in_micros_per_m" bare /> / <UnitPrice :value="r.current.price_out_micros_per_m" bare /></template>
        </a-table-column>
        <a-table-column title="目标价（输入 / 输出）" :width="170">
          <template #cell="{ record: r }">
            <template v-if="r.target"><UnitPrice :value="r.target.price_in_micros_per_m" bare /> / <UnitPrice :value="r.target.price_out_micros_per_m" bare /></template>
            <span v-else class="rm__muted">—</span>
          </template>
        </a-table-column>
        <a-table-column title="变动" :width="90">
          <template #cell="{ record: r }"><a-tag size="small" :color="REPRICE_KIND_TEXT[r.kind]?.color">{{ REPRICE_KIND_TEXT[r.kind]?.label ?? r.kind }}</a-tag></template>
        </a-table-column>
        <a-table-column title="待生效涨价" :width="170">
          <template #cell="{ record: r }">
            <template v-if="r.pending_increase">
              <UnitPrice :value="r.pending_increase.prices.price_in_micros_per_m" bare /> / <UnitPrice :value="r.pending_increase.prices.price_out_micros_per_m" bare />
              <div class="rm__muted">{{ formatTime(r.pending_increase.effective_from, 'MM-DD HH:mm') }} 生效</div>
            </template>
            <span v-else class="rm__muted">—</span>
          </template>
        </a-table-column>
        <a-table-column title="今日剩余" :width="80" align="right"><template #cell="{ record: r }"><span class="st-num">{{ r.changes_left }}</span></template></a-table-column>
        <a-table-column title="说明">
          <template #cell="{ record: r }">
            <div v-if="resultOf(r.listing_id)" class="rm__result">{{ applyResultText(resultOf(r.listing_id)!) }}</div>
            <div v-for="n in rowNote(r)" :key="n" class="rm__muted">{{ n }}</div>
          </template>
        </a-table-column>
      </template>
    </a-table>
    <div v-if="!results && anyKeep" class="rm__force">
      <a-checkbox v-model="force">重新提交已有待生效涨价的挂牌</a-checkbox>
      <div class="rm__muted">不勾选时保留原涨价、不提交这些挂牌；勾选后撤销原涨价，按新目标价重新公示。</div>
    </div>
  </a-modal>
</template>

<style scoped>
.rm__tip { font-size: 12px; color: var(--st-text-3); margin: 0 0 10px; line-height: 1.6; }
.rm__muted { color: var(--st-text-3); font-size: 12px; }
.rm__result { color: var(--st-primary-fill, var(--color-primary-6)); font-size: 12px; }
.rm__force { margin-top: 12px; }
:deep(.rm__disabled) { opacity: 0.6; }
</style>
