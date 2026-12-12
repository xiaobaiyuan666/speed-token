<script setup lang="ts">
/**
 * 「后台账号」页签（仅超管）：新建账号（初始密码只展示一次，首次登录须改密并绑定两步验证）、
 * 改显示名 / 角色、停用启用、重置密码、重置两步验证。改角色、停用、重置后该账号全部会话立即失效。不能改自己。
 * （上线前安全检查）：新建、重置密码后账号「待签发」，初始密码由另一位超管点「签发密码」拿到（发起人自己不能签发）。
 */
import { onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import EmptyState from '@/components/EmptyState.vue'
import CopyText from '@/components/CopyText.vue'
import { createStaff, issueStaffPassword, listStaff, patchStaff, type StaffAccount } from '@/api/admin/users'
import type { AdminRole } from '@/api/types'
import { ADMIN_ROLE_LABEL, useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import { fourEyesText, toastErr } from '../admin2/helpers'
import { usePaged } from '../admin2/usePaged'
import ReasonModal from '@/components/ReasonModal.vue'
import { useAutoQuery } from '@/composables/auto-query'

const session = useAdminSessionStore()
const filters = reactive<{ keyword: string; role: AdminRole | ''; status: 'active' | 'disabled' | '' }>({ keyword: '', role: '', status: '' })
const list = usePaged<StaffAccount>((pq) =>
  listStaff({ ...pq, keyword: filters.keyword.trim() || undefined, role: filters.role || undefined, status: filters.status || undefined }),
)
const roleOpts = (Object.keys(ADMIN_ROLE_LABEL) as AdminRole[]).map((value) => ({ value, label: ADMIN_ROLE_LABEL[value] }))
const isSelf = (s: StaffAccount) => s.id === session.staff?.id

// ---- 新建 ----
const createVisible = ref(false)
const cform = reactive<{ username: string; display_name: string; role: AdminRole }>({ username: '', display_name: '', role: 'ops' })
const cerr = reactive<Record<string, string>>({})
const creating = ref(false)
const secret = ref<{ username: string; password: string } | null>(null)
function openCreate() {
  Object.assign(cform, { username: '', display_name: '', role: 'ops' })
  Object.keys(cerr).forEach((k) => delete cerr[k])
  createVisible.value = true
}
async function doCreate() {
  Object.keys(cerr).forEach((k) => delete cerr[k])
  const u = cform.username.trim().toLowerCase()
  if (!/^[a-z][a-z0-9_.-]{2,31}$/.test(u)) cerr.username = '3–32 位小写字母、数字、下划线、点或短横线，以字母开头'
  if (cform.display_name.trim().length > 32) cerr.display_name = '显示名不能超过 32 字'
  if (Object.keys(cerr).length) return false
  creating.value = true
  try {
    const r = await createStaff({ username: u, display_name: cform.display_name.trim(), role: cform.role }, { silent: true })
    if (r.initial_password) secret.value = { username: r.username, password: r.initial_password }
    else Message.success(fourEyesText('已创建。请由另一名超管在列表中签发初始密码', '已创建。请在列表中签发初始密码'))
    list.reload()
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    creating.value = false
  }
}

// ---- 编辑 ----
type Op = 'role' | 'disable' | 'enable' | 'reset_password' | 'reset_totp' | 'name'
const target = ref<StaffAccount | null>(null)
const op = ref<Op>('role')
const opVisible = ref(false)
const newRole = ref<AdminRole>('ops')
const newName = ref('')
const OP_META: Record<Op, { title: string; tip: string; ok: string; danger: boolean; required: boolean }> = {
  role: { title: '修改角色', tip: '修改后该账号全部会话立即失效，需重新登录。', ok: '修改', danger: false, required: true },
  disable: { title: '停用账号', tip: '停用后该账号立即下线且不能登录；系统须至少保留一个启用中的超管账号。', ok: '停用', danger: true, required: true },
  enable: { title: '启用账号', tip: '启用后可重新登录。', ok: '启用', danger: false, required: true },
  reset_password: {
    title: '重置密码',
    get tip() {
      return fourEyesText('旧密码与该账号全部会话立即失效；新的初始密码需由另一名超管签发，仅显示一次，下次登录须修改密码。', '旧密码与该账号全部会话立即失效；重置后显示新的初始密码，仅显示一次，下次登录须修改密码。')
    },
    ok: '重置',
    danger: true,
    required: true,
  },
  reset_totp: { title: '重置两步验证', tip: '清除该账号的两步验证绑定，下次登录须重新绑定；全部会话立即失效。', ok: '重置', danger: true, required: true },
  name: { title: '修改显示名', tip: '', ok: '保存', danger: false, required: false },
}
function openOp(s: StaffAccount, o: Op) {
  target.value = s
  op.value = o
  newRole.value = s.role
  newName.value = s.display_name
  opVisible.value = true
}
async function doOp(reason: string) {
  const s = target.value
  if (!s) return
  const body: Parameters<typeof patchStaff>[1] = { reason: reason || undefined }
  if (op.value === 'role') {
    if (newRole.value === s.role) {
      Message.warning('角色没有变化')
      throw new Error('no change')
    }
    body.role = newRole.value
  } else if (op.value === 'disable') body.status = 'disabled'
  else if (op.value === 'enable') body.status = 'active'
  else if (op.value === 'reset_password') body.reset_password = true
  else if (op.value === 'reset_totp') body.reset_totp = true
  else body.display_name = newName.value.trim()
  try {
    const r = await patchStaff(s.id, body, { silent: true })
    if (r.initial_password) secret.value = { username: r.username, password: r.initial_password }
    if (r.credential_pending) Message.success(`${OP_META[op.value].title}成功，${fourEyesText('新密码需由另一名超管签发', '请在列表中签发新密码')}`)
    else Message.success(`${OP_META[op.value].title}成功`)
    list.load()
  } catch (e) {
    toastErr(e)
    throw e
  }
}

// ---- 签发初始密码 ----
const issuing = ref('')
// 单管理员模式下发起人也可以签发（新建 / 重置时后端已直接返回密码，这里处理开关打开前遗留的待签发账号）
const canIssue = (s: StaffAccount) => !!s.credential_pending && !isSelf(s) && !session.blockedBySelf(s.credential_requested_by)
async function doIssue(s: StaffAccount) {
  issuing.value = s.id
  try {
    const r = await issueStaffPassword(s.id, { silent: true })
    secret.value = { username: r.username, password: r.initial_password }
    list.load()
  } catch (e) {
    toastErr(e)
  } finally {
    issuing.value = ''
  }
}

onMounted(() => list.reload())
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const listQuery = useAutoQuery({ instant: () => [filters.role, filters.status], text: () => [filters.keyword], run: () => list.reload() })
</script>

<template>
  <div>
    <div class="sf-bar">
      <a-form :model="filters" layout="inline" @submit="listQuery.flush()" @keydown.enter="listQuery.flush()">
        <a-form-item label="搜索"><a-input v-model="filters.keyword" allow-clear placeholder="账号名 / 显示名" style="width: 180px" /></a-form-item>
        <a-form-item label="角色"><a-select v-model="filters.role" :options="roleOpts" allow-clear placeholder="全部" style="width: 100px" /></a-form-item>
        <a-form-item label="状态">
          <a-select v-model="filters.status" allow-clear placeholder="全部" style="width: 100px" :options="[{ value: 'active', label: '正常' }, { value: 'disabled', label: '已停用' }]" />
        </a-form-item>
      </a-form>
      <a-button type="primary" @click="openCreate"><template #icon><icon-plus /></template>新建后台账号</a-button>
    </div>
    <a-table size="small" row-key="id" :data="list.items.value" :loading="list.loading.value" :pagination="list.pager" :scroll="{ x: 1030 }" @page-change="list.onPageChange" @page-size-change="list.onPageSizeChange">
      <template #columns>
        <a-table-column title="账号" :width="160">
          <template #cell="{ record }">
            <div>{{ record.username }} <a-tag v-if="isSelf(record)" size="small" class="st-tag st-tag--primary">我</a-tag></div>
            <div class="sf-sub">{{ record.display_name || '—' }}</div>
          </template>
        </a-table-column>
        <a-table-column title="角色" :width="80"><template #cell="{ record }">{{ ADMIN_ROLE_LABEL[record.role as AdminRole] ?? record.role }}</template></a-table-column>
        <a-table-column title="状态" :width="90">
          <template #cell="{ record }">
            <a-tag size="small" class="st-tag" :class="record.status === 'active' ? 'st-tag--green' : 'st-tag--gray'">{{ record.status === 'active' ? '正常' : '已停用' }}</a-tag>
          </template>
        </a-table-column>
        <a-table-column title="两步验证" :width="110">
          <template #cell="{ record }">
            {{ record.totp_bound ? '已绑定' : '未绑定' }}
            <div v-if="record.credential_pending" class="sf-sub">{{ fourEyesText('待另一名超管签发密码', '待签发密码') }}</div>
            <div v-else-if="record.must_change_password" class="sf-sub">待首次改密</div>
          </template>
        </a-table-column>
        <a-table-column title="最近登录" :width="160"><template #cell="{ record }">{{ formatTime(record.last_login_at) }}</template></a-table-column>
        <a-table-column title="创建时间" :width="170"><template #cell="{ record }">{{ formatTime(record.created_at) }}</template></a-table-column>
        <a-table-column title="操作" :width="260" fixed="right">
          <template #cell="{ record }">
            <a-space :size="2" wrap>
              <a-button type="text" size="small" @click="openOp(record, 'name')">改名</a-button>
              <template v-if="!isSelf(record)">
                <a-button type="text" size="small" @click="openOp(record, 'role')">改角色</a-button>
                <a-button v-if="record.status === 'active'" type="text" size="small" status="danger" @click="openOp(record, 'disable')">停用</a-button>
                <a-button v-else type="text" size="small" @click="openOp(record, 'enable')">启用</a-button>
                <a-popconfirm v-if="canIssue(record)" content="初始密码仅显示一次，请通过安全渠道交给本人。确认签发？" @ok="doIssue(record)">
                  <a-button type="text" size="small" :loading="issuing === record.id">签发密码</a-button>
                </a-popconfirm>
                <a-button type="text" size="small" @click="openOp(record, 'reset_password')">重置密码</a-button>
                <a-button v-if="record.totp_bound" type="text" size="small" @click="openOp(record, 'reset_totp')">重置两步验证</a-button>
              </template>
            </a-space>
          </template>
        </a-table-column>
      </template>
      <template #empty>
        <EmptyState v-if="list.error.value" title="加载失败"><a-button @click="list.load()">重试</a-button></EmptyState>
        <EmptyState v-else title="没有后台账号" compact />
      </template>
    </a-table>

    <a-modal :mask-closable="false" v-model:visible="createVisible" title="新建后台账号" :width="480" ok-text="创建" :ok-loading="creating" :on-before-ok="doCreate" unmount-on-close>
      <a-form layout="vertical" :model="cform">
        <a-form-item label="账号名" required :validate-status="cerr.username ? 'error' : undefined" :help="cerr.username || '3–32 位小写字母、数字、下划线、点或短横线，以字母开头'">
          <a-input v-model="cform.username" :max-length="32" />
        </a-form-item>
        <a-form-item label="显示名" :validate-status="cerr.display_name ? 'error' : undefined" :help="cerr.display_name || undefined">
          <a-input v-model="cform.display_name" :max-length="32" />
        </a-form-item>
        <a-form-item label="角色" required>
          <a-radio-group v-model="cform.role" type="button">
            <a-radio v-for="r in roleOpts" :key="r.value" :value="r.value">{{ r.label }}</a-radio>
          </a-radio-group>
        </a-form-item>
      </a-form>
    </a-modal>

    <ReasonModal
      v-model:visible="opVisible"
      :title="OP_META[op].title"
      :tip="OP_META[op].tip || undefined"
      :ok-text="OP_META[op].ok"
      :danger="OP_META[op].danger"
      :required="OP_META[op].required"
      label="原因"
      :submit="doOp"
    >
      <a-form v-if="op === 'role' || op === 'name'" layout="vertical" :model="{}">
        <a-form-item v-if="op === 'role'" label="新角色" required>
          <a-radio-group v-model="newRole" type="button">
            <a-radio v-for="r in roleOpts" :key="r.value" :value="r.value">{{ r.label }}</a-radio>
          </a-radio-group>
        </a-form-item>
        <a-form-item v-else label="显示名"><a-input v-model="newName" :max-length="32" /></a-form-item>
      </a-form>
    </ReasonModal>

    <a-modal :visible="!!secret" title="初始密码（只展示一次）" :width="460" :footer="false" @cancel="secret = null">
      <template v-if="secret">
        <a-alert type="warning" class="sf-tip">请立即通过安全渠道交给本人。关闭后无法再次查看；首次登录须修改密码并绑定两步验证。</a-alert>
        <a-descriptions :column="1" size="small" bordered>
          <a-descriptions-item label="账号名">{{ secret.username }}</a-descriptions-item>
          <a-descriptions-item label="初始密码"><CopyText :text="secret.password" /></a-descriptions-item>
        </a-descriptions>
        <div class="sf-close"><a-button type="primary" @click="secret = null">已妥善保存</a-button></div>
      </template>
    </a-modal>
  </div>
</template>

<style scoped>
.sf-bar { display: flex; justify-content: space-between; align-items: flex-start; gap: 12px; flex-wrap: wrap; margin-bottom: 12px; }
.sf-sub { font-size: 12px; color: var(--st-text-3); }
.sf-tip { margin-bottom: 12px; }
.sf-close { display: flex; justify-content: flex-end; margin-top: 16px; }
</style>
