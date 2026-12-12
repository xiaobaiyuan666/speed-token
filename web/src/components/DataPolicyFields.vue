<script setup lang="ts">
/* 上架与编辑挂牌共用的数据政策表单。 */
import { computed } from 'vue'
import { checkPolicyForm, type DataPolicyForm } from '@/utils/datapolicy'

const model = defineModel<DataPolicyForm>({ required: true })
withDefaults(defineProps<{ disabled?: boolean; compact?: boolean }>(), { disabled: false, compact: false })

const error = computed(() => checkPolicyForm(model.value))
const daysDisabled = computed(() => !model.value.retention || model.value.retention === 'none')
</script>

<template>
  <div class="dpf" :class="{ 'is-compact': compact }">
    <label class="dpf__item">
      <span class="dpf__label">是否留存</span>
      <a-select v-model="model.retention" size="small" :disabled="disabled">
        <a-option value="">未声明</a-option>
        <a-option value="none">不留存</a-option>
        <a-option value="temporary">临时留存</a-option>
        <a-option value="stored">长期留存</a-option>
      </a-select>
    </label>
    <label class="dpf__item">
      <span class="dpf__label">留存期（天）</span>
      <a-input-number v-model="model.retention_days" size="small" :min="1" :max="3650" :precision="0" :disabled="disabled || daysDisabled" placeholder="未声明" />
    </label>
    <label class="dpf__item">
      <span class="dpf__label">是否用于训练</span>
      <a-select v-model="model.training" size="small" :disabled="disabled">
        <a-option value="">未声明</a-option>
        <a-option value="no">不用于训练</a-option>
        <a-option value="yes">用于训练</a-option>
      </a-select>
    </label>
    <label class="dpf__item">
      <span class="dpf__label">存储地域</span>
      <a-select v-model="model.region" size="small" :disabled="disabled">
        <a-option value="">未声明</a-option>
        <a-option value="domestic">境内</a-option>
        <a-option value="overseas">境外</a-option>
      </a-select>
    </label>
    <label class="dpf__item dpf__item--wide">
      <span class="dpf__label">政策链接（选填）</span>
      <a-input v-model="model.policy_url" size="small" :disabled="disabled" :max-length="500" placeholder="https://…（如厂商的数据使用政策页）" allow-clear />
    </label>
    <label class="dpf__item dpf__item--wide">
      <span class="dpf__label">补充说明（选填）</span>
      <a-input v-model="model.note" size="small" :disabled="disabled" :max-length="200" placeholder="例如：日志 7 天后自动删除" allow-clear />
    </label>
    <div v-if="error" class="dpf__err">{{ error }}</div>
  </div>
</template>

<style scoped>
.dpf { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 8px 12px; }
.dpf__item { display: flex; flex-direction: column; gap: 4px; min-width: 0; }
.dpf__item--wide { grid-column: span 2; }
.dpf__label { font-size: 12px; color: var(--st-text-3); }
.dpf__err { grid-column: 1 / -1; font-size: 12px; color: var(--st-danger); }
@media (max-width: 700px) {
  .dpf { grid-template-columns: repeat(2, minmax(0, 1fr)); }
}
</style>
