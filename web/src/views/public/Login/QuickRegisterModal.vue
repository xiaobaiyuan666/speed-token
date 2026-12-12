<script setup lang="ts">
/**
 * 验证码登录遇到未注册手机号时的当场注册：
 * 弹窗里勾选《用户服务协议》《隐私政策》，用刚才那条登录验证码直接注册（code_purpose=login），不用再收短信、不用设密码。
 * 后端先核对过验证码才让弹出（审查修正）；勾协议期间验证码过期等情况，关掉弹窗回登录页重新获取（弹窗里没有验证码输入框）。
 * 与注册页相同，另加「我已知悉」（RegisterExtras）；done 事件带上勾选结果。
 * 「只用官方直连挂牌」已移出注册，done 里 officialOnly 恒为 false（保留字段，接收方不用改）。
 */
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { AGREEMENT_NAME, getCurrentAgreements, register, type AgreementVersion } from '@/api/auth'
import AgreementModal from './AgreementModal.vue'
import AgreementSummary from '@/components/AgreementSummary.vue'
import { AGREEMENT_SUMMARY_VERSION } from '@/utils/legal'
import RegisterExtras from './RegisterExtras.vue'
import { errMsg } from './helpers'

const props = defineProps<{ phone: string; code: string; inviteCode?: string; remember: boolean }>()
const visible = defineModel<boolean>('visible', { default: false })
const emit = defineEmits<{ done: [opts: { ack: boolean; officialOnly: boolean }]; codeInvalid: [msg: string] }>()

const agree = ref(false)
const ack = ref(false)
const submitting = ref(false)
const error = ref('')
const agreements = ref<AgreementVersion[]>([])
const needed = computed(() => agreements.value.filter((a) => a.kind === 'user_service' || a.kind === 'privacy'))
const viewing = ref<AgreementVersion | null>(null)
const viewVisible = ref(false)

async function load() {
  try {
    agreements.value = (await getCurrentAgreements({ silent: true })) ?? []
  } catch {
    agreements.value = []
  }
}

watch(visible, (v) => {
  if (!v) return
  agree.value = false
  ack.value = false
  error.value = ''
  load()
})

function view(kind: 'user_service' | 'privacy') {
  const a = agreements.value.find((x) => x.kind === kind)
  if (!a) {
    Message.info(`《${AGREEMENT_NAME[kind]}》暂未发布`)
    return
  }
  viewing.value = a
  viewVisible.value = true
}

async function onOk(): Promise<boolean> {
  error.value = ''
  if (!agree.value) {
    error.value = '请先阅读并勾选同意《用户服务协议》和《隐私政策》'
    return false
  }
  submitting.value = true
  try {
    await register(
      {
        phone: props.phone,
        code: props.code,
        code_purpose: 'login',
        agreement_ids: needed.value.map((a) => a.id),
        remember: props.remember,
        invite_code: props.inviteCode,
        summary_version: AGREEMENT_SUMMARY_VERSION, // 签署记录存展示的摘要版本
      },
      { silent: true },
    )
    emit('done', { ack: ack.value, officialOnly: false })
    return true
  } catch (e) {
    error.value = errMsg(e, '注册失败，请稍后再试')
    if (/验证码/.test(error.value)) {
      emit('codeInvalid', error.value)
      return true
    }
    if (/协议/.test(error.value)) load()
    return false
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <a-modal
    v-model:visible="visible"
    title="该手机号未注册"
    :width="440"
    ok-text="同意并注册"
    :ok-loading="submitting"
    :on-before-ok="onOk"
    unmount-on-close
  >
    <p class="qr__lead">使用当前验证码完成注册并登录，无需重新获取验证码。登录密码可稍后在「账号」中设置。</p>
    <a-alert v-if="error" type="error" class="qr__alert" :show-icon="true">{{ error }}</a-alert>
    <a-checkbox v-model="agree" class="qr__agree">
      我已阅读并同意<a @click.prevent.stop="view('user_service')">《用户服务协议》</a>和<a @click.prevent.stop="view('privacy')">《隐私政策》</a>
    </a-checkbox>
    <AgreementSummary kind="register" style="margin-top: 6px" />
    <RegisterExtras v-model:ack="ack" class="qr__extras" />
    <AgreementModal v-model:visible="viewVisible" :agreement="viewing" ok-text="同意" @ok="agree = true" />
  </a-modal>
</template>

<style scoped>
.qr__lead { margin: 0 0 12px; color: var(--st-text-2); font-size: 13px; line-height: 22px; }
.qr__alert { margin-bottom: 12px; }
.qr__extras { margin-top: 8px; }
.qr__agree a { color: var(--st-primary-active); cursor: pointer; }
</style>
