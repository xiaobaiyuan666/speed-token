<script setup lang="ts">
/** 「审计日志」页签（仅超管）：按操作人、动作（以 * 结尾按前缀）、对象、时间查询；展开看前后快照。顶部是防篡改校验。
 * 动作与对象显示中文名（utils/audit-action.ts、utils/auto-basis.ts），原始动作码放悬停；筛选参数不变。 */
import { onMounted, reactive, ref } from 'vue'
import EmptyState from '@/components/EmptyState.vue'
import { listAudit, type AuditLog } from '@/api/admin/users'
import AutoTag from '@/components/AutoTag.vue'
import CopyText from '@/components/CopyText.vue'
import AuditChainPanel from './AuditChainPanel.vue'
import { formatTime } from '@/utils/format'
import { ACTION_FILTER_OPTIONS, actionLabel } from '@/utils/audit-action'
import { objectTypeLabel } from '@/utils/auto-basis'
import AutoBasisView from '@/components/AutoBasisView.vue'
import { dateRangeQuery, prettyJson } from '../admin2/helpers'
import { usePaged } from '../admin2/usePaged'
import { showsFormatError, useAutoQuery, type AutoQuerySource } from '@/composables/auto-query'

const filters = reactive({ actor: '', actor_type: '' as '' | 'user' | 'staff' | 'system', action: '', object_type: '', object_id: '', range: [] as string[], auto: false })
const actorError = ref('')
const list = usePaged<AuditLog>((pq) =>
  listAudit({
    ...pq,
    actor: filters.actor.trim() || undefined,
    actor_type: filters.actor.trim() ? undefined : filters.actor_type || undefined,
    action: filters.action.trim() || undefined,
    object_type: filters.object_type.trim() || undefined,
    object_id: filters.object_id.trim() || undefined,
    auto: filters.auto ? 'true' : undefined,
    ...dateRangeQuery(filters.range),
  }),
)
/** 返回 false 表示操作人格式不合法、没查；防抖 / 下拉触发时不报错（输入可能还没打完），回车或失焦才显示 */
function search(src: AutoQuerySource = 'manual') {
  const a = filters.actor.trim()
  if (a && !/^(stf_|usr_)[0-9a-z]+$/i.test(a) && a !== 'system' && a !== '系统') {
    actorError.value = showsFormatError(src) ? '请输入后台账号、用户 ID 或「系统」' : ''
    return false
  }
  if (a === '系统') filters.actor = 'system'
  actorError.value = ''
  list.reload()
}
function reset() {
  Object.assign(filters, { actor: '', actor_type: '', action: '', object_type: '', object_id: '', range: [], auto: false })
  actorError.value = ''
  list.reload()
  filterQuery.sync()
}
const ACTOR_TYPE: Record<string, string> = { staff: '后台', user: '用户', system: '系统' }
const expanded = ref<string[]>([])

onMounted(() => list.reload())
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const filterQuery = useAutoQuery({ instant: () => [filters.actor_type, filters.action, filters.range, filters.auto], text: () => [filters.actor, filters.object_type, filters.object_id], run: (src) => search(src) })
</script>

