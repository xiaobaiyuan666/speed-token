<script setup lang="ts">
/**
 * 管理端凭证上传（POST /api/admin/files）：银行回单、调账凭证。PDF / JPG / PNG，单个 ≤10MB，最多 max 个（默认 1）。
 * v-model 是已上传的文件列表；提交时按接口取 id（对公确认入账的 receipt_file_id）或 key（登记打款的 voucher_key、调账的 voucher_keys）。
 */
import { ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import { uploadAdminFile, type AdminFilePurpose, type AdminUploadedFile } from '@/api/admin/files'
import { UPLOAD_ACCEPT, UPLOAD_MAX_BYTES } from '@/api/console/files'

const model = defineModel<AdminUploadedFile[]>({ default: () => [] })
const props = withDefaults(defineProps<{ purpose: AdminFilePurpose; max?: number; disabled?: boolean }>(), { max: 1, disabled: false })

const input = ref<HTMLInputElement | null>(null)
const uploading = ref(false)
const ALLOWED = /\.(pdf|jpe?g|png)$/i

function pick() {
  if (props.disabled || uploading.value || model.value.length >= props.max) return
  input.value?.click()
}

async function onChange(ev: Event) {
  const el = ev.target as HTMLInputElement
  const files = Array.from(el.files ?? [])
  el.value = ''
  for (const f of files) {
    if (model.value.length >= props.max) {
      Message.warning(`最多上传 ${props.max} 个文件`)
      break
    }
    if (!ALLOWED.test(f.name)) {
      Message.error(`「${f.name}」格式不支持，只能上传 PDF、JPG、PNG`)
      continue
    }
    if (f.size > UPLOAD_MAX_BYTES) {
      Message.error(`「${f.name}」超过 10MB`)
      continue
    }
    uploading.value = true
    try {
      model.value = [...model.value, await uploadAdminFile(f, props.purpose)]
    } catch {
      // http 层已提示
    } finally {
      uploading.value = false
    }
  }
}

function remove(i: number) {
  model.value = model.value.filter((_, j) => j !== i)
}
</script>

<template>
  <div class="au">
    <input ref="input" type="file" :accept="UPLOAD_ACCEPT" :multiple="max > 1" hidden @change="onChange" />
    <div v-for="(f, i) in model" :key="f.id" class="au__file">
      <icon-file />
      <a :href="f.preview_url" target="_blank" rel="noopener">{{ f.name }}</a>
      <a-link status="danger" :disabled="disabled" @click="remove(i)">删除</a-link>
    </div>
    <a-button v-if="model.length < max" size="small" :loading="uploading" :disabled="disabled" @click="pick">
      <template #icon><icon-upload /></template>{{ model.length ? '继续添加' : '上传文件' }}
    </a-button>
    <div class="au__hint">PDF / JPG / PNG，单个不超过 10MB{{ max > 1 ? `，最多 ${max} 个` : '' }}</div>
  </div>
</template>

<style scoped>
.au { display: flex; flex-direction: column; align-items: flex-start; gap: 6px; width: 100%; }
.au__file { display: flex; align-items: center; gap: 8px; font-size: 13px; }
.au__file a { color: var(--st-primary); text-decoration: none; word-break: break-all; }
.au__hint { font-size: 12px; color: var(--st-text-3); }
</style>
