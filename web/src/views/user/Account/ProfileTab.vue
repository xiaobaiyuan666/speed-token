<script setup lang="ts">
/**
 * 「基本资料」：手机号（脱敏；可更换，见 PhoneChangeModal）、展示名、邮箱（仅用于通知）、登录密码、实名状态摘要（卖出能力在卖家中心的资料页查看）。
 * 接口：GET/PATCH /api/console/account（server/internal/account/profile.go）。
 * 改密码后端会注销其他设备的会话，并给当前页面换一个新会话。
 */
import { computed, reactive, ref } from 'vue'
import { Message, Modal, type FormInstance } from '@arco-design/web-vue'
import { patchAccount, type Account, type AccountPatch } from '@/api/console/account'
import StatusTag from '@/components/StatusTag.vue'
import PhoneChangeModal from './PhoneChangeModal.vue'
import { useSessionStore } from '@/stores/session'
import { formatFromNow, formatTime } from '@/utils/format'
import { PASSWORD_HINT, errMsg, passwordRule } from '@/views/public/Login/helpers'
import { EMAIL_RE, nicknameProblem, rule } from './validators'

const props = defineProps<{ account: Account | null; loading: boolean }>()
const emit = defineEmits<{ updated: [Account]; goTab: [string] }>()
const session = useSessionStore()

const acc = computed(() => props.account)
const phoneVisible = ref(false)
function onPhoneSetPassword() {
  phoneVisible.value = false
  open('password')
}
function onPhoneUpdated(a: Account) {
  emit('updated', a)
}

// ---- 修改弹窗（展示名 / 邮箱 / 密码共用一个） ----
type Kind = 'nickname' | 'email' | 'password'
const editing = ref<Kind | null>(null)
const visible = ref(false)
const saving = ref(false)
const formRef = ref<FormInstance>()
const form = reactive({ nickname: '', email: '', old_password: '', new_password: '', confirm: '' })
const formError = ref('')

const titles: Record<Kind, string> = { nickname: '修改展示名', email: '绑定邮箱', password: '修改登录密码' }
const modalTitle = computed(() => {
  if (!editing.value) return ''
  if (editing.value === 'email' && acc.value?.email) return '修改邮箱'
  if (editing.value === 'password' && !acc.value?.has_password) return '设置登录密码'
  return titles[editing.value]
})

const rules = {
  nickname: [rule(nicknameProblem, '请输入展示名')],
  email: [rule((v) => (EMAIL_RE.test(v.trim()) ? null : '邮箱格式不对'), '请输入邮箱')],
  old_password: [{ required: true, message: '请输入原密码' }],
  new_password: [passwordRule],
  confirm: [
    {
      validator: (v: string | undefined, cb: (e?: string) => void) =>
        !v ? cb('请再次输入新密码') : v !== form.new_password ? cb('两次输入的密码不一致') : cb(),
    },
  ],
}

function open(k: Kind) {
  editing.value = k
  formError.value = ''
  form.nickname = acc.value?.nickname ?? ''
  form.email = acc.value?.email ?? ''
  form.old_password = form.new_password = form.confirm = ''
  visible.value = true
  formRef.value?.clearValidate()
}

async function save(body: AccountPatch, okText: string): Promise<boolean> {
  saving.value = true
  formError.value = ''
  try {
    const a = await patchAccount(body, { silent: true })
    session.setAccount(a)
    emit('updated', a)
    Message.success(okText)
    return true
  } catch (e) {
    formError.value = errMsg(e, '保存失败，请稍后再试')
    return false
  } finally {
    saving.value = false
  }
}

async function onOk(): Promise<boolean> {
  const k = editing.value
  if (!k) return true
  const fields = k === 'nickname' ? ['nickname'] : k === 'email' ? ['email'] : acc.value?.has_password ? ['old_password', 'new_password', 'confirm'] : ['new_password', 'confirm']
  const err = await formRef.value?.validateField(fields)
  if (err) return false
  if (k === 'nickname') return save({ nickname: form.nickname.trim() }, '展示名已更新')
  if (k === 'email') return save({ email: form.email.trim() }, '邮箱已绑定')
  return save(
    acc.value?.has_password ? { old_password: form.old_password, new_password: form.new_password } : { new_password: form.new_password },
    '密码已修改，其他设备需要重新登录',
  )
}

function unbindEmail() {
  Modal.warning({
    title: '解绑邮箱',
    content: `解绑后不再向 ${acc.value?.email ?? ''} 发送任何邮件通知（站内信不受影响）。确定解绑？`,
    hideCancel: false,
    okText: '解绑',
    onBeforeOk: async () => {
      try {
        const a = await patchAccount({ email: '' }, { silent: true })
        session.setAccount(a)
        emit('updated', a)
        Message.success('邮箱已解绑')
        return true
      } catch (e) {
        Message.error(errMsg(e, '解绑失败'))
        return false
      }
    },
  })
}
</script>