<template>
  <div>
    <AuditChainPanel /><!-- 审计哈希链存证与区间校验 -->
    <a-form :model="filters" layout="inline" class="au-filter" @submit="filterQuery.flush()" @keydown.enter="filterQuery.flush()">
      <a-form-item label="操作人" :validate-status="actorError ? 'error' : undefined" :help="actorError || undefined">
        <a-input v-model="filters.actor" allow-clear placeholder="后台账号 / 用户 ID" style="width: 190px" @blur="filterQuery.blur()" />
      </a-form-item>
      <a-form-item label="类型">
        <a-select v-model="filters.actor_type" allow-clear placeholder="全部" style="width: 90px" :options="Object.entries(ACTOR_TYPE).map(([value, label]) => ({ value, label }))" />
      </a-form-item>
      <a-form-item label="动作"><a-select v-model="filters.action" allow-clear allow-search placeholder="全部" style="width: 180px" :options="ACTION_FILTER_OPTIONS" /></a-form-item>
      <a-form-item label="对象"><a-input v-model="filters.object_type" allow-clear placeholder="对象类型" style="width: 120px" /></a-form-item>
      <a-form-item><a-input v-model="filters.object_id" allow-clear placeholder="订单号 / 挂牌编号 / 编号" style="width: 190px" /></a-form-item>
      <a-form-item label="时间"><a-range-picker v-model="filters.range" value-format="YYYY-MM-DD" style="width: 240px" /></a-form-item>
      <a-form-item><a-checkbox v-model="filters.auto">只看系统自动</a-checkbox></a-form-item>
      <a-form-item>
        <a-space>
          <a-button @click="reset">重置</a-button>
        </a-space>
      </a-form-item>
    </a-form>
    <a-table size="small"
      v-model:expanded-keys="expanded"
      row-key="id"
      :data="list.items.value"
      :loading="list.loading.value"
      :pagination="list.pager"
      :expandable="{ width: 40 }"
      :scroll="{ x: 1100 }"
      @page-change="list.onPageChange"
      @page-size-change="list.onPageSizeChange"
    >
      <template #columns>
        <a-table-column title="时间" :width="170"><template #cell="{ record }">{{ formatTime(record.created_at) }}</template></a-table-column>
        <a-table-column title="操作人" :width="190">
          <template #cell="{ record }">
            <div>{{ record.actor_name || ACTOR_TYPE[record.actor_type] || record.actor_type }}
              <AutoTag v-if="record.auto_rule" :label="record.auto_rule_label" :rule="record.auto_rule" :basis="record.auto_basis" />
            </div>
          </template>
        </a-table-column>
        <a-table-column title="动作" :width="220"><template #cell="{ record }"><a-tooltip :content="record.action"><span>{{ actionLabel(record.action) }}</span></a-tooltip></template></a-table-column>
        <a-table-column title="对象" :width="230">
          <template #cell="{ record }">
            <div class="au-sub">{{ objectTypeLabel(record.object_type) }}</div>
            <CopyText v-if="record.object_id" :text="record.object_id" />
          </template>
        </a-table-column>
        <a-table-column title="原因 / 意见"><template #cell="{ record }">{{ record.reason || '—' }}</template></a-table-column>
        <a-table-column title="IP" :width="130"><template #cell="{ record }"><span class="au-sub">{{ record.ip || '—' }}</span></template></a-table-column>
      </template>
      <template #expand-row="{ record }">
        <div class="au-expand">
          <div>
            <div class="au-sub">变更前</div>
            <pre class="au-json">{{ prettyJson(record.before) }}</pre>
          </div>
          <div>
            <div class="au-sub">变更后</div>
            <pre class="au-json">{{ prettyJson(record.after) }}</pre>
          </div>
          <div v-if="record.auto_rule">
            <AutoBasisView :basis="record.auto_basis" :title="`系统规则：${record.auto_rule_label || '系统自动处理'} · 处理依据`" />
          </div>
          <div class="au-sub">请求 ID {{ record.request_id || '—' }} · {{ record.user_agent || '' }}</div>
        </div>
      </template>
      <template #empty>
        <EmptyState v-if="list.error.value" title="加载失败"><a-button @click="list.load()">重试</a-button></EmptyState>
        <EmptyState v-else title="没有符合条件的审计日志" compact />
      </template>
    </a-table>
  </div>
</template>

<style scoped>
.au-filter { margin-bottom: 12px; row-gap: 8px; }
.au-sub { font-size: 12px; color: var(--st-text-3); }
.au-mono { font-size: 12px; word-break: break-all; }
.au-expand { display: grid; grid-template-columns: 1fr 1fr; gap: 12px; }
.au-expand > :last-child { grid-column: 1 / -1; }
.au-json { margin: 4px 0 0; background: var(--st-bg-page); border: 1px solid var(--st-table-line); border-radius: 4px; padding: 8px; font-size: 12px; font-family: var(--st-mono); white-space: pre-wrap; word-break: break-all; max-height: 240px; overflow: auto; }
</style>
