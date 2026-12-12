<script setup lang="ts">
/**
 * 关联组详情抽屉：成员、相同的强信号（脱敏）、同组买卖被剔除的成交、涉及成员的疑似关联、变化时间线。
 * 超管可把某个强信号判为公共信号（忽略后立即重算，可能拆组）。
 */
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import EmptyState from '@/components/EmptyState.vue'
import CopyText from '@/components/CopyText.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import { excludeSignal, getGroup, type GroupDetail, type GroupSignal } from '@/api/admin/accounts'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import { fourEyesText, toastErr } from '../admin2/helpers'
import { ACTION_LABEL, CAT_LABEL, ROLE_LABEL, catName, catText } from './labels'

const props = defineProps<{ visible: boolean; groupId: string | null }>()
const emit = defineEmits<{ (e: 'update:visible', v: boolean): void; (e: 'changed'): void }>()
const session = useAdminSessionStore()
const isSuper = computed(() => session.role === 'super')

const d = ref<GroupDetail | null>(null)
const loading = ref(false)
async function load() {
  if (!props.groupId) return
  loading.value = true
  try {
    d.value = await getGroup(props.groupId)
  } catch {
    d.value = null
  } finally {
    loading.value = false
  }
}
watch(
  () => [props.visible, props.groupId],
  () => {
    if (props.visible) load()
  },
  { immediate: true },
)

const nameOf = (id: string) => d.value?.members.find((m) => m.id === id)?.name || id
const t = (v: string | null | undefined) => (v ? formatTime(v, 'YYYY-MM-DD HH:mm') : '—')

const exTarget = ref<GroupSignal | null>(null)
const exOpen = ref(false)
function exclude(s: GroupSignal) {
  exTarget.value = s
  exOpen.value = true
}
async function doExclude(reason: string) {
  if (!exTarget.value || !props.groupId) return
  try {
    const r = await excludeSignal(props.groupId, { ref: exTarget.value.ref, reason })
    Message.success(`已忽略，重算后有 ${r.result.left} 处成员变动`)
  } catch (e) {
    toastErr(e)
    throw e
  }
  emit('changed')
  load()
}
</script>

