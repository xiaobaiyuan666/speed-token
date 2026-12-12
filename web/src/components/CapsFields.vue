<script setup lang="ts">
/* 上架与编辑挂牌共用的能力声明表单。 */
import { computed } from 'vue'
import { CAP_LABELS, checkCapsForm, type CapsForm } from '@/utils/caps'

const model = defineModel<CapsForm>({ required: true })
const props = withDefaults(defineProps<{ disabled?: boolean; embed?: boolean; catalogCtx?: number | null }>(), {
  disabled: false,
  embed: false,
  catalogCtx: null,
})
const error = computed(() => checkCapsForm(model.value, { catalogCtx: props.catalogCtx, embed: props.embed }))
</script>

<template>
  <div class="capf">
    <div v-if="!embed" class="capf__checks">
      <a-checkbox v-model="model.tools" :disabled="disabled">{{ CAP_LABELS.tools }}</a-checkbox>
      <a-checkbox v-model="model.vision" :disabled="disabled">{{ CAP_LABELS.vision }}</a-checkbox>
      <a-checkbox v-model="model.json_mode" :disabled="disabled">{{ CAP_LABELS.json_mode }}</a-checkbox>
    </div>
    <div class="capf__nums">
      <label class="capf__item">
        <span class="capf__label">上下文长度（token）</span>
        <a-input v-model="model.context" size="small" :disabled="disabled" :placeholder="catalogCtx ? `不承诺（目录 ${catalogCtx.toLocaleString('en-US')}）` : '不承诺，如 128K'" allow-clear />
      </label>
      <template v-if="!embed">
        <label class="capf__item">
          <span class="capf__label">最大输出（token）</span>
          <a-input v-model="model.maxOut" size="small" :disabled="disabled" placeholder="不承诺，如 8192" allow-clear />
        </label>
        <label class="capf__item">
          <span class="capf__label">目标首字延迟 P50（毫秒）</span>
          <a-input v-model="model.ttft" size="small" :disabled="disabled" placeholder="不承诺，如 800" allow-clear />
        </label>
      </template>
    </div>
    <div v-if="error" class="capf__err">{{ error }}</div>
  </div>
</template>

<style scoped>
.capf { display: flex; flex-direction: column; gap: 8px; }
.capf__checks { display: flex; flex-wrap: wrap; gap: 4px 16px; }
.capf__nums { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 8px 12px; }
.capf__item { display: flex; flex-direction: column; gap: 4px; min-width: 0; }
.capf__label { font-size: 12px; color: var(--st-text-2); }
.capf__err { font-size: 12px; color: rgb(var(--danger-6)); }
@media (max-width: 640px) {
  .capf__nums { grid-template-columns: 1fr; }
}
</style>
