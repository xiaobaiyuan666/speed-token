<script setup lang="ts">
/**
 * 系统预检 / 核对清单（采购单审批、供应商入驻审核）：每项绿 / 黄 / 红 + 数据来源。
 * 只是给人看的结论，不改审批链：全绿时页面给「按预检通过」等主按钮，仍由当前员工自己点，复核 / 审批接口照旧校验职责分离与回避。
 */
import type { Checklist } from '@/api/admin/procurement'
import { formatTime } from '@/utils/format'

defineProps<{ list: Checklist | null; title?: string; loading?: boolean }>()
const ICON: Record<string, string> = { pass: '✓', warn: '!', fail: '✕', info: 'i' }
</script>

<template>
  <div class="cl">
    <div class="cl-head">
      <b>{{ title ?? '系统预检' }}</b>
      <template v-if="list">
        <a-tag size="small" :class="['st-tag', list.all_pass ? 'st-tag--green' : 'st-tag--orange']">{{ list.all_pass ? '全部通过' : '存在待确认项' }}</a-tag>
        <span class="cl-s">核对时间 {{ formatTime(list.checked_at, 'MM-DD HH:mm') }}</span>
      </template>
      <span v-else-if="loading" class="cl-s">核对中…</span>
      <slot name="extra" />
    </div>
    <div v-for="it in list?.items ?? []" :key="it.key" :class="['cl-row', `cl-${it.status}`]">
      <span class="cl-icon">{{ ICON[it.status] }}</span>
      <span class="cl-label">{{ it.label }}</span>
      <a-tooltip :content="it.source ? `数据来源：${it.source}` : undefined" :disabled="!it.source"><span class="cl-detail">{{ it.detail }}</span></a-tooltip>
    </div>
  </div>
</template>

<style scoped>
.cl { border: 1px solid var(--st-border); border-radius: 6px; padding: 10px 12px; margin-bottom: 12px; }
.cl-head { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; margin-bottom: 6px; }
.cl-row { display: flex; gap: 8px; align-items: baseline; font-size: 13px; padding: 3px 0; }
.cl-icon { width: 16px; text-align: center; font-weight: 700; flex: none; }
.cl-label { width: 96px; flex: none; color: var(--st-text-2); }
.cl-detail { flex: 1; min-width: 0; word-break: break-all; }
.cl-pass .cl-icon { color: var(--st-success); }
.cl-warn .cl-icon { color: var(--st-warning); }
.cl-fail .cl-icon { color: var(--st-danger); }
.cl-info .cl-icon { color: var(--st-text-3); }
.cl-s { font-size: 12px; color: var(--st-text-3); margin-left: 4px; }
@media (max-width: 600px) {
  .cl-row { flex-wrap: wrap; }
  .cl-label { width: auto; }
}
</style>