<template>
  <a-spin :loading="loading && !acc" style="width: 100%">
    <div class="st-card pf">
      <div class="st-section-title">账号信息</div>
      <dl v-if="acc" class="pf__list">
        <div class="pf__row">
          <dt>手机号</dt>
          <dd><span class="st-num">{{ acc.phone }}</span><span class="pf__note">用于登录和接收验证码</span></dd>
          <a class="pf__act" @click="phoneVisible = true">更换</a>
        </div>
        <div class="pf__row">
          <dt>展示名</dt>
          <dd>
            <span v-if="acc.nickname">{{ acc.nickname }}</span><span v-else class="pf__empty">未设置（报价表里显示资产名称）</span>
            <span class="pf__note">买家在报价表里看到的名字，2–12 字，不含联系方式</span>
          </dd>
          <a class="pf__act" @click="open('nickname')">修改</a>
        </div>
        <div class="pf__row">
          <dt>邮箱</dt>
          <dd>
            <span v-if="acc.email">{{ acc.email }}</span><span v-else class="pf__empty">未绑定</span>
            <span class="pf__note">只用于接收对账单、审核等通知，不能用来登录</span>
          </dd>
          <span class="pf__acts">
            <a class="pf__act" @click="open('email')">{{ acc.email ? '修改' : '绑定' }}</a>
            <a v-if="acc.email" class="pf__act is-danger" @click="unbindEmail">解绑</a>
          </span>
        </div>
        <div class="pf__row">
          <dt>登录密码</dt>
          <dd>
            <template v-if="acc.has_password !== false">
              已设置<span v-if="acc.password_changed_at" class="pf__note">上次修改 {{ formatFromNow(acc.password_changed_at) }}</span>
            </template>
            <span v-else class="pf__empty">未设置</span>
          </dd>
          <a class="pf__act" @click="open('password')">{{ acc.has_password === false ? '设置' : '修改' }}</a>
        </div>
        <div class="pf__row">
          <dt>实名认证</dt>
          <dd><StatusTag kind="kyc" :value="acc.kyc_status" :kyc-type="acc.kyc_type" /></dd>
          <a class="pf__act" @click="emit('goTab', 'kyc')">{{ String(acc.kyc_status).toLowerCase() === 'approved' ? '查看' : '去实名' }}</a>
        </div>
        <div class="pf__row">
          <dt>注册时间</dt>
          <dd>{{ formatTime(acc.created_at) }}</dd>
        </div>
        <div class="pf__row">
          <dt>最近登录</dt>
          <dd>{{ formatTime(acc.last_login_at) }}</dd>
        </div>
      </dl>
    </div>
  </a-spin>

  <PhoneChangeModal v-model:visible="phoneVisible" :account="acc" @updated="onPhoneUpdated" @set-password="onPhoneSetPassword" />
  <a-modal v-model:visible="visible" :title="modalTitle" :width="520" :ok-loading="saving" ok-text="保存" :on-before-ok="onOk" unmount-on-close>
    <a-alert v-if="formError" type="error" style="margin-bottom: 16px">{{ formError }}</a-alert>
    <a-form ref="formRef" :model="form" :rules="rules" layout="vertical">
      <a-form-item v-if="editing === 'nickname'" field="nickname" label="展示名">
        <a-input v-model="form.nickname" :max-length="12" show-word-limit placeholder="如：云栈科技" />
      </a-form-item>
      <a-form-item v-if="editing === 'email'" field="email" label="邮箱" extra="只用于通知；一个邮箱只能绑定一个账号">
        <a-input v-model="form.email" placeholder="name@example.com" :max-length="120" />
      </a-form-item>
      <template v-if="editing === 'password'">
        <a-form-item v-if="acc?.has_password !== false" field="old_password" label="原密码">
          <a-input-password v-model="form.old_password" autocomplete="current-password" />
        </a-form-item>
        <a-form-item field="new_password" label="新密码" :extra="PASSWORD_HINT">
          <a-input-password v-model="form.new_password" autocomplete="new-password" />
        </a-form-item>
        <a-form-item field="confirm" label="确认新密码">
          <a-input-password v-model="form.confirm" autocomplete="new-password" />
        </a-form-item>
        <div class="pf__note">修改后其他设备需重新登录；忘记原密码可通过登录页「忘记密码」重置。</div>
      </template>
    </a-form>
  </a-modal>
</template>

<style scoped>
.pf { padding: 18px 20px; }
.pf__list { margin: 0; }
.pf__row { display: flex; align-items: flex-start; gap: 16px; padding: 14px 0; border-bottom: 1px solid var(--st-table-line); font-size: 14px; }
.pf__row:last-child { border-bottom: 0; }
.pf__row dt { width: 96px; flex: none; color: var(--st-text-3); }
.pf__row dd { margin: 0; flex: 1; display: flex; flex-wrap: wrap; align-items: center; gap: 4px 12px; color: var(--st-text-1); }
.pf__note { font-size: 12px; color: var(--st-text-3); }
.pf__note.is-danger { color: var(--st-danger); }
.pf__empty { color: var(--st-text-4); }
.pf__acts { display: flex; gap: 16px; }
.pf__act { color: var(--st-primary-active); cursor: pointer; font-size: 13px; flex: none; }
.pf__act:hover { color: var(--st-primary-fill); }
.pf__act.is-danger { color: var(--st-danger); }
</style>
