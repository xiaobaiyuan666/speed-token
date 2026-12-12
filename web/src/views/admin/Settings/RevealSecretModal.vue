<script setup lang="ts">
/**
 * 查看已保存的密钥（渠道密钥字段或访问凭证的 Secret）：每次都要当场输入两步验证码，结果只在弹窗里显示 60 秒，关闭即清空。
 * 调用方传 fetcher（拿两步验证码去换明文），这里不关心是哪个接口。
 */
import { onBeforeUnmount, reactive, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { toastErr } from '../admin2/helpers'

export interface RevealTarget {
  title: string
  /** 返回明文；keyId 为 AccessKey ID（访问凭证时给） */
  fetch: (otp: string) => Promise<{ value: string; keyId?: string }>
}

const props = defineProps<{ target: RevealTarget | null }>()
const emit = defineEmits<{ close: [] }>()
const st = reactive({ step: 'otp' as 'otp' | 'show', otp: '', value: '', keyId: '', loading: false })
let timer: ReturnType<typeof setTimeout> | undefined

watch(() => props.target, () => {
  clearTimeout(timer)
  Object.assign(st, { step: 'otp', otp: '', value: '', keyId: '', loading: false })
})
onBeforeUnmount(() => clearTimeout(timer))

function close() {
  clearTimeout(timer)
  Object.assign(st, { step: 'otp', otp: '', value: '', keyId: '' })
  emit('close')
}
async function submit() {
  if (!props.target || !/^\d{6}$/.test(st.otp.trim())) {
    Message.warning('请输入 6 位两步验证码')
    return
  }
  st.loading = true
  try {
    const r = await props.target.fetch(st.otp.trim())
    st.value = r.value
    st.keyId = r.keyId ?? ''
    st.step = 'show'
    timer = setTimeout(close, 60_000)
  } catch (e) {
    toastErr(e)
  } finally {
    st.loading = false
  }
}
async function copy() {
  try {
    await navigator.clipboard.writeText(st.value)
    Message.success('已复制')
  } catch {
    Message.warning('复制失败，请手动选中复制')
  }
}
</script>

<template>
  <a-modal :mask-closable="false" :visible="!!target" :title="target?.title ?? '查看密钥'" :footer="false" :width="480" unmount-on-close @cancel="close">
    <template v-if="st.step === 'otp'">
      <p class="rv-sub">为保护密钥安全，每次查看都需要输入后台登录用的两步验证码，查看记录写入审计日志。</p>
      <a-input v-model="st.otp" placeholder="6 位两步验证码" :max-length="6" allow-clear @press-enter="submit" />
      <div class="rv-actions">
        <a-button @click="close">取消</a-button>
        <a-button type="primary" :loading="st.loading" @click="submit">查看</a-button>
      </div>
    </template>
    <template v-else>
      <dl class="rv-kv">
        <template v-if="st.keyId">
          <dt>AccessKey ID</dt>
          <dd class="rv-mono">{{ st.keyId }}</dd>
          <dt>AccessKey Secret</dt>
        </template>
        <dd><a-textarea :model-value="st.value" readonly :auto-size="{ minRows: 1, maxRows: 8 }" class="rv-mono" /></dd>
      </dl>
      <p class="rv-sub">60 秒后自动关闭。请勿截图或在聊天工具中发送。</p>
      <div class="rv-actions">
        <a-button @click="copy">复制</a-button>
        <a-button type="primary" @click="close">关闭</a-button>
      </div>
    </template>
  </a-modal>
</template>

<style scoped>
.rv-sub { font-size: 12px; color: var(--st-text-3); margin: 0 0 12px; }
.rv-actions { display: flex; justify-content: flex-end; gap: 8px; margin-top: 16px; }
.rv-kv { margin: 0 0 8px; }
.rv-kv dt { font-size: 12px; color: var(--st-text-3); margin-top: 8px; }
.rv-kv dd { margin: 4px 0 0; }
.rv-mono { font-family: var(--st-font-mono, ui-monospace, monospace); word-break: break-all; }
</style>
