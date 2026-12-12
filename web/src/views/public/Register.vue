<script setup lang="ts">
/**
 * 注册使用手机号验证，买家和卖家共用账号。
 * 密码可以稍后设置。用户需同意《用户服务协议》《隐私政策》。
 * 中转隐私说明由 RegisterExtras 展示，「我已知悉」默认不勾选。
 * 注册成功一律先进 /start「快速开始」（带来源页的放进 from），由快速开始页建 Key。
 * 接口：GET /api/agreements/current、POST /api/auth/code（purpose=register）、POST /api/auth/register。
 */
import { computed, onMounted, reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message, type FormInstance } from '@arco-design/web-vue'
import { IconLock, IconSafe, IconUser } from '@arco-design/web-vue/es/icon'
import { AGREEMENT_NAME, getCurrentAgreements, register, type AgreementVersion } from '@/api/auth'
import { useSessionStore } from '@/stores/session'
import { useFreshKeyStore } from '@/stores/freshKey'
import AgreementModal from './Login/AgreementModal.vue'
import AgreementSummary from '@/components/AgreementSummary.vue'
import { AGREEMENT_SUMMARY_VERSION } from '@/utils/legal'
import RegisterExtras from './Login/RegisterExtras.vue'
import { PASSWORD_HINT, SMS_UNAVAILABLE_TEXT, afterRegisterTarget, codeRule, errMsg, errNext, normPhone, optionalPasswordRule, phoneRule, useSmsCode } from './Login/helpers'
import './Login/auth-form.css'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()

const formRef = ref<FormInstance>()
const form = reactive({
  phone: typeof route.query.phone === 'string' ? route.query.phone : '',
  code: '',
  password: '',
  agree: false,
  ack: false,
})
const submitting = ref(false)
const formError = ref('')
const existed = ref(false)
const sms = useSmsCode('register')

const rules = { phone: [phoneRule], code: [codeRule], password: [optionalPasswordRule] }

// 注册需要同意的协议：用户服务协议 + 隐私政策（当前生效版本）
const agreements = ref<AgreementVersion[]>([])
const agreementsFailed = ref(false)
const needed = computed(() => agreements.value.filter((a) => a.kind === 'user_service' || a.kind === 'privacy'))
const viewing = ref<AgreementVersion | null>(null)
const viewVisible = ref(false)

async function loadAgreements() {
  agreementsFailed.value = false
  try {
    agreements.value = (await getCurrentAgreements({ silent: true })) ?? []
  } catch {
    agreementsFailed.value = true
  }
}
onMounted(loadAgreements)

function view(kind: 'user_service' | 'privacy') {
  const a = agreements.value.find((x) => x.kind === kind)
  if (!a) {
    Message.info(`《${AGREEMENT_NAME[kind]}》暂未发布`)
    return
  }
  viewing.value = a
  viewVisible.value = true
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
  existed.value = false
  const err = await formRef.value?.validate()
  if (err) return
  if (!form.agree) {
    Message.warning('请先阅读并勾选同意《用户服务协议》和《隐私政策》')
    return
  }
  if (agreementsFailed.value) await loadAgreements()
  submitting.value = true
  try {
    await register(
      {
        phone: normPhone(form.phone),
        code: form.code.trim(),
        password: form.password || undefined,
        agreement_ids: needed.value.map((a) => a.id),
        remember: true,
        invite_code: typeof route.query.invite === 'string' ? route.query.invite : undefined,
        summary_version: AGREEMENT_SUMMARY_VERSION, // 记录签署时展示的协议摘要版本
      },
      { silent: true },
    )
    await session.reload()
    Message.success(form.password ? '注册成功' : '注册成功。可在「账号」中设置登录密码。')
    useFreshKeyStore().setPending({ ack: form.ack, officialOnly: false })
    router.replace(afterRegisterTarget(route.query.redirect))
  } catch (e) {
    if (errNext(e) === 'login') existed.value = true
    formError.value = errMsg(e, '注册失败，请稍后再试')
    // 协议版本更新：重新拉取，用户再点一次即可
    if (/协议/.test(formError.value)) loadAgreements()
  } finally {
    submitting.value = false
  }
}

function goLogin() {
  router.push({ path: '/login', query: { phone: form.phone || undefined, redirect: route.query.redirect } })
}
</script>

<template>
  <div class="st-authf">
    <h1 class="st-authf__title">注册账号</h1>
    <p class="st-authf__desc">一个账号可买可卖；邮箱可在登录后的「账号」里绑定。</p>

    <!-- 注册依赖短信验证码。 -->
    <a-alert v-if="!sms.available.value" type="warning" class="st-authf__alert" :show-icon="true">
      {{ SMS_UNAVAILABLE_TEXT }}。已有账号可<button type="button" class="st-link" @click="goLogin">用密码登录</button>。
    </a-alert>
    <a-alert v-if="formError" type="error" class="st-authf__alert" :show-icon="true">
      {{ formError }}<template v-if="existed">，<button type="button" class="st-link" @click="goLogin">去登录</button></template>
    </a-alert>

    <a-form ref="formRef" :model="form" :rules="rules" layout="vertical" @submit="onSubmit">
      <a-form-item field="phone" hide-label>
        <a-input v-model="form.phone" aria-label="手机号" placeholder="手机号" :max-length="14" allow-clear autocomplete="tel">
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
      <a-form-item field="password" hide-label :extra="`选填，可稍后在「账号」中设置；${PASSWORD_HINT}`">
        <a-input-password v-model="form.password" aria-label="设置登录密码（选填）" placeholder="设置登录密码（选填）" autocomplete="new-password">
          <template #prefix><IconLock /></template>
        </a-input-password>
      </a-form-item>
      <!-- 勾选区和重点条款上下排列，确保窄屏也能读到完整摘要。 -->
      <a-form-item hide-label :content-flex="false">
        <a-checkbox v-model="form.agree" class="st-authf__agree">
          我已阅读并同意<button type="button" @click.prevent.stop="view('user_service')">《用户服务协议》</button>和<button type="button" @click.prevent.stop="view('privacy')">《隐私政策》</button>
        </a-checkbox>
        <AgreementSummary kind="register" style="margin-top: 6px" />
      </a-form-item>
      <RegisterExtras v-model:ack="form.ack" />
      <a-button type="primary" html-type="submit" long class="st-authf__submit" :loading="submitting" :disabled="!sms.available.value">注册</a-button>
    </a-form>

    <div class="st-authf__foot">已有账号？<button type="button" @click="goLogin">直接登录</button></div>

    <AgreementModal v-model:visible="viewVisible" :agreement="viewing" ok-text="同意" @ok="form.agree = true" />
  </div>
</template>
