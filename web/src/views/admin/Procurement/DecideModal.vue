<script setup lang="ts">
/**
 * 审批弹窗：通过 / 退回（驳回）二选一 + 意见。退回、驳回必须写原因（后端同样校验）。
 * submit 抛错时弹窗不关闭（错误提示由 submit 负责）。
 */
import { ref, watch } from 'vue'

const props = withDefaults(
  defineProps<{
    visible: boolean
    title: string
    tip?: string
    approveText?: string
    rejectText?: string
    requiredNoteLength?: number
    submit: (approve: boolean, note: string) => Promise<unknown>
    /** 打开时预填的意见（系统预检 / 核对清单全部通过时的建议意见） */
    defaultNote?: string
  }>(),
  { approveText: '通过', rejectText: '退回修改' },
)
const emit = defineEmits<{ 'update:visible': [boolean] }>()

const approve = ref(true)
const note = ref('')
const error = ref('')
const loading = ref(false)

watch(
  () => props.visible,
  (v) => {
    if (v) {
      approve.value = true
      note.value = props.defaultNote ?? ''
      error.value = ''
    }
  },
)

async function onOk() {
  if (loading.value) return false
  const t = note.value.trim()
  if (approve.value && props.requiredNoteLength && [...t].length < props.requiredNoteLength) {
    error.value = `请写明继续采购的理由，至少 ${props.requiredNoteLength} 个字`
    return false
  }
  if (!approve.value && !t) {
    error.value = `${props.rejectText}请写明原因`
    return false
  }
  loading.value = true
  try {
    await props.submit(approve.value, t)
    emit('update:visible', false)
    return true
  } catch {
    return false
  } finally {
    loading.value = false
  }
}
</script>

<template>
  <a-modal :mask-closable="false"
    :visible="visible"
    :title="title"
    width="min(560px, 100vw)"
    :ok-text="approve ? approveText : rejectText"
    :ok-loading="loading"
    :ok-button-props="approve ? undefined : { status: 'danger' }"
    :on-before-ok="onOk"
    unmount-on-close
    @cancel="!loading && emit('update:visible', false)"
  >
    <a-alert v-if="tip" class="dm-tip">{{ tip }}</a-alert>
    <slot />
    <a-form layout="vertical" :model="{}">
      <a-form-item label="结论" required>
        <a-radio-group v-model="approve" type="button" @change="error = ''">
          <a-radio :value="true">{{ approveText }}</a-radio>
          <a-radio :value="false">{{ rejectText }}</a-radio>
        </a-radio-group>
      </a-form-item>
      <a-form-item :label="approve ? requiredNoteLength ? '审批意见' : '意见（选填）' : '原因'" :required="!approve || !!requiredNoteLength" :validate-status="error ? 'error' : undefined" :help="error || undefined">
        <a-textarea v-model="note" :max-length="500" show-word-limit :auto-size="{ minRows: 3, maxRows: 6 }" @input="error = ''" />
      </a-form-item>
    </a-form>
  </a-modal>
</template>

<style scoped>
.dm-tip { margin-bottom: 12px; }
</style>
