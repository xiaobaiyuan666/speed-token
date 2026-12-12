<script setup lang="ts">
/**
 * 支付宝刷脸（个人实名）：提交实名后打开，或在实名页「继续刷脸」打开。
 * - 电脑：把支付宝身份验证的跳转地址做成二维码（浏览器本地生成，不发给第三方），用支付宝扫一扫、按提示刷脸；
 * - 手机：按钮「去支付宝刷脸」直接打开；
 * - 每 3 秒查一次结果（GET /console/account/kyc/face，后端顺便查支付宝）：通过 → 实名成功；未完成 / 转人工 → 写明原因；
 * - 支付宝分不出「没做完」和「没通过」：发起 30 分钟仍未通过按未完成处理，可重新提交；也可以在这里取消。
 * 关掉弹窗不影响：后台每分钟补查一次，结果用站内信通知；回到实名页可「继续刷脸」。
 */
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import { cancelKycFace, getKycFace, type KycFaceStatus } from '@/api/console/account'
import { useIsMobile } from '@/composables/viewport'
import { errMsg } from '@/views/public/Login/helpers'

const props = defineProps<{ visible: boolean; initialUrl?: string }>()
const emit = defineEmits<{ 'update:visible': [boolean]; finished: [KycFaceStatus['status']] }>()

const mobile = useIsMobile()
const st = ref<KycFaceStatus | null>(null)
const url = ref('')
const qr = ref('')
const qrError = ref(false)
const loadError = ref('')
const cancelling = ref(false)
const now = ref(Date.now())
let timer: ReturnType<typeof setInterval> | null = null
let ticker: ReturnType<typeof setInterval> | null = null
let busy = false

const state = computed(() => st.value?.face?.state ?? 'pending')
const done = computed(() => st.value !== null && (st.value.status === 'approved' || state.value !== 'pending'))
const leftText = computed(() => {
  const exp = st.value?.face?.expires_at
  if (!exp) return ''
  const s = Math.max(0, Math.floor((Date.parse(exp) - now.value) / 1000))
  return `${Math.floor(s / 60)} 分 ${String(s % 60).padStart(2, '0')} 秒`
})

async function poll() {
  if (busy) return
  busy = true
  try {
    const r = await getKycFace({ silent: true })
    st.value = r
    loadError.value = ''
    if (r.url) url.value = r.url
    if (r.status === 'approved' || r.face?.state !== 'pending') {
      stop()
      emit('finished', r.status)
    }
  } catch (e) {
    loadError.value = errMsg(e, '查询刷脸结果失败，稍后自动重试')
  } finally {
    busy = false
  }
}

function start() {
  stop()
  st.value = null
  url.value = props.initialUrl ?? ''
  void poll()
  timer = setInterval(() => void poll(), 3000)
  ticker = setInterval(() => (now.value = Date.now()), 1000)
}
function stop() {
  if (timer) clearInterval(timer)
  if (ticker) clearInterval(ticker)
  timer = ticker = null
}
watch(
  () => props.visible,
  (v) => (v ? start() : stop()),
  { immediate: true },
)
onBeforeUnmount(stop)

let qrSeq = 0
watch(
  [url, mobile],
  async ([u, m]) => {
    const seq = ++qrSeq
    qr.value = ''
    qrError.value = false
    if (!u || m) return
    try {
      const QRCode = (await import('qrcode')).default
      const data = await QRCode.toDataURL(u, { errorCorrectionLevel: 'M', margin: 1, width: 220 })
      if (seq === qrSeq) qr.value = data
    } catch {
      if (seq === qrSeq) qrError.value = true
    }
  },
  { immediate: true },
)

function openAlipay() {
  if (url.value) window.location.href = url.value
}

function close() {
  emit('update:visible', false)
}

function onCancel() {
  Modal.confirm({
    title: '取消刷脸验证',
    content: '取消后这次实名申请作废，可以重新提交。每天最多发起 3 次。',
    okText: '取消刷脸',
    onBeforeOk: async () => {
      cancelling.value = true
      try {
        await cancelKycFace({ silent: true })
        stop()
        Message.info('已取消，可重新提交实名')
        emit('finished', 'rejected')
        close()
        return true
      } catch (e) {
        Message.error(errMsg(e, '取消失败，请稍后再试'))
        return false
      } finally {
        cancelling.value = false
      }
    },
  })
}
</script>

<template>
  <a-modal :visible="visible" title="支付宝刷脸验证" :width="440" :footer="false" :mask-closable="false" unmount-on-close @cancel="close">
    <div class="fv">
      <template v-if="!done">
        <p class="fv__lead">为确认是你本人，请用<b>支付宝</b>完成刷脸。完成后本页自动更新，一般 1 分钟内。</p>
        <div v-if="!mobile" class="fv__qr">
          <img v-if="qr" :src="qr" alt="支付宝刷脸二维码" />
          <span v-else-if="qrError" class="fv__muted">二维码生成失败，请用手机打开本页面</span>
          <span v-else class="fv__muted">正在生成二维码…</span>
        </div>
        <p v-if="!mobile" class="fv__step">打开支付宝 App →「扫一扫」→ 按提示刷脸</p>
        <a-button v-else type="primary" long size="large" :disabled="!url" @click="openAlipay">去支付宝刷脸</a-button>
        <p class="fv__muted">
          <template v-if="leftText">剩余 {{ leftText }}；</template>超过 30 分钟未完成，这次申请作废，可重新提交。
          <template v-if="st">今天还能发起 {{ st.remaining_today }} 次。</template>
        </p>
        <p v-if="loadError" class="fv__err">{{ loadError }}</p>
        <div class="fv__foot">
          <a-button size="small" :loading="cancelling" @click="onCancel">取消刷脸</a-button>
          <a-button size="small" type="text" @click="close">稍后再刷（结果会发站内信）</a-button>
        </div>
      </template>
      <template v-else>
        <a-result v-if="st?.status === 'approved'" status="success" title="实名认证已通过" subtitle="支付宝已确认是你本人。">
          <template #extra><a-button type="primary" @click="close">完成</a-button></template>
        </a-result>
        <a-result v-else-if="state === 'unavailable'" status="warning" title="已转人工审核" subtitle="支付宝身份验证暂时不可用，你的申请已转人工审核，约 1 个工作日。">
          <template #extra><a-button type="primary" @click="close">知道了</a-button></template>
        </a-result>
        <a-result v-else status="info" title="这次没有完成刷脸" :subtitle="st?.opinion || '可以重新提交实名后再刷一次。'">
          <template #extra><a-button type="primary" @click="close">知道了</a-button></template>
        </a-result>
      </template>
    </div>
  </a-modal>
</template>

<style scoped>
.fv { display: flex; flex-direction: column; align-items: center; gap: 10px; text-align: center; }
.fv__lead { margin: 0; font-size: 14px; color: var(--st-text-1); }
.fv__qr { width: 224px; height: 224px; border: 1px solid var(--st-table-line); border-radius: 8px; display: flex; align-items: center; justify-content: center; }
.fv__qr img { display: block; width: 220px; height: 220px; }
.fv__step { margin: 0; font-size: 13px; color: var(--st-text-2); }
.fv__muted { margin: 0; font-size: 12px; color: var(--st-text-3); }
.fv__err { margin: 0; font-size: 12px; color: var(--st-danger); }
.fv__foot { display: flex; gap: 8px; justify-content: center; margin-top: 4px; }
</style>
