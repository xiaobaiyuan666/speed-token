<script setup lang="ts">
/**
 * 挂牌选择器（管理端）：按挂牌短码、模型、资产名搜索，选中填挂牌 ID（lst_…）。直接粘贴 lst_… 也能选。
 * <ListingPicker v-model="form.listing_id" />
 */
import { onMounted, ref, watch } from 'vue'
import { getAdminListing, listAdminListings, type AdminListing } from '@/api/admin/reviews'

const props = withDefaults(defineProps<{ modelValue?: string; placeholder?: string; width?: string; disabled?: boolean }>(), {
  modelValue: '',
  placeholder: '搜索挂牌短码或名称',
  width: '100%',
  disabled: false,
})
const emit = defineEmits<{ 'update:modelValue': [string]; change: [string] }>()

const options = ref<AdminListing[]>([])
const loading = ref(false)
const hint = ref('')
let timer: ReturnType<typeof setTimeout> | null = null
let seq = 0

const label = (l: AdminListing) => [l.short_code, l.asset_name, l.model_code].filter(Boolean).join(' · ')

async function search(q: string) {
  const my = ++seq
  q = q.trim()
  hint.value = ''
  if (!q) {
    options.value = []
    return
  }
  loading.value = true
  try {
    if (/^lst_/.test(q)) {
      const l = await getAdminListing(q, { silent: true })
      if (my === seq) options.value = l ? [l] : []
    } else {
      const r = await listAdminListings({ q, tab: 'all', page_size: 10 }, { silent: true })
      if (my === seq) options.value = r.items ?? []
    }
    if (my === seq && !options.value.length) hint.value = '未找到匹配的挂牌'
  } catch {
    if (my === seq) {
      options.value = []
      hint.value = '未找到匹配的挂牌'
    }
  } finally {
    if (my === seq) loading.value = false
  }
}
function onSearch(q: string) {
  if (timer) clearTimeout(timer)
  timer = setTimeout(() => search(q), 300)
}
function onChange(v: unknown) {
  const s = typeof v === 'string' ? v : ''
  emit('update:modelValue', s)
  emit('change', s)
}
// 已有值（地址栏带来的、父组件预填的）没有对应选项时查一次，显示短码而不是 ID
async function ensureLabel(v: string) {
  if (!v || options.value.some((o) => o.id === v)) return
  try {
    const l = await getAdminListing(v, { silent: true })
    if (props.modelValue === v && l) options.value = [l]
  } catch {
    /* 显示 ID 本身 */
  }
}
watch(() => props.modelValue, (v) => ensureLabel(v))
onMounted(() => ensureLabel(props.modelValue))
</script>

<template>
  <a-select
    :model-value="modelValue || undefined"
    :placeholder="placeholder"
    :loading="loading"
    :disabled="disabled"
    :filter-option="false"
    :style="{ width }"
    allow-search
    allow-clear
    :options="options.map((l) => ({ value: l.id, label: label(l) }))"
    @search="onSearch"
    @change="onChange"
    @clear="onChange('')"
  >
    <template #empty>
      <div class="lp-hint">{{ hint || '输入挂牌短码、模型或资产名称搜索' }}</div>
    </template>
  </a-select>
</template>

<style scoped>
.lp-hint { padding: 8px 12px; font-size: 12px; color: var(--st-text-3); }
</style>
