<script setup lang="ts">
/**
 * 公共原因弹窗（04 §公共交互约定）：驳回、暂停、复核、改判等「填原因 / 写意见」统一用这一个。
 * <ReasonModal v-model:visible="v" title="驳回" label="驳回原因" :quick="[...]" :min-length="2" :submit="async (reason) => {...}" danger />
 * - 快捷原因（quick）：点一下填进输入框（已有内容时用「；」追加），填进去后可以继续改。
 * - 原因类别（options）：先选一个类别，提交时拼成「类别：说明」（说明可不填时只交类别）。
 * - 最少字数（min-length，默认 1，即必填时不能为空）、最多字数（max-length，默认 500）可配；按字符计数（中文、表情各算一个）。
 * - 审核类（audit）：未传 placeholder 时占位为「请填写原因，将写入审计日志」。
 * - 预填（initial）：打开时输入框里先放一段常用说明，比如「维持系统结论」。
 * - 错误显示在输入框下方；点遮罩不关闭，只能点取消或右上角关闭。
 * - 提交函数 submit / action 二选一（旧的两个 ReasonModal 的写法都兼容）；抛错时弹窗不关、错误由 http 层或调用方提示；成功后关闭并 emit done。
 */
import { computed, ref, watch } from 'vue'
import { reasonError, appendQuick, composeReason, reasonPlaceholder } from './reason-modal'

const props = withDefaults(
  defineProps<{
    visible: boolean
    title: string
    /** 弹窗正文顶部的说明（后果提示） */
    tip?: string
    label?: string
    placeholder?: string
    /** 审核类操作：默认占位提示「将写入审计日志」 */
    audit?: boolean
    okText?: string
    danger?: boolean
    /** 是否必填，默认 true */
    required?: boolean
    /** 最少字数，默认 1 */
    minLength?: number
    maxLength?: number
    /** 快捷原因：点一下填进输入框，可再改 */
    quick?: string[]
    /** 原因类别：单选，提交时拼成「类别：说明」 */
    options?: string[]
    /** 打开时预填的说明 */
    initial?: string
    width?: number
    submit?: (reason: string) => Promise<unknown>
    action?: (reason: string) => Promise<unknown>
  }>(),
  { label: '原因', okText: '确认', danger: false, audit: false, required: true, minLength: 1, maxLength: 500, initial: '', width: 520 },
)
const emit = defineEmits<{ 'update:visible': [boolean]; done: [] }>()

const text = ref('')
const option = ref('')
const loading = ref(false)
const touched = ref(false)

watch(
  () => props.visible,
  (v) => {
    if (v) {
      text.value = props.initial
      option.value = props.options?.[0] ?? ''
      touched.value = false
    }
  },
  { immediate: true },
)

const error = computed(() => reasonError(text.value, { label: props.label, required: props.required, minLength: props.minLength, maxLength: props.maxLength }))

function addQuick(q: string) {
  text.value = appendQuick(text.value, q)
}

async function onOk() {
  touched.value = true
  if (error.value) return false
  const fn = props.submit ?? props.action
  if (!fn) return false
  loading.value = true
  try {
    await fn(composeReason(option.value, text.value, !!props.options?.length))
    emit('update:visible', false)
    emit('done')
  } catch {
    /* 错误已由 http 层或调用方提示，弹窗保持打开 */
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
    :width="width"
    :ok-text="okText"
    :ok-loading="loading"
    :ok-button-props="danger ? { status: 'danger' } : undefined"
    :mask-closable="false"
    :on-before-ok="onOk"
    unmount-on-close
    @cancel="emit('update:visible', false)"
  >
    <a-alert v-if="tip" :type="danger ? 'warning' : 'info'" class="rm-tip">{{ tip }}</a-alert>
    <slot />
    <a-form layout="vertical" :model="{}">
      <a-form-item v-if="options?.length" label="原因类别" required>
        <a-radio-group v-model="option" type="button">
          <a-radio v-for="o in options" :key="o" :value="o">{{ o }}</a-radio>
        </a-radio-group>
      </a-form-item>
      <a-form-item :label="label" :required="required" :validate-status="touched && error ? 'error' : undefined" :help="touched && error ? error : undefined">
        <a-textarea v-model="text" :placeholder="reasonPlaceholder(label, placeholder, audit)" :max-length="maxLength" show-word-limit :auto-size="{ minRows: 3, maxRows: 6 }" />
      </a-form-item>
    </a-form>
    <div v-if="quick?.length" class="rm-quick">
      <span class="rm-quick__label">快捷原因：</span>
      <a-tag v-for="q in quick" :key="q" checkable class="rm-quick__tag" @check="addQuick(q)">{{ q }}</a-tag>
    </div>
  </a-modal>
</template>

<style scoped>
.rm-tip { margin-bottom: 12px; }
.rm-quick { display: flex; flex-wrap: wrap; align-items: center; gap: 6px; margin-top: -8px; }
.rm-quick__label { font-size: 12px; color: var(--st-text-3); }
.rm-quick__tag { cursor: pointer; }
</style>
