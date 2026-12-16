<script setup lang="ts">
import { ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { addPauseNote, type SellerListing } from '@/api/console/sell-listings'
import type { UploadedFile } from '@/api/console/files'
import EvidenceUpload from '../Disputes/EvidenceUpload.vue'

const target = defineModel<SellerListing | null>({ required: true })
const emit = defineEmits<{ done: [] }>()
const text = ref('')
const files = ref<UploadedFile[]>([])
const saving = ref(false)
watch(target, () => {
  text.value = ''
  files.value = []
})
async function submit() {
  const l = target.value
  if (!l) return false
  const note = text.value.trim()
  if ([...note].length < 5) {
    Message.warning('请至少写 5 个字说明情况')
    return false
  }
  saving.value = true
  try {
    await addPauseNote(l.id, { note, file_keys: files.value.map(f => f.key) })
    Message.success('已提交说明，平台复核时会看到')
    emit('done')
    return true
  } catch {
    return false
  } finally {
    saving.value = false
  }
}
</script>
<template>
  <a-modal :visible="!!target" @update:visible="v => { if (!v) target = null }" :title="'暂停说明 · ' + (target?.model_code ?? '')"
    :ok-loading="saving" :on-before-ok="submit" ok-text="提交" unmount-on-close width="min(520px, 94vw)">
    <a-alert v-if="target?.auto_retest?.note_at" type="warning">再次提交将覆盖这次暂停的原说明和附件，请重新附上需要保留的材料。</a-alert>
    <p>请说明异常原因及已经采取的处理措施。</p>
    <a-textarea v-model="text" :max-length="2000" show-word-limit :auto-size="{ minRows: 4, maxRows: 8 }" />
    <p>可附截图或上游说明，最多 5 个。</p>
    <EvidenceUpload v-model="files" :max="5" />
  </a-modal>
</template>
