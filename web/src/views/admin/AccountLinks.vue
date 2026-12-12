<script setup lang="ts">
/**
 * 关联账户。运营、财务、超管；「员工绑定」「立即重建」「判为公共信号 / 取消忽略」只限超管。
 * 页签：关联组（强信号自动并组）、疑似关联（弱信号得分达到阈值，人工确认 / 驳回）、员工绑定（采购发起人关联拦截用）、忽略的信号。
 * 「观察（无成交）」可勾选批量驳回（有成交的那条会失败，要逐条确认）；账号筛选用用户选择器，写进地址栏。
 */
import TabCount from '@/components/TabCount.vue'
import { computed, onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import {
  batchDismissSuspects,
  confirmSuspect,
  dismissSuspect,
  revokeSuspect,
  getGroupSummary,
  listExclusions,
  listGroups,
  listStaffIdentities,
  listSuspects,
  putStaffIdentity,
  rebuildGroups,
  restoreSignal,
  type Exclusion,
  type GroupRow,
  type GroupSummary,
  type StaffIdentity,
  type Suspect,
} from '@/api/admin/accounts'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatMoney, formatTime } from '@/utils/format'
import { toastErr } from './admin2/helpers'
import { usePaged } from './admin2/usePaged'
import GroupDrawer from './AccountLinks/GroupDrawer.vue'
import AutoTag from '@/components/AutoTag.vue'
import UserPicker from '@/components/UserPicker.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import BatchBar from '@/components/BatchBar.vue'
import BatchModal from '@/components/BatchModal.vue'
import { BATCH_MAX } from '@/api/admin/batch'
import { queryStr } from '@/utils/route-query'
import { useRoute } from 'vue-router'
import { CAT_LABEL, ROLE_LABEL, SUSPECT_STATUS, catName, catText } from './AccountLinks/labels'
import { useRowClick } from '@/composables/row-click'
import { useAutoQuery } from '@/composables/auto-query'

const session = useAdminSessionStore()
const isSuper = computed(() => session.role === 'super')
const route = useRoute()
// 待办直达：?tab=suspects&queue=confirm
const tab = ref(['groups', 'suspects', 'staff', 'exclusions'].includes(route.query.tab as string) ? (route.query.tab as string) : 'groups')
const t = (v: string | null | undefined) => (v ? formatTime(v, 'MM-DD HH:mm') : '—')

// ---- 概况 ----
const summary = ref<GroupSummary | null>(null)
const summaryErr = ref(false)
async function loadSummary() {
  try {
    summary.value = await getGroupSummary({ silent: true })
    summaryErr.value = false
  } catch {
    summary.value = null
    summaryErr.value = true
  }
}
const rebuilding = ref(false)
async function rebuild() {
  rebuilding.value = true
  try {
    const r = await rebuildGroups()
    Message.success(`已重建：${r.groups} 个组，新成组 ${r.formed}，并入 ${r.joined}，移出 ${r.left}，新疑似 ${r.suspects}`)
    groups.reload()
    suspects.reload()
    loadSummary()
  } catch (e) {
    toastErr(e)
  } finally {
    rebuilding.value = false
  }
}

// ---- 关联组 ----
const gf = reactive({ status: 'active' as 'active' | 'dissolved' | 'all', user: queryStr(route.query.group_user), phone: '', staff: false, seller: false })
const groups = usePaged<GroupRow>((pq) =>
  listGroups({
    ...pq,
    status: gf.status,
    user_id: gf.user.trim() || undefined,
    phone: gf.phone.trim() || undefined,
    has_staff: gf.staff ? 'true' : undefined,
    has_seller: gf.seller ? 'true' : undefined,
  }),
)
const drawer = ref(false)
const current = ref<string | null>(null)
function openGroup(id: string) {
  current.value = id
  drawer.value = true
}

