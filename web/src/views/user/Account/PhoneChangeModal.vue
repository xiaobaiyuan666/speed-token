<script setup lang="ts">
/**
 * 更换手机号：新手机号 + 验证码 + 登录密码。
 * 没设过登录密码的账号先引导去设密码（换号的常见原因是旧号收不到短信，所以不走旧号验证码，用密码核对本人）。
 * 接口：POST /api/console/account/phone/code、POST /api/console/account/phone（server/internal/account/phone.go）。
 */
import { onBeforeUnmount, reactive, ref } from 'vue'
import { Message, type FormInstance } from '@arco-design/web-vue'
import { changePhone, sendPhoneChangeCode, type Account } from '@/api/console/account'
import { useSessionStore } from '@/stores/session'
import { codeRule, errMsg, normPhone, phoneRule } from '@/views/public/Login/helpers'

const props = defineProps<{ account: Account | null }>()
const visible = defineModel<boolean>('visible', { required: true })
const emit = defineEmits<{ updated: [Account]; setPassword: [] }>()
const session = useSessionStore()

const formRef = ref<FormInstance>()
const form = reactive({ phone: '', code: '', password: '' })
const formError = ref('')
const saving = ref(false)
const sending = ref(false)
const left = ref(0)
let timer: ReturnType<typeof setInterval> | null = null

const rules = {
  phone: [phoneRule],
  code: [codeRule],
  // 与手机号、验证码一样用校验函数（不带 required 星号），三项样式一致
  password: [{ validator: (v: string | undefined, cb: (e?: string) => void) => (v ? cb() : cb('请输入登录密码')) }],
}

function reset() {
  form.phone = form.code = form.password = ''
  formError.value = ''
  formRef.value?.clearValidate()
}

async function sendCode() {
  if (left.value > 0 || sending.value) return
  const err = await formRef.value?.validateField('phone')
  if (err) return
  sending.value = true
  formError.value = ''
  try {
    const r = await sendPhoneChangeCode(normPhone(form.phone), { silent: true })
    left.value = r?.resend_after || 60
    if (timer) clearInterval(timer)
    timer = setInterval(() => {
      left.value -= 1
      if (left.value <= 0 && timer) {
        clearInterval(timer)
        timer = null
      }
    }, 1000)
    Message.success('验证码已发送到新手机号')
  } catch (e) {
    formError.value = errMsg(e, '验证码发送失败，请稍后再试')
  } finally {
    sending.value = false
  }
}
onBeforeUnmount(() => timer && clearInterval(timer))

async function onOk(): Promise<boolean> {
  const err = await formRef.value?.validate()
  if (err) return false
  saving.value = true
  formError.value = ''
  try {
    const a = await changePhone({ new_phone: normPhone(form.phone), code: form.code.trim(), password: form.password }, { silent: true })
    session.setAccount(a)
    emit('updated', a)
    Message.success('手机号已更换，以后请用新手机号登录；其他设备需要重新登录')
    return true
  } catch (e) {
    formError.value = errMsg(e, '更换失败，请稍后再试')
    return false
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <a-modal
    v-model:visible="visible"
    title="更换手机号"
    :width="520"
    :ok-loading="saving"
    ok-text="确认更换"
    :footer="props.account?.has_password !== false"
    :on-before-ok="onOk"
    unmount-on-close
    @open="reset"
  >
    <template v-if="props.account?.has_password === false">
      <p class="pc__p">更换手机号需要先核对登录密码。你的账号还没有设置登录密码，请先设置。</p>
      <div class="pc__foot"><a-button type="primary" @click="emit('setPassword')">去设置登录密码</a-button></div>
    </template>
    <template v-else>
      <a-alert v-if="formError" type="error" style="margin-bottom: 16px">{{ formError }}</a-alert>
      <p class="pc__p">当前手机号 <span class="st-num">{{ props.account?.phone }}</span>。更换后用新手机号登录，账号、余额、挂牌与实名信息都不变。</p>
      <a-form ref="formRef" :model="form" :rules="rules" layout="vertical">
        <a-form-item field="phone" label="新手机号">
          <a-input v-model="form.phone" :max-length="11" placeholder="11 位手机号" />
        </a-form-item>
        <a-form-item field="code" label="新手机号收到的验证码">
          <a-input v-model="form.code" :max-length="8" placeholder="短信验证码">
            <template #append>
              <a-link :disabled="left > 0 || sending" @click="sendCode">{{ left > 0 ? `${left} 秒后重发` : '获取验证码' }}</a-link>
            </template>
          </a-input>
        </a-form-item>
        <a-form-item field="password" label="登录密码" extra="用于核对是你本人操作">
          <a-input-password v-model="form.password" autocomplete="current-password" />
        </a-form-item>
      </a-form>
      <div class="pc__note">更换后其他设备需要重新登录。忘记登录密码可先退出，在登录页「忘记密码」用当前手机号重置；旧手机号已停用又忘记密码的，请联系平台客服处理。</div>
    </template>
  </a-modal>
</template>

<style scoped>
.pc__p { margin: 0 0 14px; font-size: 13px; color: var(--st-text-2); line-height: 1.6; }
.pc__foot { display: flex; justify-content: flex-end; }
.pc__note { font-size: 12px; color: var(--st-text-3); }
</style>
