<script setup lang="ts">
/** 提交说明材料（第 3 步灰区）：附到进行中的审核单，否则附到暂停中的挂牌。 */
import { ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { submitStatementOfFact, type SellerListing } from '@/api/console/sell-listings'
import { showErr } from './sell-utils'

const props = defineProps<{ listing: Pick<SellerListing, 'id' | 'model_code'> | null }>()
const visible = defineModel<boolean>('visible', { required: true })
const emit = defineEmits<{ done: [] }>()
const text = ref('')
const saving = ref(false)

watch(visible, (v) => v && (text.value = ''))

async function submit(): Promise<boolean> {
  if (!props.listing) return false
  const t = text.value.trim()
  if (t.length < 2) {
    Message.warning('请填写说明（2–2000 字）')
    return false
  }
  saving.value = true
  try {
    await submitStatementOfFact(props.listing.id, { text: t }, { silent: true })
    Message.success('说明材料已提交，运营复核时会看到')
    emit('done')
    return true
  } catch (e) {
    showErr(e)
    return false
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <a-modal v-model:visible="visible" :title="`提交说明材料 · ${listing?.model_code ?? ''}`" :ok-loading="saving" ok-text="提交" :on-before-ok="submit">
    <p class="sm__tip">说明你的接口为什么会出现该结果（如上游网关的计费口径、模型版本），运营复核时会看到。不需要说明货源构成。</p>
    <a-textarea v-model="text" :max-length="2000" show-word-limit :auto-size="{ minRows: 5, maxRows: 10 }" placeholder="说明内容" />
  </a-modal>
</template>

<style scoped>
.sm__tip { font-size: 12px; color: var(--st-text-3); margin: 0 0 8px; }
</style>
