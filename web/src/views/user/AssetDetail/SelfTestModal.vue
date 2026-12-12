<script setup lang="ts">
/**
 * 自测：最小对话测试框。走探针通道，不扣费、不结算，每个挂牌每日有次数上限。
 * 结果只显示成功与否、首字延迟和 token 数。后端同步等最多 30 秒，超时返回 202 + 轮询接口。
 */
import { ref, watch } from 'vue'
import type { SellerListing, SelfTestView } from '@/api/console/sell-listings'
import { getSelfTest, selfTestListing } from '@/api/console/sell-listings'
import { formatLatency, formatNumber } from '@/utils/format'
import { errText } from './sell-utils'

const props = defineProps<{ listing: SellerListing | null }>()
const visible = defineModel<boolean>('visible', { required: true })

const prompt = ref('你好，请用一句话介绍你自己。')
const stream = ref(false)
const running = ref(false)
const view = ref<SelfTestView | null>(null)
const error = ref('')

watch(visible, (v) => {
  if (v) {
    view.value = null
    error.value = ''
  }
})

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms))

async function run() {
  if (!props.listing) return
  running.value = true
  view.value = null
  error.value = ''
  try {
    let v = await selfTestListing(props.listing.id, { prompt: prompt.value.trim(), stream: stream.value }, { silent: true })
    for (let i = 0; i < 30 && v.state !== 'done' && v.state !== 'error'; i++) {
      await sleep(2000)
      if (!visible.value) return
      v = await getSelfTest(props.listing.id, v.id, { silent: true })
    }
    view.value = v
    if (v.state !== 'done' && v.state !== 'error') error.value = '自测还没有结束，请稍后在验真报告里查看'
  } catch (e) {
    error.value = errText(e)
  } finally {
    running.value = false
  }
}
</script>

<template>
  <a-modal v-model:visible="visible" title="自测" :footer="false" width="520px" unmount-on-close>
    <p class="st-muted">
      向该挂牌发送测试请求，不扣费、不结算；每个挂牌每日测试次数有限。
    </p>
    <a-textarea v-model="prompt" :max-length="2000" show-word-limit :auto-size="{ minRows: 3, maxRows: 6 }" placeholder="测试内容" />
    <div class="stm__bar">
      <a-checkbox v-model="stream">流式输出</a-checkbox>
      <a-button type="primary" :loading="running" :disabled="!prompt.trim()" @click="run">发送测试</a-button>
    </div>
    <a-alert v-if="error" type="error" :show-icon="true">{{ error }}</a-alert>
    <div v-if="view?.result" class="stm__res" :class="view.result.ok ? 'is-ok' : 'is-bad'">
      <div class="stm__head">{{ view.result.ok ? '调用成功' : '调用失败' }}<span v-if="!view.result.ok && view.result.reason_text">：{{ view.result.reason_text }}</span></div>
      <a-descriptions :column="2" size="small" bordered>
        <a-descriptions-item label="状态码">{{ view.result.status_code || '—' }}</a-descriptions-item>
        <a-descriptions-item label="首字延迟">{{ formatLatency(view.result.ttft_ms) }}</a-descriptions-item>
        <a-descriptions-item label="输入 token">{{ formatNumber(view.result.input_tokens) }}</a-descriptions-item>
        <a-descriptions-item label="输出 token">{{ formatNumber(view.result.output_tokens) }}</a-descriptions-item>
      </a-descriptions>
    </div>
    <div v-else-if="view && view.state === 'error'" class="stm__res is-bad">自测失败，请稍后重试</div>
  </a-modal>
</template>

<style scoped>
.st-muted { color: var(--st-text-3); font-size: 12px; margin: 0 0 10px; line-height: 1.6; }
.stm__bar { display: flex; justify-content: space-between; align-items: center; margin: 10px 0; }
.stm__res { margin-top: 8px; }
.stm__head { font-weight: 600; margin-bottom: 8px; }
.is-ok .stm__head { color: var(--st-success); }
.is-bad .stm__head, .stm__res.is-bad { color: var(--st-danger); }
</style>
