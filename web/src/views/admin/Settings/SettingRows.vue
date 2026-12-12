<script setup lang="ts">
/**
 * 业务规则页（RulesPanel.vue）的一组设置项表格：常用区与各分组共用。
 * 每行三列：中文名 + 标记，下面一行业务说明；当前值（改过时下面显示默认值，悬停看最近修改）；修改。
 * 设置键与原始值只在开发环境的「高级信息」悬停里显示。
 * 单管理员模式：不显示「需复核」「自动化」标签（保存即生效，规则一律内置）；有未处理的修改时「修改」不变灰，
 * 提示「本次修改将取代未处理的修改」（后端把遗留的待复核单记为被取代）。多人模式照旧：显示标签，有待复核的修改时不能再次修改。
 */
import type { SystemSetting } from '@/api/admin/users'
import { formatTime } from '@/utils/format'
import { showSetting } from '@/utils/settings-format'
import { useAdminSessionStore } from '@/stores/admin-session'

const isDev = import.meta.env.DEV
/** focusKey：地址栏 ?key= 直达的设置项，该行高亮 */
const props = defineProps<{ rows: SystemSetting[]; descOf: (s: SystemSetting) => string; isChanged: (s: SystemSetting) => boolean; focusKey?: string }>()
const rowClass = (r: SystemSetting) => (props.focusKey && r.key === props.focusKey ? 'sr-row--focus' : '')
const emit = defineEmits<{ edit: [SystemSetting] }>()
const session = useAdminSessionStore()
</script>

<template>
  <a-table row-key="key" :data="rows" :pagination="false" size="small" :scroll="{ x: 640 }" class="sr-table" :row-class="(r: any) => rowClass(r)">
    <template #columns>
      <a-table-column title="设置项">
        <template #cell="{ record }">
          <div class="sr-head">
            <span class="sr-label">{{ record.label }}</span>
            <template v-if="!session.singleAdmin">
              <a-tag v-if="record.automation" size="small" class="st-tag st-tag--blue">自动化</a-tag>
              <a-tag v-if="record.requires_review" size="small" class="st-tag st-tag--orange">需复核</a-tag>
            </template>
            <a-tag v-if="record.read_only" size="small" class="st-tag st-tag--gray">只读</a-tag>
          </div>
          <div class="sr-desc">
            {{ descOf(record) || '—' }}
            <a-popover v-if="isDev" position="top" trigger="hover">
              <a-link class="sr-adv">高级信息</a-link>
              <template #content>
                <div class="sr-pop">
                  <div>设置键：<span class="st-num">{{ record.key }}</span></div>
                  <div>原始值：<span class="st-num">{{ JSON.stringify(record.value) }}</span></div>
                </div>
              </template>
            </a-popover>
          </div>
        </template>
      </a-table-column>
      <a-table-column title="当前值" :width="190">
        <template #cell="{ record }">
          <a-tooltip :content="`最近修改 ${formatTime(record.updated_at)}${record.updated_by ? ' · ' + record.updated_by : ''}`" mini>
            <strong :class="{ 'sr-changed': isChanged(record) }" class="st-num sr-val">{{ showSetting(record) }}</strong>
          </a-tooltip>
          <div v-if="isChanged(record)" class="sr-sub">默认 <span class="st-num">{{ showSetting(record, record.default_value) }}</span></div>
          <template v-if="record.pending_change">
            <div v-if="session.singleAdmin" class="sr-warn">未处理的修改 → {{ showSetting(record, record.pending_change.new_value) }}；本次修改将取代未处理的修改</div>
            <div v-else class="sr-warn">待复核 → {{ showSetting(record, record.pending_change.new_value) }}</div>
          </template>
        </template>
      </a-table-column>
      <a-table-column title="" :width="76" align="right">
        <template #cell="{ record }">
          <a-button type="text" size="small" :disabled="record.read_only || (!!record.pending_change && !session.singleAdmin)" @click="emit('edit', record)">修改</a-button>
        </template>
      </a-table-column>
    </template>
  </a-table>
</template>

<style scoped>
.sr-table :deep(.arco-table-td) { vertical-align: top; padding-top: 10px; padding-bottom: 10px; }
.sr-head { display: flex; align-items: center; flex-wrap: wrap; gap: 6px; margin-bottom: 2px; }
.sr-label { font-weight: 600; }
.sr-desc { font-size: 12px; color: var(--st-text-3); line-height: 1.6; max-width: 760px; }
.sr-adv { font-size: 12px; margin-left: 6px; }
.sr-pop { max-width: 420px; font-size: 12px; line-height: 1.7; word-break: break-all; }
.sr-val { font-size: 14px; }
.sr-sub { font-size: 12px; color: var(--st-text-3); margin-top: 2px; }
.sr-warn { font-size: 12px; color: var(--st-warning); margin-top: 2px; }
.sr-changed { color: var(--st-primary-active); }
.sr-table :deep(.sr-row--focus .arco-table-td) { background: var(--st-primary-light); }
</style>
