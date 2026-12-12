<script setup lang="ts">
/**
 * 批量操作的二次确认与结果（方案 T-O9）：确认页写明影响几条、资金类显示合计金额；提交后逐条显示结果（失败的写原因），
 * 关闭后由调用方刷新列表。submit 收到说明文字，返回后端的逐条结果；整批被拒（超线、金额变了等）时由接口默认弹出中文提示，弹窗不关。
 */
import { computed, ref, watch } from 'vue'
import Money from './Money.vue'
import type { BatchResult } from '@/api/admin/batch'

const props = withDefaults(
  defineProps<{
    visible: boolean
    title: string
    count: number
    tip?: string
    /** 资金类：合计金额（微元），确认页醒目显示 */
    totalMicros?: number | null
    noteLabel?: string
    noteRequired?: boolean
    /** 说明最少几个字（与后端一致） */
    noteMin?: number
    noteDefault?: string
    okText?: string
    danger?: boolean
    /** id → 给人看的名称（结果列表里显示） */
    names?: Record<string, string>
    submit: (note: string) => Promise<BatchResult>
  }>(),
  { noteLabel: '说明', noteRequired: false, noteMin: 0, noteDefault: '', okText: '确认', danger: false },
)
const emit = defineEmits<{ 'update:visible': [boolean]; done: [BatchResult] }>()

const note = ref('')
const error = ref('')
const loading = ref(false)
const result = ref<BatchResult | null>(null)
watch(
  () => props.visible,
  (v) => {
    if (v) {
      note.value = props.noteDefault
      error.value = ''
      result.value = null
    }
  },
)
const failed = computed(() => result.value?.items.filter((x) => !x.ok) ?? [])

async function onOk() {
  if (result.value) {
    emit('update:visible', false)
    return true
  }
  const t = note.value.trim()
  if ((props.noteRequired || props.noteMin > 0) && t.length < Math.max(1, props.noteMin)) {
    error.value = props.noteMin > 1 ? `请填写${props.noteLabel}（至少 ${props.noteMin} 个字）` : `请填写${props.noteLabel}`
    return false
  }
  loading.value = true
  try {
    result.value = await props.submit(t)
    emit('done', result.value)
  } catch {
    /* 接口层已弹出提示 */
  } finally {
    loading.value = false
  }
  return false
}
</script>

<template>
  <a-modal
    :visible="visible"
    :title="title"
    :width="560"
    :mask-closable="false"
    :ok-text="result ? '关闭' : okText"
    :ok-loading="loading"
    :hide-cancel="!!result"
    :ok-button-props="danger && !result ? { status: 'danger' } : undefined"
    :on-before-ok="onOk"
    unmount-on-close
    @cancel="emit('update:visible', false)"
  >
    <template v-if="!result">
      <div class="bm-sum">
        将处理 <strong class="st-num">{{ count }}</strong> 条
        <template v-if="totalMicros !== undefined && totalMicros !== null">，合计 <strong><Money :value="totalMicros" /></strong></template>
      </div>
      <a-alert v-if="tip" :type="danger ? 'warning' : 'info'" class="bm-tip">{{ tip }}</a-alert>
      <a-form layout="vertical" :model="{}">
        <a-form-item :label="noteLabel" :required="noteRequired || noteMin > 0" :validate-status="error ? 'error' : undefined" :help="error || undefined">
          <a-textarea v-model="note" :max-length="500" show-word-limit :auto-size="{ minRows: 2, maxRows: 5 }" @input="error = ''" />
        </a-form-item>
      </a-form>
    </template>
    <template v-else>
      <a-alert :type="result.failed ? 'warning' : 'success'" class="bm-tip">
        成功 {{ result.ok }} 条<template v-if="result.failed">，失败 {{ result.failed }} 条（下面写了原因，可逐条处理）</template>
      </a-alert>
      <div v-for="x in failed" :key="x.id" class="bm-fail">
        <span class="st-num">{{ names?.[x.id] || x.id }}</span>：{{ x.message || x.code }}
      </div>
    </template>
  </a-modal>
</template>

<style scoped>
.bm-sum { margin-bottom: 12px; font-size: 14px; }
.bm-tip { margin-bottom: 12px; }
.bm-fail { font-size: 13px; color: var(--st-text-2); margin: 4px 0; word-break: break-all; }
</style>
