<script setup lang="ts">
import { computed, ref, shallowRef, watch } from 'vue'
import { getWatchOutcomes, type WatchOutcome, type WatchOutcomeReport } from '@/api/admin/models'
import { formatNumber, formatPercent } from '@/utils/format'
import { beijingShort } from '@/utils/keyBudget'
import { alertNames, initialWindow, outcomeModels, outcomeRate, outcomeTotals } from './outcomes'

defineEmits<{ inspect: [code: string] }>()
const report = shallowRef<WatchOutcomeReport>()
const refresh = ref(0)
const loading = ref(false)
const error = ref('')
const period = ref<'complete' | 'observing'>('complete')
const kind = ref<WatchOutcome['kind']>('all')
const search = ref('')
const page = ref(1)
const size = 8
const observing = computed(() => period.value === 'observing')
const items = computed(() => report.value?.items ?? [])
const totals = computed(() => outcomeTotals(items.value, observing.value))
const models = computed(() => outcomeModels(items.value, observing.value, kind.value, search.value))
const shown = computed(() => models.value.slice((page.value - 1) * size, page.value * size))
const empty = computed(() => {
  if (search.value.trim()) return '没有匹配的模型'
  if (!items.value.length) return '这段时间还没有发出自选提醒'
  if (!totals.value[0].messages) return observing.value ? '最近 7 天没有发出提醒' : '还没有观察满 7 天的提醒'
  return '这段时间没有发出' + alertNames[kind.value] + '提醒'
})

watch([search, period, kind], () => { page.value = 1 })
watch(refresh, async (_, __, cleanup) => {
  const controller = new AbortController()
  cleanup(() => controller.abort())
  error.value = ''
  loading.value = true
  try {
    const data = await getWatchOutcomes({ silent: true, signal: controller.signal })
    if (controller.signal.aborted) return
    if (!report.value) period.value = initialWindow(data.items)
    report.value = data
    page.value = Math.min(page.value, Math.max(1, Math.ceil(models.value.length / size)))
  } catch {
    if (!controller.signal.aborted) error.value = '提醒后成交数据加载失败'
  } finally {
    if (!controller.signal.aborted) loading.value = false
  }
}, { immediate: true })
</script>

<template>
  <section class="outcomes" aria-label="自选提醒后成交">
    <div class="oc-line">
      <a-radio-group v-model="period" type="button" size="small" aria-label="观察进度">
        <a-radio value="complete">已满 7 天</a-radio>
        <a-radio value="observing">观察中</a-radio>
      </a-radio-group>
      <a-button size="small" :loading="loading" @click="refresh++">{{ error ? '重试' : '刷新' }}</a-button>
    </div>
    <p v-if="loading" role="status">正在核对提醒后的扣费记录…</p>
    <a-alert v-else-if="error" type="error">{{ error }}</a-alert>
    <template v-else-if="report">
      <p class="oc-muted">
        发信时间 {{ beijingShort(observing ? report.cutoff : report.from) }} 至 {{ beijingShort(observing ? report.as_of : report.cutoff) }}（北京时间）
        <span v-if="observing"> · 观察未满 7 天，只显示当前人数</span>
      </p>
      <div class="oc-options">
        <button v-for="item in totals" :key="item.kind" type="button" :aria-pressed="kind === item.kind" @click="kind = item.kind">
          <span>{{ item.label }}</span>
          <b>{{ observing ? formatNumber(item.buyers) + ' 人扣费' : formatPercent(item.rate) }}</b>
          <small>{{ formatNumber(item.recipients) }} 人收到 · {{ formatNumber(item.messages) }} 条</small>
          <small v-if="!observing">{{ formatNumber(item.buyers) }} 人在 7 天内扣费</small>
        </button>
      </div>
      <div class="oc-line">
        <strong>{{ alertNames[kind] }} · {{ models.length }} 个模型</strong>
        <a-input v-model="search" placeholder="查找模型" aria-label="查找提醒模型" allow-clear size="small" />
      </div>
      <div class="oc-grid oc-head">
        <span>模型</span><span>发信条数</span><span>收到人数</span><span>扣费人数</span><span>7 日转化率</span><span>联查</span>
      </div>
      <div v-for="row in shown" :key="row.model_code" class="oc-grid oc-row">
        <b>{{ row.model_code }}</b>
        <span><small>发信条数</small>{{ formatNumber(row.messages) }}</span>
        <span><small>收到人数</small>{{ formatNumber(row.recipients) }}</span>
        <span><small>扣费人数</small>{{ formatNumber(row.buyers) }}</span>
        <span><small>7 日转化率</small>{{ observing ? '观察中' : formatPercent(outcomeRate(row)) }}</span>
        <a-link @click="$emit('inspect', row.model_code)">看供需</a-link>
      </div>
      <a-empty v-if="!shown.length" :description="empty" />
      <a-pagination v-if="models.length > size" v-model:current="page" :page-size="size" :total="models.length" size="small" simple />
      <p class="oc-muted">7 日转化率为收到站内信后 168 小时内在同一模型扣费的人数占比。连续提醒时，每笔调用只匹配最近一条。各组按账号去重，人数不能相加。</p>
      <p class="oc-muted">含赠金，退款不扣减，排除自购。自动调用也计入，不能据此判断买家点过提醒或因提醒而成交。</p>
    </template>
  </section>