// ---- 疑似关联 ----
// 待确认分「需确认」（有成交，进待办，按分数和涉及金额排序）与「观察」（无成交，不进待办，仍参与自动退款与关联回避的拦截）
const sf = reactive<{ status: string; user: string; queue: '' | 'confirm' | 'watch' }>({
  status: 'pending',
  user: queryStr(route.query.user_id),
  queue: route.query.queue === 'confirm' || route.query.queue === 'watch' ? route.query.queue : 'confirm',
})
const suspects = usePaged<Suspect>((pq) =>
  listSuspects({ ...pq, status: sf.status, user_id: sf.user.trim() || undefined, queue: sf.status === 'pending' && sf.queue ? sf.queue : undefined }),
)
// 观察（无成交）批量驳回
const sSel = ref<string[]>([])
const sBatch = ref(false)
const canBatchDismiss = computed(() => sf.status === 'pending' && sf.queue === 'watch')
const sNames = computed(() => Object.fromEntries(suspects.items.value.map((x) => [x.id, `${x.user_a_name || x.user_a} / ${x.user_b_name || x.user_b}`])))
const doBatchDismiss = (note: string) => batchDismissSuspects({ ids: sSel.value, note })
function onBatchDismissed() {
  sSel.value = []
  suspects.load()
  loadSummary()
}
type DecideMode = 'confirm' | 'dismiss' | 'revoke'
const DECIDE_TITLE: Record<DecideMode, string> = { confirm: '确认疑似关联', dismiss: '驳回疑似关联', revoke: '撤销确认' }
const decide = reactive({ visible: false, mode: 'confirm' as DecideMode, row: null as Suspect | null })
function openDecide(row: Suspect, mode: DecideMode) {
  Object.assign(decide, { visible: true, mode, row })
}
async function doDecide(note: string) {
  if (!decide.row) return
  try {
    const fn = { confirm: confirmSuspect, dismiss: dismissSuspect, revoke: revokeSuspect }[decide.mode]
    await fn(decide.row.id, note)
  } catch (e) {
    toastErr(e)
    throw e
  }
  Message.success({ confirm: '已确认，两个账号已并为同一组', dismiss: '已驳回', revoke: '已撤销确认，关联组已重算' }[decide.mode])
  suspects.load()
  groups.load()
  loadSummary()
}

// ---- 员工绑定（超管） ----
const staff = ref<StaffIdentity[]>([])
const staffLoading = ref(false)
const staffErr = ref(false)
async function loadStaff() {
  if (!isSuper.value) return
  staffLoading.value = true
  try {
    staff.value = (await listStaffIdentities({ silent: true })).items
    staffErr.value = false
  } catch {
    staff.value = []
    staffErr.value = true
  } finally {
    staffLoading.value = false
  }
}
const bind = reactive({ visible: false, row: null as StaffIdentity | null, phone: '', idNo: '', linked: '', clearPhone: false, clearId: false, reason: '', busy: false })
function openBind(row: StaffIdentity) {
  Object.assign(bind, { visible: true, row, phone: '', idNo: '', linked: row.linked_user_id || '', clearPhone: false, clearId: false, reason: '', busy: false })
}
async function doBind() {
  if (!bind.row) return false
  if (bind.reason.trim().length < 2) {
    Message.warning('请写明原因')
    return false
  }
  const body: { phone?: string; id_no?: string; linked_user_id?: string; reason: string } = { reason: bind.reason.trim() }
  if (bind.clearPhone) body.phone = ''
  else if (bind.phone.trim()) body.phone = bind.phone.trim()
  if (bind.clearId) body.id_no = ''
  else if (bind.idNo.trim()) body.id_no = bind.idNo.trim()
  if (bind.linked.trim() !== (bind.row.linked_user_id || '')) body.linked_user_id = bind.linked.trim()
  bind.busy = true
  try {
    await putStaffIdentity(bind.row.staff_id, body)
    Message.success('已保存，关联组已重算')
    loadStaff()
    groups.load()
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    bind.busy = false
  }
}

