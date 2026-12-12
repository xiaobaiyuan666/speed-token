<script setup lang="ts">
/**
 * 协议正文弹窗：注册页《用户服务协议》《隐私政策》、《卖家服务协议》共用。正文是 Markdown 纯文本，按原样换行显示。
 * 传 summary 时在正文上方显示重点条款提示（签署时调用方把 AGREEMENT_SUMMARY_VERSION 一起提交）。
 */
import { ref, watch } from 'vue'
import { AGREEMENT_NAME, getAgreementContent, type AgreementVersion } from '@/api/auth'
import AgreementSummary from '@/components/AgreementSummary.vue'
import { formatDate } from '@/utils/format'
import type { SummaryKind } from '@/utils/legal'

const props = defineProps<{ agreement: AgreementVersion | null; okText?: string; summary?: SummaryKind }>()
const visible = defineModel<boolean>('visible', { default: false })
const emit = defineEmits<{ ok: [] }>()

const loading = ref(false)
const content = ref<string | null>(null)

watch(
  () => [visible.value, props.agreement?.id] as const,
  async ([v, id]) => {
    if (!v || !props.agreement || !id) return
    loading.value = true
    content.value = null
    try {
      content.value = await getAgreementContent(props.agreement)
    } catch {
      content.value = null
    } finally {
      loading.value = false
    }
  },
)

function onOk() {
  emit('ok')
  visible.value = false
}
</script>

<template>
  <a-modal
    v-model:visible="visible"
    :title="agreement ? `《${AGREEMENT_NAME[agreement.kind]}》` : '协议'"
    :width="640"
    :ok-text="okText || '我已阅读'"
    :hide-cancel="!okText"
    cancel-text="关闭"
    @ok="onOk"
  >
    <a-spin :loading="loading" style="width: 100%">
      <div v-if="agreement" class="agr-meta">版本 {{ agreement.version }} · {{ formatDate(agreement.effective_from) }} 起生效</div>
      <AgreementSummary v-if="summary" :kind="summary" style="margin-bottom: 12px" />
      <div v-if="content" class="agr-body">{{ content }}</div>
      <a-empty v-else-if="!loading" description="协议正文暂未发布，以平台公布的版本为准" />
    </a-spin>
  </a-modal>
</template>

<style scoped>
.agr-meta { font-size: 12px; color: var(--st-text-3); margin-bottom: 12px; }
.agr-body { max-height: 420px; overflow-y: auto; white-space: pre-wrap; font-size: 13px; line-height: 22px; color: var(--st-text-2); }
</style>
