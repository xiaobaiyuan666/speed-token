<script setup lang="ts">
import { computed, onActivated, onDeactivated, ref, shallowRef, watch } from 'vue'
import { getRecoveryReport, type RecoveryReport, type RecoveryStage } from '@/api/admin/models'
import { formatNumber, formatTime } from '@/utils/format'
import { rate } from './delivery'
import { recoveryLink, recoveryRows, recoveryTotals, stageNames } from './recovery'

const report = shallowRef<RecoveryReport>()
const busy = ref(false)
const failed = ref(false)
const stage = ref<RecoveryStage | 'all'>('all')
const query = ref('')
const page = ref(1)
const size = 10
const totals = computed(() => recoveryTotals(report.value?.events ?? {}))
const rows = computed(() => recoveryRows(report.value?.items ?? [], stage.value, query.value))
const shown = computed(() => rows.value.slice((page.value - 1) * size, page.value * size))
watch([stage, query], () => { page.value = 1 })

// 只在打开和手动刷新时读快照，切走后废弃迟到的响应。
let pending: AbortController | undefined
async function refresh() {
  pending?.abort()
  const request = new AbortController()
  pending = request
  busy.value = true
  failed.value = false
  try {
    const next = await getRecoveryReport({ silent: true, signal: request.signal })
    if (request.signal.aborted) return
    report.value = next
    page.value = Math.min(page.value, Math.max(1, Math.ceil(rows.value.length / size)))
  } catch {
    if (!request.signal.aborted) {
      report.value = undefined
      failed.value = true
    }
  } finally {
    if (!request.signal.aborted) busy.value = false
  }
}
onActivated(refresh)
onDeactivated(() => pending?.abort())
</script>

<template>
  <section class="recovery" aria-label="线路恢复" :aria-busy="busy">
    <div class="toolbar">
      <strong>网关共享记录</strong>
      <span v-if="report" class="hint">{{ formatTime(report.from, 'MM-DD HH:mm') }} 至 {{ formatTime(report.as_of, 'MM-DD HH:mm:ss') }}</span>
      <a-button size="small" :loading="busy" @click="refresh">刷新</a-button>
    </div>
    <a-alert v-if="failed" type="warning">暂时无法读取网关共享状态，请稍后刷新。</a-alert>
    <template v-else-if="report">
      <div class="totals">
        <div>首次冷却<b>{{ formatNumber(totals.started) }} 次</b><small>其中上游限流 {{ formatNumber(totals.limited) }} 次</small></div>
        <div>验证成功率<b>{{ rate(totals.success, totals.completed) }}</b>
          <small>{{ totals.completed ? '成功 ' + formatNumber(totals.success) + ' / ' + formatNumber(totals.completed) + ' 次' : '暂无有效验证结果' }}</small>
        </div>
        <div>两分钟内复发<b :class="{ warn: totals.relapse }">{{ formatNumber(totals.relapse) }} 次</b><small>恢复后再次冷却</small></div>
      </div>
      <div class="toolbar">
        <strong>在售线路</strong>
        <a-select v-model="stage" aria-label="线路状态" size="small">
          <a-option value="all">全部状态</a-option>
          <a-option v-for="(label, key) in stageNames" :key="key" :value="key">{{ label }}</a-option>
        </a-select>
        <a-input v-model="query" size="small" placeholder="模型、短码或接口" allow-clear aria-label="搜索线路" />
        <span class="hint">{{ formatNumber(rows.length) }} 条</span>
      </div>
      <div v-for="line in shown" :key="[line.listing_id, line.call_type, line.stream].join('/')" class="row">
        <div><strong>{{ line.model_code }}@{{ line.short_code }}</strong>
          <small>{{ line.call_type }} · {{ line.stream ? '流式' : '非流式' }}</small>
        </div>
        <div><span :class="{ warn: line.stage === 'cooling' }">{{ stageNames[line.stage] }}</span>
          <small v-if="line.stage === 'due'">等待下一次合适的请求</small>
          <small v-else-if="line.until">{{ line.stage === 'cooling' ? '最早验证' : line.stage === 'trial' ? '名额保留至' : '观察至' }} {{ formatTime(line.until, 'HH:mm:ss') }}</small>
        </div>
        <router-link :to="recoveryLink(line)">查看挂牌</router-link>
      </div>
      <a-empty v-if="!rows.length" :description="report.items.length ? '没有符合筛选条件的线路' : '暂无冷却或恢复中的共享线路'" />
      <a-pagination v-if="rows.length > size" v-model:current="page" :page-size="size" :total="rows.length" size="small" simple />
      <details>
        <summary>如何理解这组数据</summary>
        <p>统计最近 60 个分钟时段，含当前分钟。验证成功率只统计已有明确结果的恢复请求，排除中途取消等 {{ formatNumber(totals.released) }} 次释放名额的请求。复发次数单独统计，可能来自更早恢复的线路。</p>
        <p>下方列表按挂牌、接口和流式模式分别展示刷新时的状态。冷却结束后等待正常请求验证，不主动发起模型调用。仅在单台网关记录的变化不计入共享统计。</p>
      </details>
    </template>
  </section>
</template>

<style scoped>
.recovery { font-size: 13px; line-height: 1.6; color: var(--st-text-1); font-variant-numeric: tabular-nums; }
.toolbar { display: flex; flex-wrap: wrap; gap: 8px 12px; align-items: center; margin-bottom: 10px; }
.toolbar :deep(.arco-select) { width: 108px; }
.toolbar :deep(.arco-input-wrapper) { width: 180px; }
.toolbar :deep(.arco-btn) { margin-left: auto; }
.totals { display: grid; grid-template-columns: repeat(3, 1fr); gap: 8px; margin: 12px 0 20px; }
.totals > div { border-radius: 6px; padding: 12px; background: var(--color-fill-1); }
.totals b { display: block; font-size: 20px; font-weight: 600; }
.row { display: grid; grid-template-columns: minmax(0, 1fr) minmax(154px, 35%) auto; gap: 10px; padding: 12px 4px; align-items: center; border-top: 1px solid var(--st-table-line); overflow-wrap: anywhere; }
.row a { color: rgb(var(--primary-6)); text-decoration: none; }
.row a:hover { text-decoration: underline; }
small, .hint, details { font-size: 12px; color: var(--st-text-3); }
small { display: block; }
.warn { color: rgb(var(--orange-6)); }
details { margin-top: 15px; }
summary { cursor: pointer; }
@media (max-width: 590px) {
  .totals { grid-template-columns: 1fr 1fr; }
  .totals > div { padding: 8px; }
  .totals > div:last-child { grid-column: 1 / -1; display: flex; flex-wrap: wrap; align-items: baseline; gap: 2px 10px; }
  .totals b { font-size: 17px; }
  .toolbar .hint { order: 3; }
  .toolbar :deep(.arco-input-wrapper) { order: 4; width: 100%; }
  .row { grid-template-columns: 1fr auto; gap: 4px 10px; }
  .row > div:first-child { grid-column: 1 / -1; }
  .row small { display: inline; margin-left: 6px; }
}
</style>
