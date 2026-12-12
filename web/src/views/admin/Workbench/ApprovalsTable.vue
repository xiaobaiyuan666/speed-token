<script setup lang="ts">
/**
 * 工作台「待审批」表格：单管理员模式并在「全部待处理」下面、多人模式在「我的审批」页签，两处共用这一个组件。
 * 「发起人」列的取值：发起这单的员工姓名，或「系统」（系统起草的单子）。单管理员模式下只有自己和系统两种，不显示这一列
 * （确认通过的弹窗里仍写发起人）。
 */
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import type { ApprovalRow } from '@/api/admin/workbench'
import { waitText } from '@/utils/todo-view'

withDefaults(defineProps<{ data: ApprovalRow[]; loading?: boolean; busy?: Record<string, boolean>; showInitiator?: boolean }>(), {
  loading: false,
  busy: () => ({}),
  showInitiator: true,
})
const emit = defineEmits<{ approve: [r: ApprovalRow]; reject: [r: ApprovalRow]; open: [target: string] }>()
</script>

<template>
  <a-table row-key="id" :data="data" :loading="loading" :pagination="{ pageSize: 20 }" size="small" :scroll="{ x: showInitiator ? 980 : 870 }">
    <template #columns>
      <a-table-column title="类型" :width="140">
        <template #cell="{ record: r }">{{ r.title }}</template>
      </a-table-column>
      <a-table-column title="说明" :width="280">
        <template #cell="{ record: r }"><a-tooltip :content="r.id"><span class="wbt__ellipsis">{{ r.ref || r.title }}</span></a-tooltip><div v-if="r.subject" class="wbt__muted">{{ r.subject }}</div><div v-if="r.detail" class="wbt__muted">{{ r.detail }}</div><div v-if="r.warn" class="wbt__warn">{{ r.warn }}</div></template>
      </a-table-column>
      <a-table-column title="金额" :width="120" align="right">
        <template #cell="{ record: r }"><Money v-if="r.amount_micros !== undefined" :value="r.amount_micros" /><span v-else class="wbt__muted">—</span></template>
      </a-table-column>
      <a-table-column v-if="showInitiator" title="发起人" :width="110">
        <template #cell="{ record: r }">{{ r.initiator || '系统' }}</template>
      </a-table-column>
      <a-table-column title="等待时长" :width="110">
        <template #cell="{ record: r }">
          <span :class="{ wbt__warn: r.overdue }">{{ waitText(r.since) }}{{ r.overdue ? ' · 超期' : '' }}</span>
        </template>
      </a-table-column>
      <a-table-column title="操作" :width="180">
        <template #cell="{ record: r }">
          <a-space :size="4">
            <template v-if="r.quick">
              <a-button size="mini" type="primary" :loading="busy[r.id]" @click="emit('approve', r)">通过</a-button>
              <a-button size="mini" status="danger" @click="emit('reject', r)">驳回</a-button>
            </template>
            <a-button size="mini" @click="emit('open', r.target)">打开</a-button>
          </a-space>
        </template>
      </a-table-column>
    </template>
    <template #empty><EmptyState compact title="暂无待审批事项" /></template>
  </a-table>
</template>

<style scoped>
.wbt__muted { color: var(--st-text-3); font-size: 12px; }
.wbt__warn { font-size: 12px; color: var(--st-danger, #f53f3f); }
.wbt__ellipsis { display: inline-block; max-width: 200px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; vertical-align: bottom; }
</style>