<template>
  <a-drawer :mask-closable="false" :visible="visible" width="min(960px, 100vw)" :footer="false" unmount-on-close @cancel="emit('update:visible', false)">
    <template #title>关联账户组详情</template>
    <a-spin :loading="loading" style="width: 100%">
      <EmptyState v-if="!d && !loading" title="加载失败"><a-button @click="load">重试</a-button></EmptyState>
      <template v-if="d">
        <a-descriptions :column="4" size="small" bordered>
          <a-descriptions-item label="状态">{{ d.group.status === 'active' ? '有效' : '已解散' }}</a-descriptions-item>
          <a-descriptions-item label="账号">{{ d.group.user_count }} 个</a-descriptions-item>
          <a-descriptions-item label="员工">{{ d.group.staff_count }} 个</a-descriptions-item>
          <a-descriptions-item label="同组成交（已剔除）">{{ d.group.self_trades }} 笔</a-descriptions-item>
          <a-descriptions-item label="成组时间">{{ t(d.group.created_at) }}</a-descriptions-item>
          <a-descriptions-item label="最近变化">{{ t(d.group.updated_at) }}</a-descriptions-item>
          <a-descriptions-item label="相连原因" :span="2">{{ catText(d.group.categories) }}</a-descriptions-item>
        </a-descriptions>

        <h4 class="agd-h">成员</h4>
        <a-table row-key="id" :data="d.members" :pagination="false" size="small">
          <template #columns>
            <a-table-column title="成员">
              <template #cell="{ record }">
                <a-tag v-if="record.node === 'staff'" color="orangered" size="small">员工</a-tag>
                <a-tag v-else-if="record.is_seller" color="arcoblue" size="small">卖家</a-tag>
                {{ record.name || record.id }}
                <div class="agd-sub"><CopyText :text="record.id" /><span v-if="record.staff_role"> · {{ ROLE_LABEL[record.staff_role] || record.staff_role }}</span></div>
              </template>
            </a-table-column>
            <a-table-column title="并入原因">
              <template #cell="{ record }">{{ record.via.length ? catText(record.via) : '—' }}</template>
            </a-table-column>
            <a-table-column title="并入时间" :width="150">
              <template #cell="{ record }">{{ t(record.joined_at) }}</template>
            </a-table-column>
          </template>
        </a-table>

        <h4 class="agd-h">关联依据</h4>
        <a-table row-key="ref" :data="d.signals" :pagination="false" size="small">
          <template #columns>
            <a-table-column title="类别" :width="140">
              <template #cell="{ record }">{{ CAT_LABEL[record.category] || record.label }}</template>
            </a-table-column>
            <a-table-column title="提示" :width="200">
              <template #cell="{ record }">{{ record.hint || '—' }}</template>
            </a-table-column>
            <a-table-column title="持有成员">
              <template #cell="{ record }">{{ record.members.map(nameOf).join('、') }}</template>
            </a-table-column>
            <a-table-column v-if="isSuper" title="操作" :width="110">
              <template #cell="{ record }">
                <a-button v-if="record.category !== 'user' && record.category !== 'manual'" type="text" size="mini" status="warning" @click="exclude(record)">判为公共信号</a-button>
              </template>
            </a-table-column>
          </template>
          <template #empty><EmptyState title="暂无关联依据" compact /></template>
        </a-table>

        <h4 class="agd-h">同组买卖（视同自买，已从成交量、等级、可信报告里剔除）</h4>
        <a-table row-key="buyer_id" :data="d.self_trades" :pagination="false" size="small">
          <template #columns>
            <a-table-column title="卖家"><template #cell="{ record }">{{ record.seller_name || record.seller_id }}</template></a-table-column>
            <a-table-column title="买家"><template #cell="{ record }">{{ record.buyer_name || record.buyer_id }}</template></a-table-column>
            <a-table-column title="成交笔数" data-index="trades" :width="90" align="right" />
            <a-table-column title="Token 用量" data-index="tokens" :width="110" align="right" />
            <a-table-column title="已暂挂待复核" :width="110" align="right">
              <template #cell="{ record }">{{ record.held_entries }}</template>
            </a-table-column>
          </template>
          <template #empty><EmptyState title="组内账号之间暂无交易" compact /></template>
        </a-table>
        <p class="agd-sub">暂挂的成交在「风控事件 → 关联交易线索」发起确认（全额冲正退回买家）或排除（解除暂挂），{{ fourEyesText('财务发起、超管复核', '提交后核对确认即生效') }}。</p>

        <template v-if="d.suspects.length">
          <h4 class="agd-h">涉及成员的疑似关联</h4>
          <a-table row-key="id" :data="d.suspects" :pagination="false" size="small">
            <template #columns>
              <a-table-column title="账号"><template #cell="{ record }">{{ record.user_a_name || record.user_a }} — {{ record.user_b_name || record.user_b }}</template></a-table-column>
              <a-table-column title="得分" :width="80" align="right"><template #cell="{ record }">{{ record.score }}</template></a-table-column>
              <a-table-column title="信号"><template #cell="{ record }">{{ record.evidence.map((e: { signal: string; weight: number }) => `${catName(e.signal)} +${e.weight}`).join('，') }}</template></a-table-column>
              <a-table-column title="状态" :width="90"><template #cell="{ record }">{{ { pending: '待确认', confirmed: '已确认', dismissed: '已驳回' }[record.status as string] }}</template></a-table-column>
            </template>
          </a-table>
        </template>

        <h4 class="agd-h">变化记录</h4>
        <a-timeline>
          <a-timeline-item v-for="(e, i) in d.events" :key="i" :label="t(e.created_at)">
            {{ ACTION_LABEL[e.action] || e.action }}<span v-if="e.node_name || e.node_id">：{{ e.node_name || e.node_id }}</span>
            <span v-if="e.detail && Array.isArray(e.detail.via) && e.detail.via.length" class="agd-sub">（{{ catText(e.detail.via as string[]) }}）</span>
            <span v-if="e.detail && e.detail.reason && typeof e.detail.reason === 'string' && e.action !== 'left'" class="agd-sub">（{{ e.detail.reason }}）</span>
            <span class="agd-sub"> · {{ e.actor_type === 'staff' ? e.actor_name || '后台账号' : '系统' }}</span>
          </a-timeline-item>
        </a-timeline>
      </template>
    </a-spin>
    <ReasonModal v-model:visible="exOpen" title="判为公共信号" ok-text="确定忽略" label="理由" placeholder="理由（5～500 字，写进审计）" :min-length="5" :max-length="500" :submit="doExclude">
      <p>将「{{ exTarget?.label }} {{ exTarget?.hint || '' }}」判为公共信号（如网吧电脑、多人共用的对公账户）。排除后该信号不再作为关联依据，关联组可能拆分。</p>
    </ReasonModal>
  </a-drawer>
</template>

<style scoped>
.agd-h { margin: 18px 0 8px; font-size: 14px; }
.agd-sub { font-size: 12px; color: var(--st-text-3); font-weight: normal; }
</style>