// ---- 忽略的信号 ----
const exclusions = ref<Exclusion[]>([])
const exclLoading = ref(false)
const exclErr = ref(false)
async function loadExclusions() {
  exclLoading.value = true
  try {
    exclusions.value = (await listExclusions({ silent: true })).items
    exclErr.value = false
  } catch {
    exclusions.value = []
    exclErr.value = true
  } finally {
    exclLoading.value = false
  }
}
const restore = reactive({ visible: false, row: null as Exclusion | null })
async function doRestore(reason: string) {
  if (!restore.row) return
  try {
    await restoreSignal(restore.row.ref, { reason })
  } catch (e) {
    toastErr(e)
    throw e
  }
  Message.success('已取消忽略，已全量重算')
  loadExclusions()
  groups.load()
  loadSummary()
}

function onTab(k: string | number) {
  tab.value = String(k)
  if (k === 'staff') loadStaff()
  if (k === 'exclusions') loadExclusions()
}

onMounted(() => {
  loadSummary()
  groups.reload()
  suspects.reload()
})
/** 整行点开详情 */
const rowClick = useRowClick((r: any) => openGroup(r.id))
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const groupsQuery = useAutoQuery({ instant: () => [gf.status, gf.user, gf.seller, gf.staff], text: () => [gf.phone], run: () => groups.reload() })
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const suspectsQuery = useAutoQuery({ instant: () => [sf.status, sf.queue, sf.user], run: () => suspects.reload() })
</script>

