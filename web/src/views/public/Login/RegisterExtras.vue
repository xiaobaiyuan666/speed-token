<script setup lang="ts">
/**
 * 注册页与登录页当场注册弹窗共用的两项勾选 + 提示：
 * - 「我已知悉」+ 后台下发的 relay_privacy 正式文案原文（与提示条同源、同版本，不另写摘要）；默认不勾，不和协议勾选合并；
 * - 「我已知悉」默认只显示正式文案的首句，点「展开全文」看全文；文案本身不改、不另写摘要；
 * - 「只用官方直连挂牌」已移出注册：注册时多数人看不懂这一项，全站没有官方直连挂牌时勾上还会让首调全部失败；
 *   需要时在快速开始页（当前 Key 的开关）或 API Key 页的「来源偏好」设置；
 * - 一行小字说明勾「我已知悉」后注册完成即建一把 API Key；体验额度打开时加一句「新用户送 ¥x 体验额度，可用于平台自营模型」。
 * 中转隐私披露位置包括注册页。
 */
import { GIFT_TERMS } from '@/utils/legal' // 赠送余额「只能用于自营、不可退、不可提现、不可转让」
import { computed, onMounted, ref } from 'vue'
import { getTrialCredit } from '@/api/auth'
import { usePrivacyNotice } from '@/views/public/Hall/shared'
import { formatMoney } from '@/utils/format'

const ack = defineModel<boolean>('ack', { default: false })

const { text } = usePrivacyNotice()
/** 首句（到第一个句号为止）；只有一句时不显示「展开全文」 */
const head = computed(() => {
  const t = text.value || ''
  const i = t.indexOf('。')
  return i >= 0 && i < t.length - 1 ? t.slice(0, i + 1) : t
})
const hasMore = computed(() => head.value.length < (text.value || '').length)
const expanded = ref(false)
const trial = ref(0)
onMounted(async () => {
  try {
    trial.value = (await getTrialCredit()).amount_micros || 0
  } catch {
    trial.value = 0
  }
})
</script>

<template>
  <div class="rx">
    <a-checkbox v-model="ack" class="rx__item">
      <span class="rx__label">我已知悉：</span><span class="rx__notice">{{ expanded || !hasMore ? text : head }}</span>
      <a v-if="hasMore" class="rx__more" @click.prevent.stop="expanded = !expanded">{{ expanded ? '收起' : '展开全文' }}</a>
    </a-checkbox>
    <p class="rx__hint">勾选「我已知悉」后，注册完成将自动创建一个 API Key。</p>
    <p v-if="trial > 0" class="rx__gift">新用户送 {{ formatMoney(trial) }} 体验额度，{{ GIFT_TERMS }}</p>
  </div>
</template>

<style scoped>
.rx { display: flex; flex-direction: column; gap: 6px; margin: 2px 0 12px; }
.rx__item { align-items: flex-start; }
.rx__item :deep(.arco-checkbox-label) { font-size: 12px; line-height: 18px; color: var(--st-text-2); white-space: normal; }
.rx__label { font-weight: 500; color: var(--st-text-1); }
.rx__notice { color: var(--st-text-2); }
.rx__hint { margin: 0; font-size: 12px; color: var(--st-text-3); }
.rx__more { margin-left: 4px; color: var(--st-primary-active); cursor: pointer; white-space: nowrap; }
.rx__gift { margin: 0; font-size: 12px; color: var(--st-success); }
</style>
