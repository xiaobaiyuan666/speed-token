<script setup lang="ts">
/**
 * 登录卡片由 AuthLayout 提供。
 * 两个页签：账号登录（手机号 + 密码）、验证码登录（手机号 + 短信验证码）。
 * 验证码登录遇到未注册手机号：当前页弹协议勾选，用同一个验证码完成注册（QuickRegisterModal）。
 * 登录成功跳回来源页（?redirect=），没有来源页时进交易大厅。
 * 接口：POST /api/auth/login、POST /api/auth/code（server/internal/account/auth.go）。
 */
import { reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message, type FormInstance } from '@arco-design/web-vue'
import { IconLock, IconSafe, IconUser } from '@arco-design/web-vue/es/icon'
import { safeRedirect } from '@/router'
import { useSessionStore } from '@/stores/session'
import { SMS_UNAVAILABLE_TEXT, afterRegisterTarget, codeRule, errMsg, errNext, normPhone, phoneRule, useSmsCode } from './Login/helpers'
import QuickRegisterModal from './Login/QuickRegisterModal.vue'
import { useFreshKeyStore } from '@/stores/freshKey'
import './Login/auth-form.css'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()

type Mode = 'password' | 'code'
const mode = ref<Mode>(route.query.mode === 'code' ? 'code' : 'password')
const formRef = ref<FormInstance>()
const form = reactive({
  phone: typeof route.query.phone === 'string' ? route.query.phone : '',
  password: '',
  code: '',
  remember: true,
})
const submitting = ref(false)
const formError = ref('')
const sms = useSmsCode('login')
const quickReg = ref(false)
const inviteCode = typeof route.query.invite === 'string' ? route.query.invite : undefined

const rules = {
  phone: [phoneRule],
  password: [{ required: true, message: '请输入密码' }],
  code: [codeRule],
}

function switchMode(m: Mode) {
  mode.value = m
  formError.value = ''
  formRef.value?.clearValidate()
}

async function onSendCode() {
  formError.value = ''
  const err = await formRef.value?.validateField('phone')
  if (err) return
  try {
    if (await sms.send(form.phone)) Message.success('验证码已发送，5 分钟内有效')
  } catch (e) {
    // 短信未启用时由提示条统一说明。
    if (!sms.available.value) return
    formError.value = errMsg(e, '验证码发送失败，请稍后再试')
  }
}

async function onSubmit() {
  formError.value = ''
  const fields = mode.value === 'password' ? ['phone', 'password'] : ['phone', 'code']
  const err = await formRef.value?.validateField(fields)
  if (err) return
  submitting.value = true
  const phone = normPhone(form.phone)
  try {
    await session.login(
      mode.value === 'password'
        ? { phone, password: form.password, remember: form.remember }
        : { phone, code: form.code.trim(), remember: form.remember },
      { silent: true },
    )
    Message.success('登录成功')
    router.replace(safeRedirect(route.query.redirect))
  } catch (e) {
    if (errNext(e) === 'register') {
      // 验证码尚未使用，可在同意协议后完成注册。
      if (mode.value === 'code') {
        quickReg.value = true
        return
      }
      Message.info('该手机号尚未注册，请先完成注册')
      router.push({ path: '/register', query: { phone, redirect: route.query.redirect } })
      return
    }
    formError.value = errMsg(e, '登录失败，请稍后再试')
  } finally {
    submitting.value = false
  }
}

async function onQuickRegistered(opts: { ack: boolean; officialOnly: boolean }) {
  await session.reload()
  Message.success('注册成功。可在「账号」中设置登录密码。')
  useFreshKeyStore().setPending(opts)
  router.replace(afterRegisterTarget(route.query.redirect))
}

// 弹窗注册时验证码已失效：回到登录表单，提示重新获取
function onQuickCodeInvalid(msg: string) {
  form.code = ''
  formError.value = `${msg}，请重新获取验证码`
}

function goRegister() {
  router.push({ path: '/register', query: { phone: form.phone || undefined, redirect: route.query.redirect } })
}
function goForgot() {
  router.push({ path: '/forgot', query: { phone: form.phone || undefined } })
}
</script>

<template>
  <div class="st-authf">
    <div class="st-authf__tabs" role="group" aria-label="登录方式">
      <button type="button" class="st-authf__tab" :aria-pressed="mode === 'password'" @click="switchMode('password')">
        账号登录
      </button>
      <button type="button" class="st-authf__tab" :aria-pressed="mode === 'code'" @click="switchMode('code')">
        验证码登录
      </button>
    </div>
    <p class="st-authf__desc">
      {{ mode === 'password' ? '用注册手机号和密码登录' : '未注册的手机号验证后勾选协议即可直接注册' }}
    </p>

    <!-- 短信未启用时引导用户使用账号密码登录。 -->
    <a-alert v-if="mode === 'code' && !sms.available.value" type="warning" class="st-authf__alert" :show-icon="true">
      {{ SMS_UNAVAILABLE_TEXT }}。已设置密码的账号请<button type="button" class="st-link" @click="switchMode('password')">用账号登录</button>。
    </a-alert>
    <a-alert v-if="formError" type="error" class="st-authf__alert" :show-icon="true">{{ formError }}</a-alert>

    <a-form ref="formRef" :model="form" :rules="rules" layout="vertical" @submit="onSubmit">
      <a-form-item field="phone" hide-label>
        <a-input v-model="form.phone" aria-label="手机号" placeholder="手机号" :max-length="14" allow-clear autocomplete="tel">
          <template #prefix><IconUser /></template>
        </a-input>
      </a-form-item>

      <a-form-item v-if="mode === 'password'" field="password" hide-label>
        <a-input-password v-model="form.password" aria-label="密码" placeholder="密码" autocomplete="current-password">
          <template #prefix><IconLock /></template>
        </a-input-password>
      </a-form-item>

      <a-form-item v-else field="code" hide-label>
        <div class="st-authf__code">
          <a-input v-model="form.code" aria-label="短信验证码" placeholder="短信验证码" :max-length="8" autocomplete="one-time-code">
            <template #prefix><IconSafe /></template>
          </a-input>
          <a-button :loading="sms.sending.value" :disabled="sms.left.value > 0 || !sms.available.value" @click="onSendCode">
            {{ sms.left.value > 0 ? `${sms.left.value} 秒后重发` : '获取验证码' }}
          </a-button>
        </div>
      </a-form-item>

      <a-form-item hide-label>
        <div class="st-authf__row">
          <a-checkbox v-model="form.remember">7 天内保持登录</a-checkbox>
          <button type="button" @click="goForgot">忘记密码</button>
        </div>
      </a-form-item>

      <a-button type="primary" html-type="submit" long class="st-authf__submit" :loading="submitting">登录</a-button>
    </a-form>

    <div class="st-authf__foot">没有账号？<button type="button" @click="goRegister">立即注册</button></div>

    <QuickRegisterModal
      v-model:visible="quickReg"
      :phone="normPhone(form.phone)"
      :code="form.code.trim()"
      :invite-code="inviteCode"
      :remember="form.remember"
      @done="onQuickRegistered"
      @code-invalid="onQuickCodeInvalid"
    />
  </div>
</template>
