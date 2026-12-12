<script setup lang="ts">
/**
 * 管理端登录不提供注册入口。
 * 账号 + 密码 + 两步验证码（TOTP）。首次登录（未绑定认证器）后端返回 totp_setup_required：
 * 卡片切到「绑定两步验证」，显示密钥（手动添加到认证器）和 otpauth 地址，输入 6 位验证码完成绑定并登录。
 * 连续失败锁定并写审计（后端负责，429 提示锁定分钟数）。
 * 接口：POST /api/admin/auth/login、POST /api/admin/auth/totp/bind（server/internal/admin/auth.go）。
 */
import { reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message, type FormInstance } from '@arco-design/web-vue'
import { IconLock, IconSafe, IconUser } from '@arco-design/web-vue/es/icon'
import type { TotpSetup } from '@/api/admin/auth'
import CopyText from '@/components/CopyText.vue'
import { safeRedirect } from '@/router'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import { errMsg } from '../public/Login/helpers'
import '../public/Login/auth-form.css'

const route = useRoute()
const router = useRouter()
const admin = useAdminSessionStore()

const formRef = ref<FormInstance>()
const form = reactive({ username: '', password: '', otp: '' })
const submitting = ref(false)
const formError = ref('')

const setup = ref<TotpSetup | null>(null)
const bindOtp = ref('')

const OTP_RE = /^\d{6}$/
const rules = {
  username: [{ required: true, message: '请输入账号' }],
  password: [{ required: true, message: '请输入密码' }],
  otp: [
    {
      // 首次登录（尚未绑定认证器）可留空，按提示绑定
      validator: (v: string | undefined, cb: (e?: string) => void) => (!v || OTP_RE.test(v.trim()) ? cb() : cb('两步验证码为 6 位数字')),
    },
  ],
}

function enter() {
  if (admin.staff?.must_change_password) Message.warning('当前密码为初始密码，须先修改密码才能使用管理端')
  Message.success('登录成功')
  router.replace(safeRedirect(route.query.redirect, '/admin/workbench'))
}

async function onSubmit() {
  formError.value = ''
  const err = await formRef.value?.validate()
  if (err) return
  submitting.value = true
  try {
    const r = await admin.login({ username: form.username.trim(), password: form.password, otp: form.otp.trim() }, { silent: true })
    if (r.status === 'totp_setup_required' && r.totp_setup) {
      setup.value = r.totp_setup
      bindOtp.value = ''
      return
    }
    if (r.status === 'ok') enter()
    else formError.value = '登录失败，请稍后再试'
  } catch (e) {
    form.otp = ''
    formError.value = errMsg(e, '登录失败，请稍后再试')
  } finally {
    submitting.value = false
  }
}

async function onBind() {
  formError.value = ''
  if (!setup.value) return
  if (!OTP_RE.test(bindOtp.value.trim())) {
    formError.value = '请输入认证器上显示的 6 位验证码'
    return
  }
  submitting.value = true
  try {
    const r = await admin.bind({ setup_token: setup.value.setup_token, otp: bindOtp.value.trim() }, { silent: true })
    if (r.status === 'ok') {
      Message.success('两步验证已绑定')
      enter()
    }
  } catch (e) {
    bindOtp.value = ''
    formError.value = errMsg(e, '绑定失败，请重新登录后再试')
    if (/重新登录/.test(formError.value)) backToLogin(false)
  } finally {
    submitting.value = false
  }
}

function backToLogin(clearError = true) {
  setup.value = null
  form.otp = ''
  if (clearError) formError.value = ''
}
</script>

<template>
  <div class="st-authf">
    <template v-if="!setup">
      <h1 class="st-authf__title">管理员登录</h1>
      <p class="st-authf__desc">后台账号登录，需两步验证；连续输错将锁定账号并记录审计。</p>

      <a-alert v-if="formError" type="error" class="st-authf__alert" :show-icon="true">{{ formError }}</a-alert>

      <a-form ref="formRef" :model="form" :rules="rules" layout="vertical" @submit="onSubmit">
        <a-form-item field="username" hide-label>
          <a-input v-model="form.username" aria-label="账号" placeholder="账号" :max-length="64" allow-clear autocomplete="username">
            <template #prefix><IconUser /></template>
          </a-input>
        </a-form-item>
        <a-form-item field="password" hide-label>
          <a-input-password v-model="form.password" aria-label="密码" placeholder="密码" autocomplete="current-password">
            <template #prefix><IconLock /></template>
          </a-input-password>
        </a-form-item>
        <a-form-item field="otp" hide-label extra="首次登录尚未绑定认证器时可留空，登录后按提示绑定">
          <a-input v-model="form.otp" aria-label="两步验证码（6 位）" placeholder="两步验证码（6 位）" :max-length="6" autocomplete="one-time-code">
            <template #prefix><IconSafe /></template>
          </a-input>
        </a-form-item>
        <a-button type="primary" html-type="submit" long class="st-authf__submit" :loading="submitting">登录</a-button>
      </a-form>
    </template>

    <template v-else>
      <h1 class="st-authf__title">绑定两步验证</h1>
      <p class="st-authf__desc">首次登录需绑定认证器（如 Google Authenticator、Microsoft Authenticator），之后每次登录都要输入验证码。</p>

      <a-alert v-if="formError" type="error" class="st-authf__alert" :show-icon="true">{{ formError }}</a-alert>

      <ol class="totp-steps">
        <li>
          在认证器里选择「手动输入密钥」，账号填 <b>{{ form.username }}</b>，密钥：
          <div class="totp-box"><CopyText :text="setup?.secret ?? ''" /></div>
        </li>
        <li>
          或把下面的地址交给支持 otpauth 链接的工具生成二维码：
          <div class="totp-box"><CopyText :text="setup?.otpauth_uri ?? ''" display="otpauth://…（点击右侧复制）" /></div>
        </li>
        <li>输入认证器显示的 6 位验证码：</li>
      </ol>
      <a-input v-model="bindOtp" class="totp-input" aria-label="6 位验证码" placeholder="6 位验证码" :max-length="6" autocomplete="one-time-code" @press-enter="onBind">
        <template #prefix><IconSafe /></template>
      </a-input>
      <p class="st-authf__hint">本次绑定在 {{ formatTime(setup?.expires_at, 'HH:mm') }} 前有效，过期需重新登录。</p>
      <a-button type="primary" long class="st-authf__submit" :loading="submitting" style="margin-top: 16px" @click="onBind">完成绑定并登录</a-button>
      <div class="st-authf__foot"><button type="button" @click="backToLogin()">返回登录</button></div>
    </template>
  </div>
</template>

<style scoped>
.totp-steps { margin: 0 0 12px; padding-left: 18px; display: grid; gap: 10px; font-size: 13px; color: var(--st-text-2); }
.totp-box { margin-top: 6px; padding: 8px 10px; background: var(--st-bg-page); border: 1px solid var(--st-table-line); border-radius: 5px; word-break: break-all; }
.totp-input { height: 44px; }
</style>
