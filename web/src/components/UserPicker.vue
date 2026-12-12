<script setup lang="ts">
/**
 * 用户选择器（方案 T-O10）：管理页按买家 / 卖家 / 供应商筛选时，按手机号、尾号 4 位、昵称、企业名搜，选中填用户 ID（usr_…）。
 * <UserPicker v-model="filters.seller_id" query-key="seller_id" placeholder="卖家" />
 * - query-key：筛选写进地址栏（选中写入、清空删掉）；进页面时地址栏里有这个参数、而绑定值为空的，先用地址栏的值（在父组件 onMounted 之前生效）。
 * - 直接粘贴 usr_… 也能选；接口只返回脱敏手机号，不返回个人实名姓名。
 */
import { onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { pickUsers, type PickedUser } from '@/api/admin/userpick'
import { queryStr } from '@/utils/route-query'

const props = withDefaults(defineProps<{ modelValue?: string; placeholder?: string; queryKey?: string; width?: string }>(), {
  modelValue: '',
  placeholder: '手机号 / 尾号 4 位 / 昵称 / 企业名',
  width: '220px',
})
const emit = defineEmits<{ 'update:modelValue': [string]; change: [string] }>()

const route = useRoute()
const router = useRouter()
const options = ref<PickedUser[]>([])
const loading = ref(false)
const hint = ref('')
let timer: ReturnType<typeof setTimeout> | null = null
let seq = 0

// 地址栏带了这个筛选：先回填（父组件 onMounted 里加载列表时已经是地址栏的值）
if (props.queryKey && !props.modelValue) {
  const q = queryStr(route.query[props.queryKey])
  if (q.startsWith('usr_')) emit('update:modelValue', q)
}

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
    const r = await pickUsers(q, { silent: true })
    if (my !== seq) return
    options.value = r.items ?? []
    if (!options.value.length) hint.value = '没有找到，换个条件试试'
    else if (options.value.length >= 10) hint.value = '只显示前 10 个，请输入更完整的条件'
  } catch (e) {
    if (my !== seq) return
    options.value = []
    hint.value = (e as { message?: string })?.message || '输入 11 位手机号、尾号 4 位、昵称或企业名（至少 2 个字）'
  } finally {
    if (my === seq) loading.value = false
  }
}
function onSearch(q: string) {
  if (timer) clearTimeout(timer)
  timer = setTimeout(() => search(q), 300)
}
function writeQuery(v: string) {
  if (!props.queryKey || queryStr(route.query[props.queryKey]) === v) return
  const q: Record<string, unknown> = { ...route.query }
  if (v) q[props.queryKey] = v
  else delete q[props.queryKey]
  void router.replace({ query: q as Record<string, string> })
}
function onChange(v: unknown) {
  const s = typeof v === 'string' ? v : ''
  emit('update:modelValue', s)
  emit('change', s)
  writeQuery(s)
}
const optLabel = (u: PickedUser) => (u.label === u.phone_masked || !u.phone_masked ? u.label : `${u.label}（${u.phone_masked}）`)

// 已有值（地址栏带来的、父组件预填的）没有对应选项时查一次，显示名称而不是一串 ID
async function ensureLabel(v: string) {
  if (!v || options.value.some((o) => o.id === v)) return
  try {
    const r = await pickUsers(v, { silent: true })
    if (props.modelValue === v) options.value = r.items ?? []
  } catch {
    /* 显示 ID 本身 */
  }
}
watch(
  () => props.modelValue,
  (v) => {
    ensureLabel(v)
    writeQuery(v)
  },
)
onMounted(() => ensureLabel(props.modelValue))
</script>

<template>
  <a-select
    :model-value="modelValue || undefined"
    :placeholder="placeholder"
    :loading="loading"
    :filter-option="false"
    :style="{ width }"
    allow-search
    allow-clear
    :options="options.map((u) => ({ value: u.id, label: optLabel(u) }))"
    @search="onSearch"
    @change="onChange"
    @clear="onChange('')"
  >
    <template #option="{ data }">
      <div class="up-opt">
        <span>{{ data.label }}</span>
        <span class="up-id st-num">{{ data.value }}</span>
      </div>
    </template>
    <template #empty>
      <div class="up-hint">{{ hint || '输入手机号、尾号 4 位、昵称或企业名搜索' }}</div>
    </template>
  </a-select>
</template>

<style scoped>
.up-opt { display: flex; justify-content: space-between; gap: 12px; }
.up-id { font-size: 12px; color: var(--st-text-3); }
.up-hint { padding: 8px 12px; font-size: 12px; color: var(--st-text-3); }
</style>