</template>

<style scoped>
.outcomes { color: var(--st-text-1); font-size: 13px; line-height: 1.6; font-variant-numeric: tabular-nums; }
.oc-line { display: flex; align-items: center; justify-content: space-between; flex-wrap: wrap; gap: 8px; }
.oc-line :deep(.arco-input-wrapper) { width: 185px; }
.oc-muted, .oc-head, .oc-row small { color: var(--st-text-3); font-size: 12px; }
.oc-muted { margin: 8px 0; }
.oc-options { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 12px; margin: 14px 0 22px; }
.oc-options button { background: transparent; text-align: left; font: inherit; color: var(--st-text-2); border: 1px solid var(--st-table-line); border-radius: 8px; cursor: pointer; padding: 12px 16px; }
.oc-options button:hover { border-color: var(--st-primary-fill); }
.oc-options button[aria-pressed=true] { border-color: var(--st-primary-fill); color: var(--st-primary-fill); background: rgb(var(--primary-1)); }
.oc-options b { display: block; font-size: 21px; font-weight: 500; }
.oc-options small { display: block; font-size: 12px; }
.oc-grid { display: grid; grid-template-columns: minmax(140px, 2fr) repeat(4, minmax(68px, 1fr)) 65px; gap: 8px; align-items: center; padding: 10px; overflow-wrap: anywhere; }
.oc-head { background: var(--st-bg-page); margin-top: 10px; }
.oc-row { border-bottom: 1px solid var(--st-table-line); }
.oc-row small { display: none; }
.oc-row b { font-weight: 500; }
.oc-row :deep(.arco-link) { font-size: 13px; }
.outcomes :deep(.arco-pagination) { margin: 12px 0; justify-content: flex-end; }
@media (max-width: 700px) {
  .oc-options { grid-template-columns: 1fr; gap: 6px; margin-bottom: 16px; }
  .oc-options button { display: grid; align-items: center; grid-template-columns: 1fr auto; padding: 8px 10px; column-gap: 6px; }
  .oc-options b { font-size: 16px; text-align: right; }
  .oc-options small:last-child:nth-child(4) { text-align: right; }
  .oc-options small:nth-child(3):last-child { grid-column: 1 / -1; }
  .oc-line :deep(.arco-input-wrapper) { width: 100%; }
  .oc-grid { grid-template-columns: 1fr 1fr; padding: 12px 0; gap: 6px; }
  .oc-grid b { grid-column: 1 / -1; }
  .oc-row small { display: block; }
  .oc-head { display: none; }
  .oc-row :deep(.arco-link) { justify-self: start; padding-inline: 0; }
}
</style>
