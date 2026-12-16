<script setup lang="ts">
import { onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import { useRoute } from 'vue-router'
import { http } from '@/api/http'
import { setVerificationDialog, type VerificationDialog } from '@/api/deviceVerification'

const route = useRoute()
const dialog = shallowRef<VerificationDialog | null>(null)
const code = ref('')
const error = ref('')
const sent = ref(false)
const sending = ref(false)
const saving = ref(false)
const left = ref(0)
let timer: ReturnType<typeof setInterval> | undefined

setVerificationDialog((next) => {
  clearInterval(timer)
  code.value = error.value = ''
  sent.value = sending.value = saving.value = false
  left.value = 0
  dialog.value = next
})
watch(() => route.fullPath, () => dialog.value?.cancel())
onBeforeUnmount(() => {
  clearInterval(timer)
  setVerificationDialog(null)
})

async function send() {
  const current = dialog.value
  if (!current || left.value || sending.value || saving.value) return
  sending.value = true
  error.value = ''
  try {
    await http.post('/console/account/verification-code', { purpose: current.purpose }, { silent: true })
    if (current !== dialog.value) return
    sent.value = true
    left.value = 60
    timer = setInterval(() => {
      if (--left.value <= 0) clearInterval(timer)
    }, 1000)
  } catch (e) {
    if (current === dialog.value) error.value = e instanceof Error ? e.message : '验证码发送失败，请稍后重试'
  } finally {
    if (current === dialog.value) sending.value = false
  }
}

async function submit() {
  const current = dialog.value
  if (!current || saving.value || sending.value) return
  if (!/^\d{6}$/.test(code.value.trim())) {
    error.value = '请输入 6 位短信验证码'
    return
  }
  saving.value = true
  const message = await current.submit(code.value.trim())
  if (current === dialog.value) {
    error.value = message
    saving.value = false
  }
}
</script>

<template>
  <a-modal
    :visible="!!dialog"
    title="新设备验证"
    width="min(420px, 92vw)"
    :mask-closable="false"
    :closable="!saving"
    :esc-to-close="!saving"
    unmount-on-close
    @cancel="dialog?.cancel()"
  >
    <p class="device-note">首次在此设备登录后的 24 小时内，{{ dialog?.purpose === 'verify_key' ? '创建 API Key' : '更改通知邮箱' }}需验证已绑定的手机号。</p>
    <a-input
      v-model="code"
      :max-length="6"
      inputmode="numeric"
      autocomplete="one-time-code"
      placeholder="6 位短信验证码"
      :disabled="saving"
      @press-enter="submit"
    >
      <template #append>
        <a-link :disabled="!!left || sending || saving" @click="send">{{ left ? left + ' 秒后重发' : sending ? '发送中' : '获取验证码' }}</a-link>
      </template>
    </a-input>
    <p v-if="error" class="device-error" role="alert">{{ error }}</p>
    <p v-else-if="sent" class="device-sent" role="status">验证码已发送到已绑定的手机号。</p>
    <template #footer>
      <a-button :disabled="saving" @click="dialog?.cancel()">取消</a-button>
      <a-button type="primary" :loading="saving" :disabled="sending || code.length !== 6" @click="submit">验证并继续</a-button>
    </template>
  </a-modal>
</template>

<style scoped>
.device-note { margin: 0 0 16px; color: var(--st-text-2); line-height: 1.7; }
.device-error, .device-sent { margin: 8px 0 0; font-size: 13px; color: var(--st-text-3); }
.device-error { color: rgb(var(--danger-6)); }
</style>
