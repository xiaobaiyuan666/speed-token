<script setup lang="ts">
/**
 * 找回密码使用手机号 + 短信验证码 + 新密码（两次输入）。
 * 成功后该账号所有设备的登录失效，回登录页用新密码登录。
 * 接口：POST /api/auth/code（purpose=reset）、POST /api/auth/password/reset。
 * 后端不暴露手机号是否注册：未注册的手机号也提示「已发送」，提交时报「验证码错误或已失效」。
 */
import { computed, reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message, type FormInstance } from '@arco-design/web-vue'
import { IconLock, IconSafe, IconUser } from '@arco-design/web-vue/es/icon'
import { resetPassword } from '@/api/auth'
import { useSessionStore } from '@/stores/session'
import { useOperator } from '@/composables/operator'
import { COMPLAINT_CONTACT } from '@/config'
import { complaintContact } from '@/utils/beian'
import { PASSWORD_HINT, codeRule, errMsg, normPhone, passwordRule, phoneRule, useSmsCode } from './Login/helpers'
import './Login/auth-form.css'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()

const formRef = ref<FormInstance>()
const form = reactive({
  phone: typeof route.query.phone === 'string' ? route.query.phone : '',
  code: '',
  password: '',
  confirm: '',
})
const submitting = ref(false)
const formError = ref('')
const done = ref(false)
const sms = useSmsCode('reset')
// 游客无法留言时提供与页脚一致的联系方式，优先使用经营者信息，缺省时使用站点投诉渠道。
const { operator, site } = useOperator()
const serviceContact = computed(() => complaintContact(operator.value.phone, operator.value.email, site.value?.complaint_contact || COMPLAINT_CONTACT))

const rules = {
  phone: [phoneRule],
  code: [codeRule],
  password: [passwordRule],
  confirm: [
    {
      validator: (v: string | undefined, cb: (e?: string) => void) =>
        !v ? cb('请再次输入新密码') : v !== form.password ? cb('两次输入的密码不一致') : cb(),
    },
  ],
}

async function onSendCode() {
  formError.value = ''
  const err = await formRef.value?.validateField('phone')
  if (err) return
  try {
    if (await sms.send(form.phone)) Message.success('如果该手机号已注册，验证码已发送')
  } catch (e) {
    // 短信未启用时由提示条统一说明。
    if (!sms.available.value) return
    formError.value = errMsg(e, '验证码发送失败，请稍后再试')
  }
}

async function onSubmit() {
  formError.value = ''
  const err = await formRef.value?.validate()
  if (err) return
  submitting.value = true
  try {
    await resetPassword({ phone: normPhone(form.phone), code: form.code.trim(), new_password: form.password }, { silent: true })
    session.clear() // 重置后该账号全部会话已注销
    done.value = true
    Message.success('密码已重置，请用新密码登录')
  } catch (e) {
    formError.value = errMsg(e, '重置失败，请稍后再试')
  } finally {
    submitting.value = false
  }
}

function goLogin() {
  router.push({ path: '/login', query: { phone: normPhone(form.phone) || undefined } })
}
</script>

<template>
  <div class="st-authf">

    <template v-if="done">
      <a-result status="success" title="密码已重置" subtitle="所有设备上的登录已失效，请用新密码重新登录。">
        <template #extra>
          <a-button type="primary" @click="goLogin">去登录</a-button>
        </template>
      </a-result>
    </template>

    <template v-else>
      <h1 class="st-authf__title">重置登录密码</h1>
      <p class="st-authf__desc">验证注册手机号后设置新密码。</p>

      <!-- 自助找回密码依赖短信验证码。 -->
      <a-alert v-if="!sms.available.value" type="warning" class="st-authf__alert" :show-icon="true">
        短信服务暂不可用，无法通过验证码找回密码。<template v-if="serviceContact">请联系平台客服：<span class="st-num">{{ serviceContact }}</span>。</template><template v-else>请通过页面底部的平台联系方式联系客服。</template>
      </a-alert>
      <a-alert v-if="formError" type="error" class="st-authf__alert" :show-icon="true">{{ formError }}</a-alert>

      <a-form ref="formRef" :model="form" :rules="rules" layout="vertical" @submit="onSubmit">
        <a-form-item field="phone" hide-label>
          <a-input v-model="form.phone" aria-label="注册手机号" placeholder="注册手机号" :max-length="14" allow-clear autocomplete="tel">
            <template #prefix><IconUser /></template>
          </a-input>
        </a-form-item>
        <a-form-item field="code" hide-label>
          <div class="st-authf__code">
            <a-input v-model="form.code" aria-label="短信验证码" placeholder="短信验证码" :max-length="8" autocomplete="one-time-code">
              <template #prefix><IconSafe /></template>
            </a-input>
            <a-button :loading="sms.sending.value" :disabled="sms.left.value > 0 || !sms.available.value" @click="onSendCode">
              {{ sms.left.value > 0 ? `${sms.left.value} 秒后重发` : '获取验证码' }}
            </a-button>
          </div>
        </a-form-item>
        <a-form-item field="password" hide-label :extra="PASSWORD_HINT">
          <a-input-password v-model="form.password" aria-label="新密码" placeholder="新密码" autocomplete="new-password">
            <template #prefix><IconLock /></template>
          </a-input-password>
        </a-form-item>
        <a-form-item field="confirm" hide-label>
          <a-input-password v-model="form.confirm" aria-label="再次输入新密码" placeholder="再次输入新密码" autocomplete="new-password">
            <template #prefix><IconLock /></template>
          </a-input-password>
        </a-form-item>
        <a-button type="primary" html-type="submit" long class="st-authf__submit" :loading="submitting">重置密码</a-button>
      </a-form>
    </template>

    <!-- 重置成功后结果卡上已有「去登录」，不再重复「返回登录」 -->
    <div v-if="!done" class="st-authf__foot"><button type="button" @click="goLogin">返回登录</button></div>
  </div>
</template>