<template>
  <div class="st-page">
    <PageHeader description="识别同一自然人或企业注册的多个账号并归为关联账户组。">
      <template #help>
        <div>强关联依据相同即归为同一组，弱关联依据按得分列为疑似关联，经人工确认后归组；同组账号之间的交易视同自买。</div>
        <div v-if="summary" class="acl-help-rules">
          强关联依据：{{ summary.rules.strong.map(catName).join('、') }}。弱关联依据：<template v-for="(w, k, i) in summary.rules.weak" :key="k">{{ i ? '、' : '' }}{{ catName(String(k)) }} {{ w }} 分</template>，达到 {{ summary.rules.suspect_threshold }} 分列为疑似关联；同一弱关联依据被超过 {{ summary.rules.public_signal_max }} 个账号共用时视为公共信号，不计分。
        </div>
      </template>
    </PageHeader>

    <a-alert v-if="summaryErr" type="error" class="acl-alert">
      概况加载失败，下面的数字可能不准。
      <template #action><a-button size="mini" @click="loadSummary">重试</a-button></template>
    </a-alert>

    <div class="acl-cards">
      <div class="st-card acl-card">
        <div class="acl-card__label">有效关联组</div>
        <div class="acl-card__v">{{ summary?.groups ?? '—' }}</div>
        <div class="acl-card__foot">{{ summary ? `${summary.users} 个账号 · ${summary.staff} 个员工` : '' }}</div>
      </div>
      <div class="st-card acl-card">
        <div class="acl-card__label">疑似关联待确认（有交易）</div>
        <div class="acl-card__v" :class="{ 'is-warn': (summary?.suspects_to_confirm ?? 0) > 0 }">{{ summary?.suspects_to_confirm ?? summary?.pending_suspects ?? '—' }}</div>
        <a-link class="acl-card__foot" @click="tab = 'suspects'">处理<template v-if="summary?.suspects_watching"> · 观察中 {{ summary.suspects_watching }}</template></a-link>
      </div>
      <div class="st-card acl-card">
        <div class="acl-card__label">近 30 天同组成交（已剔除）</div>
        <div class="acl-card__v">{{ summary?.self_trades_30d ?? '—' }}</div>
        <div class="acl-card__foot">含员工的组 {{ summary?.groups_with_staff ?? '—' }} 个</div>
      </div>
      <div class="st-card acl-card">
        <div class="acl-card__label">最近更新时间</div>
        <div class="acl-card__v acl-card__v--sm">{{ summary?.watermark ? formatTime(summary.watermark) : summary?.last_full_at ? formatTime(summary.last_full_at) : '暂无' }}</div>
        <div class="acl-card__foot">
          <a-button v-if="isSuper" size="mini" :loading="rebuilding" class="acl-card__btn" @click="rebuild">立即重建</a-button>
        </div>
      </div>
    </div>


    <div class="st-card">
      <a-tabs :active-key="tab" @change="onTab">
        <a-tab-pane key="groups" title="关联组">
          <a-form :model="gf" layout="inline" class="acl-filter" @submit="groupsQuery.flush()" @keydown.enter="groupsQuery.flush()">
            <a-form-item label="状态">
              <a-select v-model="gf.status" style="width: 100px" :options="[{ value: 'active', label: '有效' }, { value: 'dissolved', label: '已解散' }, { value: 'all', label: '全部' }]" />
            </a-form-item>
            <a-form-item label="账号"><UserPicker v-model="gf.user" query-key="group_user" width="200px" /></a-form-item>
            <a-form-item label="手机号"><a-input v-model="gf.phone" allow-clear placeholder="完整手机号" style="width: 140px" /></a-form-item>
            <a-form-item><a-checkbox v-model="gf.seller">含卖家</a-checkbox></a-form-item>
            <a-form-item><a-checkbox v-model="gf.staff">含员工</a-checkbox></a-form-item>
          </a-form>
          <a-table :row-class="rowClick.rowClass" @row-click="rowClick.onRowClick" size="small" row-key="id" :data="groups.items.value" :loading="groups.loading.value" :pagination="groups.pager" :scroll="{ x: 1000 }"
            @page-change="groups.onPageChange" @page-size-change="groups.onPageSizeChange">
            <template #columns>
              <a-table-column title="组" :width="170">
                <template #cell="{ record }">
                  <a-link @click="openGroup(record.id)">查看</a-link>
                  <div v-if="record.status === 'dissolved'" class="acl-sub">已解散 {{ t(record.dissolved_at) }}</div>
                </template>
              </a-table-column>
              <a-table-column title="成员">
                <template #cell="{ record }">
                  {{ record.member_names.join('、') }}<span v-if="record.user_count + record.staff_count > record.member_names.length"> 等</span>
                  <div class="acl-sub">{{ record.user_count }} 个账号<span v-if="record.seller_count"> · 其中卖家 {{ record.seller_count }}</span><span v-if="record.staff_count" class="acl-warn"> · 员工 {{ record.staff_count }}</span></div>
                </template>
              </a-table-column>
              <a-table-column title="相连原因" :width="220">
                <template #cell="{ record }">{{ catText(record.categories) }}</template>
              </a-table-column>
              <a-table-column title="同组成交" :width="90" align="right">
                <template #cell="{ record }"><span :class="{ 'acl-warn': record.self_trades > 0 }">{{ record.self_trades }}</span></template>
              </a-table-column>
              <a-table-column title="最近变化" :width="110"><template #cell="{ record }">{{ t(record.updated_at) }}</template></a-table-column>
              <a-table-column title="操作" :width="70" fixed="right">
                <template #cell="{ record }"><a-button type="text" size="small" @click="openGroup(record.id)">详情</a-button></template>
              </a-table-column>
            </template>
            <template #empty>
              <EmptyState v-if="groups.error.value" title="加载失败"><a-button @click="groups.load()">重试</a-button></EmptyState>
              <EmptyState v-else title="没有关联组" compact />
            </template>
          </a-table>
        </a-tab-pane>

        <a-tab-pane key="suspects">
          <template #title>疑似关联 <TabCount :count="summary?.suspects_to_confirm" /></template>
          <a-form :model="sf" layout="inline" class="acl-filter" @submit="suspectsQuery.flush()" @keydown.enter="suspectsQuery.flush()">
            <a-form-item label="状态">
              <a-select v-model="sf.status" style="width: 110px" :options="[{ value: 'pending', label: '待确认' }, { value: 'confirmed', label: '已确认' }, { value: 'dismissed', label: '已驳回' }, { value: 'expired', label: '已失效' }, { value: 'all', label: '全部' }]" />
            </a-form-item>
            <a-form-item v-if="sf.status === 'pending'" label="分流">
              <a-radio-group v-model="sf.queue" type="button" @change="sSel = []">
                <a-radio value="confirm">需确认（有成交）</a-radio>
                <a-radio value="watch">观察（无成交）</a-radio>
                <a-radio value="">全部</a-radio>
              </a-radio-group>
            </a-form-item>
            <a-form-item label="账号"><UserPicker v-model="sf.user" query-key="user_id" width="200px" /></a-form-item>
          </a-form>
          <BatchBar v-if="canBatchDismiss" :count="sSel.length" hint="只驳回两个账号之间没有成交的" @clear="sSel = []">
            <a-button size="small" type="primary" :disabled="sSel.length > BATCH_MAX" @click="sBatch = true">批量驳回</a-button>
          </BatchBar>
          <a-table size="small" v-model:selected-keys="sSel" row-key="id" :data="suspects.items.value" :loading="suspects.loading.value" :pagination="suspects.pager" :scroll="{ x: 1000 }"
            :row-selection="canBatchDismiss ? { type: 'checkbox', showCheckedAll: true } : undefined"
            @page-change="suspects.onPageChange" @page-size-change="suspects.onPageSizeChange">
            <template #columns>
              <a-table-column title="账号 A"><template #cell="{ record }">{{ record.user_a_name || record.user_a }}<div class="acl-sub">{{ record.user_a }}</div></template></a-table-column>
              <a-table-column title="账号 B"><template #cell="{ record }">{{ record.user_b_name || record.user_b }}<div class="acl-sub">{{ record.user_b }}</div></template></a-table-column>
              <a-table-column title="得分" :width="90" align="right">
                <template #cell="{ record }"><b>{{ record.score }}</b><span class="acl-sub"> / {{ record.threshold }}</span></template>
              </a-table-column>
              <a-table-column title="信号" :width="240">
                <template #cell="{ record }">
                  <a-tag v-for="e in record.evidence" :key="e.signal" size="small" class="acl-tag" :title="e.detail || ''">{{ catName(e.signal) }} +{{ e.weight }}</a-tag>
                  <div v-if="record.has_trades" class="acl-warn">两者之间有成交<template v-if="record.trade_amount_micros"> {{ formatMoney(record.trade_amount_micros) }}</template></div>
                  <div v-if="record.same_group" class="acl-sub">两个账号已在同一组</div>
                </template>
              </a-table-column>
              <a-table-column title="状态" :width="150">
                <template #cell="{ record }">
                  {{ SUSPECT_STATUS[record.status] }}
                  <AutoTag v-if="record.watch" text="观察中" label="无交易记录的疑似关联进入观察" />
                  <div v-if="record.decided_at" class="acl-sub">{{ record.decided_by_name }} · {{ t(record.decided_at) }}</div>
                  <div v-if="record.decision_note" class="acl-sub">{{ record.decision_note }}</div>
                </template>
              </a-table-column>
              <a-table-column title="发现时间" :width="110"><template #cell="{ record }">{{ t(record.detected_at) }}</template></a-table-column>
              <a-table-column title="操作" :width="130" fixed="right">
                <template #cell="{ record }">
                  <template v-if="record.status === 'pending'">
                    <a-button type="text" size="small" status="danger" @click="openDecide(record, 'confirm')">确认</a-button>
                    <a-button type="text" size="small" @click="openDecide(record, 'dismiss')">驳回</a-button>
                  </template>
                  <a-button v-else-if="record.status === 'confirmed' && isSuper" type="text" size="small" @click="openDecide(record, 'revoke')">撤销确认</a-button>
                </template>
              </a-table-column>
            </template>
            <template #empty>
              <EmptyState v-if="suspects.error.value" title="加载失败"><a-button @click="suspects.load()">重试</a-button></EmptyState>
              <EmptyState v-else title="没有疑似关联" compact />
            </template>
          </a-table>
          <p class="acl-sub">确认后两个账号将合并为同一关联组，组内交易视同自买；无交易记录的疑似关联进入观察。<template v-if="!session.singleAdmin">涉及本人绑定账号或本人所在关联组的，须回避。</template></p>
        </a-tab-pane>

        <a-tab-pane v-if="isSuper" key="staff" title="员工绑定">
          <p class="acl-sub">绑定员工个人信息，用于采购关联回避检查。</p>
          <a-table row-key="staff_id" :data="staff" :loading="staffLoading" :pagination="false" size="small">
            <template #empty>
              <EmptyState v-if="staffErr" title="加载失败"><a-button @click="loadStaff">重试</a-button></EmptyState>
              <EmptyState v-else title="没有后台账号" compact />
            </template>
            <template #columns>
              <a-table-column title="后台账号"><template #cell="{ record }">{{ record.display_name || record.username }}<div class="acl-sub">{{ record.username }} · {{ ROLE_LABEL[record.role] || record.role }}<span v-if="record.status !== 'active'"> · 已禁用</span></div></template></a-table-column>
              <a-table-column title="手机号" :width="110"><template #cell="{ record }">{{ record.phone_tail ? '尾号 ' + record.phone_tail : '—' }}</template></a-table-column>
              <a-table-column title="身份证号" :width="110"><template #cell="{ record }">{{ record.id_no_tail ? '尾号 ' + record.id_no_tail : '—' }}</template></a-table-column>
              <a-table-column title="本人平台账号"><template #cell="{ record }">{{ record.linked_user_name || record.linked_user_id || '—' }}</template></a-table-column>
              <a-table-column title="所在关联组" :width="170">
                <template #cell="{ record }"><a-link v-if="record.group_id" @click="openGroup(record.group_id)">查看</a-link><span v-else class="acl-sub">无</span></template>
              </a-table-column>
              <a-table-column title="更新" :width="140"><template #cell="{ record }">{{ record.updated_by_name || '—' }}<div class="acl-sub">{{ t(record.updated_at) }}</div></template></a-table-column>
              <a-table-column title="操作" :width="70"><template #cell="{ record }"><a-button type="text" size="small" @click="openBind(record)">编辑</a-button></template></a-table-column>
            </template>
          </a-table>
        </a-tab-pane>

        <a-tab-pane key="exclusions" title="忽略的信号">
          <a-table row-key="ref" :data="exclusions" :loading="exclLoading" :pagination="false" size="small">
            <template #columns>
              <a-table-column title="类别" :width="150"><template #cell="{ record }">{{ CAT_LABEL[record.category] || record.label }}</template></a-table-column>
              <a-table-column title="信号标识" data-index="ref" :width="140" />
              <a-table-column title="理由" data-index="reason" />
              <a-table-column title="操作人" :width="160"><template #cell="{ record }">{{ record.created_by_name || '—' }}<div class="acl-sub">{{ t(record.created_at) }}</div></template></a-table-column>
              <a-table-column v-if="isSuper" title="操作" :width="90">
                <template #cell="{ record }"><a-button type="text" size="small" @click="Object.assign(restore, { visible: true, row: record })">取消忽略</a-button></template>
              </a-table-column>
            </template>
            <template #empty>
              <EmptyState v-if="exclErr" title="加载失败"><a-button @click="loadExclusions">重试</a-button></EmptyState>
              <EmptyState v-else title="没有被忽略的信号" compact />
            </template>
          </a-table>
        </a-tab-pane>
      </a-tabs>
    </div>

    <BatchModal
      v-model:visible="sBatch"
      title="批量驳回疑似关联"
      :count="sSel.length"
      tip="仅可驳回无交易记录的疑似关联。"
      note-label="依据"
      :note-min="5"
      ok-text="驳回这些"
      :names="sNames"
      :submit="doBatchDismiss"
      @done="onBatchDismissed"
    />

    <GroupDrawer v-model:visible="drawer" :group-id="current" @changed="groups.load(); loadSummary()" />

    <ReasonModal v-model:visible="decide.visible" :title="DECIDE_TITLE[decide.mode]" label="依据" placeholder="依据（5～500 字，写进审计）" :min-length="5" :max-length="500" :submit="doDecide">
      <p v-if="decide.row">{{ decide.row.user_a_name || decide.row.user_a }} 与 {{ decide.row.user_b_name || decide.row.user_b }}，得分 {{ decide.row.score }}。</p>
      <p v-if="decide.mode === 'revoke'" class="acl-warn">撤销后改为「已驳回」并立即重算：两个账号没有别的强信号相连就拆开，同组成交的统计剔除随之撤回；已打的关联暂挂不自动放行，由财务在关联交易复核里处理。</p>
      <p v-if="decide.mode === 'confirm'" class="acl-warn">确认后两个账号并为同一组：之后两者之间的成交视同自买（剔除出成交量、等级与可信报告），并按关联交易暂挂待财务复核。</p>
    </ReasonModal>

    <a-modal :mask-closable="false" :visible="bind.visible" title="员工绑定的个人信息" :ok-loading="bind.busy" :on-before-ok="doBind" @cancel="bind.visible = false" @update:visible="(v: boolean) => (bind.visible = v)">
      <a-form :model="bind" layout="vertical">
        <a-form-item :label="`手机号（现在：${bind.row?.phone_tail ? '尾号 ' + bind.row.phone_tail : '未绑定'}）`">
          <a-input v-model="bind.phone" :disabled="bind.clearPhone" placeholder="留空 = 不改" />
          <a-checkbox v-model="bind.clearPhone" class="acl-clear">清除</a-checkbox>
        </a-form-item>
        <a-form-item :label="`身份证号（现在：${bind.row?.id_no_tail ? '尾号 ' + bind.row.id_no_tail : '未绑定'}）`">
          <a-input v-model="bind.idNo" :disabled="bind.clearId" placeholder="留空 = 不改" />
          <a-checkbox v-model="bind.clearId" class="acl-clear">清除</a-checkbox>
        </a-form-item>
        <a-form-item label="本人平台账号" help="清空即解除关联"><UserPicker v-model="bind.linked" width="100%" /></a-form-item>
        <a-form-item label="原因" required><a-input v-model="bind.reason" :max-length="500" placeholder="例如：入职登记" /></a-form-item>
      </a-form>
      <p class="acl-sub">只保存哈希与尾号，原值不落库。</p>
    </a-modal>

    <ReasonModal v-model:visible="restore.visible" title="取消忽略" label="理由" placeholder="理由（5～500 字）" tip="取消后这个信号重新参与并组，会立即全量重算。" :min-length="5" :max-length="500" :submit="doRestore" />
  </div>
</template>

<style scoped>
.acl-cards { display: grid; grid-template-columns: repeat(auto-fit, minmax(220px, 1fr)); gap: 12px; }
.acl-card { display: flex; flex-direction: column; gap: 6px; }
.acl-card__label { font-size: 13px; color: var(--st-text-2); }
.acl-card__v { font-size: 22px; font-weight: 600; }
.acl-card__v--sm { font-size: 15px; }
.acl-card__v.is-warn { color: var(--st-warning); }
.acl-card__foot { font-size: 12px; color: var(--st-text-3); display: flex; flex-wrap: wrap; gap: 6px; align-items: center; }
.acl-card__btn { margin-left: auto; }
.acl-help-rules { margin-top: 6px; }
.acl-filter { margin-bottom: 12px; row-gap: 8px; }
.acl-sub { font-size: 12px; color: var(--st-text-3); }
.acl-warn { font-size: 12px; color: var(--st-warning); }
.acl-tag { margin: 0 4px 4px 0; }
.acl-clear { margin-left: 8px; white-space: nowrap; }
.acl-alert { margin-bottom: 12px; }
</style>
