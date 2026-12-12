/**
 * 后台会话（staff 账号，独立登录、强制两步验证）。角色：ops 运营、finance 财务、super 超管。
 */
import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import {
  bindTotp,
  getStaffMe,
  staffLogin,
  staffLogout,
  withEnvLabel,
  type AdminModule,
  type Staff,
  type StaffLoginReq,
  type StaffLoginResp,
} from '@/api/admin/auth'
import type { RequestOptions } from '@/api/http'
import type { AdminRole } from '@/api/types'
import { devStaff } from './dev-session'

export const ADMIN_ROLE_LABEL: Record<AdminRole, string> = { ops: '运营', finance: '财务', super: '超管' }

export const useAdminSessionStore = defineStore('adminSession', () => {
  const status = ref<'unknown' | 'loading' | 'staff' | 'guest'>('unknown')
  const staff = ref<Staff | null>(null)
  let pending: Promise<void> | null = null

  const loggedIn = computed(() => status.value === 'staff' && !!staff.value)
  const role = computed<AdminRole | null>(() => staff.value?.role ?? null)
  const roleLabel = computed(() => (role.value ? ADMIN_ROLE_LABEL[role.value] : ''))
  /** 单管理员模式：开着时自己发起的单也可以自己复核（后端同样放行并写审计） */
  const singleAdmin = computed(() => staff.value?.single_admin === true)

  /** 四眼规则是否挡住我处理这张单：initiator 是发起 / 经办人的员工 ID；单管理员模式下恒为 false */
  function blockedBySelf(initiator?: string | null): boolean {
    return !singleAdmin.value && !!initiator && initiator === staff.value?.id
  }

  /** 功能模块开关：打开的模块在侧栏所属分组常驻，关着的收在「更多」（有待办时仍显示） */
  const modules = computed(() => staff.value?.modules ?? {})
  function setModules(m: Partial<Record<AdminModule, boolean>>) {
    if (staff.value) staff.value = { ...staff.value, modules: { ...m } }
  }

  /** 系统设置里改了单管理员模式后同步到会话（不用重新登录） */
  function setSingleAdmin(v: boolean) {
    if (staff.value) staff.value = { ...staff.value, single_admin: v }
  }

  /** 角色是否在允许列表内；超管恒为 true；roles 为空表示不限 */
  function hasRole(roles?: readonly AdminRole[]): boolean {
    if (!role.value) return false
    if (role.value === 'super' || !roles || roles.length === 0) return true
    return roles.includes(role.value)
  }

  async function load() {
    const dev = devStaff()
    if (dev) {
      staff.value = dev
      status.value = 'staff'
      return
    }
    status.value = 'loading'
    try {
      staff.value = withEnvLabel(await getStaffMe({ silent: true, skipAuthRedirect: true }))
      status.value = 'staff'
    } catch {
      staff.value = null
      status.value = 'guest'
    }
  }

  function ensureLoaded(): Promise<void> {
    if (status.value === 'staff' || status.value === 'guest') return Promise.resolve()
    if (!pending) pending = load().finally(() => (pending = null))
    return pending
  }

  /** 已登录（staff 有值）时写入会话；返回原始响应，totp_setup_required 时由登录页继续绑定 */
  function accept(resp: StaffLoginResp): StaffLoginResp {
    if (resp.status === 'ok' && resp.staff) {
      staff.value = withEnvLabel(resp.staff)
      status.value = 'staff'
    }
    return resp
  }

  async function login(req: StaffLoginReq, opts?: RequestOptions): Promise<StaffLoginResp> {
    return accept(await staffLogin(req, opts))
  }

  /** 首次登录绑定两步验证（POST /api/admin/auth/totp/bind），成功即登录 */
  async function bind(req: { setup_token: string; otp: string }, opts?: RequestOptions): Promise<StaffLoginResp> {
    return accept(await bindTotp(req, opts))
  }

  async function logout() {
    try {
      await staffLogout()
    } finally {
      clear()
    }
  }

  function clear() {
    staff.value = null
    status.value = 'guest'
  }

  /** 改密码后会话换新，用接口返回的最新员工信息 */
  function setStaff(s: Staff) {
    staff.value = withEnvLabel({ ...s, env_label: staff.value?.env_label ?? s.env_label, single_admin: s.single_admin ?? staff.value?.single_admin, modules: s.modules ?? staff.value?.modules })
    status.value = 'staff'
  }

  return {
    status, staff, loggedIn, role, roleLabel, singleAdmin, modules, setModules, hasRole, blockedBySelf, setSingleAdmin,
    load, ensureLoaded, login, bind, logout, clear, setStaff,
  }
})
