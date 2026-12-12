<script setup lang="ts">
/**
 * 批量改价：资产下已上架、已暂停的挂牌按「平台指导价 / 本站当前最低价 / 官方参考价 × 同一比例」改价。
 * 先预览（逐行目标价、生效时间、今天剩余改价次数、超出上限按上限、低于下限提示），确认后逐个提交，结果汇总成功与失败。
 * 规则同单个改价（6.3）：降价下一个整分钟生效、涨价公示后生效、占每日改价次数。POST /console/sell/assets/{id}/price-batch
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import UnitPrice from '@/components/UnitPrice.vue'
import { batchPrice, type BatchBasis, type BatchResp, type BatchRow } from '@/api/console/sell-pricing'
import { formatTime } from '@/utils/format'
import { showErr } from './sell-utils'

const props = defineProps<{ assetId: string }>()
const visible = defineModel<boolean>('visible', { default: false })
const emit = defineEmits<{ done: [] }>()

const BASIS_LABEL: Record<BatchBasis, string> = { guide: '平台指导价', market: '本站当前最低价（不含你自己）', ref: '官方参考价' }
const form = reactive({ basis: 'guide' as BatchBasis, pct: 95 })
const preview = ref<BatchResp | null>(null)
const result = ref<BatchResp | null>(null)
const loading = ref(false)
const picked = ref<string[]>([])

watch(visible, (v) => {
  if (v) {
    preview.value = null
    result.value = null
    void doPreview()
  }
})
watch(() => [form.basis, form.pct], () => visible.value && void doPreview())

async function doPreview() {
  if (!(form.pct >= 10 && form.pct <= 150)) return
  loading.value = true
  try {
    preview.value = await batchPrice(props.assetId, { basis: form.basis, ratio_ppm: Math.round(form.pct * 10_000), dry_run: true }, { silent: true })
    picked.value = preview.value.rows.filter((r) => r.ok).map((r) => r.listing_id)
  } catch (e) {
    preview.value = null
    showErr(e)
  } finally {
    loading.value = false
  }
}
const rows = computed<BatchRow[]>(() => (result.value ?? preview.value)?.rows ?? [])

async function submit(): Promise<boolean> {
  if (result.value) return true
  if (!picked.value.length) {
    Message.info('没有可以提交的挂牌')
    return false
  }
  loading.value = true
  try {
    result.value = await batchPrice(props.assetId, { basis: form.basis, ratio_ppm: Math.round(form.pct * 10_000), listing_ids: picked.value }, { silent: true })
    const r = result.value
    if (r.failed) Message.warning(`已提交 ${r.succeeded} 个，${r.failed} 个没改成（原因见表格）`)
    else Message.success(`已提交 ${r.succeeded} 个挂牌的改价`)
    emit('done')
  } catch (e) {
    showErr(e)
  } finally {
    loading.value = false
  }
  return false
}
function kindText(r: BatchRow) {
  if (!r.effective_at) return '—'
  return `${r.kind === 'increase' ? '涨价，' : ''}${formatTime(r.effective_at, 'MM-DD HH:mm')} 生效`
}
</script>

<template>
  <a-modal v-model:visible="visible" title="批量改价" :width="860" :ok-text="result ? '完成' : `提交 ${picked.length} 个`" :ok-loading="loading" :on-before-ok="submit" unmount-on-close>
    <div class="bp__bar">
      按
      <a-select v-model="form.basis" style="width: 220px" :disabled="!!result">
        <a-option v-for="(v, k) in BASIS_LABEL" :key="k" :value="k">{{ v }}</a-option>
      </a-select>
      的
      <a-input-number v-model="form.pct" :min="10" :max="150" :step="1" :precision="2" style="width: 110px" :disabled="!!result"><template #suffix>%</template></a-input-number>
      统一改价
    </div>
    <p class="bp__muted">降价下一个整分钟生效；任一项上涨要先公示（一般 24 小时）后生效；每个挂牌 24 小时内最多改 3 次。超出限价上限的按上限填。</p>
    <a-table v-model:selected-keys="picked" :data="rows" :loading="loading" row-key="listing_id" :pagination="false" size="small"
      :row-selection="result ? undefined : { type: 'checkbox', showCheckedAll: true }">
      <template #columns>
        <a-table-column title="模型" data-index="model_code" />
        <a-table-column title="现价 输入 / 输出">
          <template #cell="{ record: r }"><UnitPrice :value="r.current_in_micros_per_m" bare /> / <UnitPrice :value="r.current_out_micros_per_m" bare /></template>
        </a-table-column>
        <a-table-column title="改为">
          <template #cell="{ record: r }">
            <template v-if="r.target_in_micros_per_m !== null"><UnitPrice :value="r.target_in_micros_per_m" bare /> / <UnitPrice :value="r.target_out_micros_per_m" bare /></template>
            <span v-else class="bp__muted">—</span>
            <div v-if="r.capped" class="bp__warn">超出限价上限，按上限填</div>
            <div v-if="r.below_floor" class="bp__warn">低于限价下限：可以提交，进入低价观察期（抽检更密）</div>
          </template>
        </a-table-column>
        <a-table-column title="生效时间" :width="150"><template #cell="{ record: r }">{{ kindText(r) }}</template></a-table-column>
        <a-table-column title="今天还能改" :width="96"><template #cell="{ record: r }">{{ r.changes_left }} 次</template></a-table-column>
        <a-table-column title="结果" :width="200">
          <template #cell="{ record: r }">
            <span v-if="r.error" class="bp__err">{{ r.error }}</span>
            <span v-else-if="result" class="bp__ok">已提交</span>
            <span v-else class="bp__muted">可提交</span>
          </template>
        </a-table-column>
      </template>
    </a-table>
    <div v-if="result" class="bp__sum">成功 {{ result.succeeded }} 个，失败 {{ result.failed }} 个。</div>
  </a-modal>
</template>

<style scoped>
.bp__bar { display: flex; align-items: center; gap: 8px; margin-bottom: 6px; }
.bp__muted { font-size: 12px; color: var(--st-text-3); margin: 0 0 10px; }
.bp__warn { font-size: 12px; color: var(--st-warning); }
.bp__err { font-size: 12px; color: var(--st-danger, #f53f3f); }
.bp__ok { font-size: 12px; color: var(--st-success); }
.bp__sum { margin-top: 10px; font-size: 13px; }
</style>
