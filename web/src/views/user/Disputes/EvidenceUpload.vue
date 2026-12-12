<script setup lang="ts">
/**
 * 争议材料上传（「凭证上传」）：PDF / JPG / PNG，单个 ≤10MB，最多 3 个；上传后显示文件名 + 预览 + 删除。
 * 走 POST /api/console/files（purpose=evidence）。v-model 为已上传的文件列表，提交时取 key。
 */
import { ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import { IconDelete, IconFile, IconUpload } from '@arco-design/web-vue/es/icon'
import { uploadFile, UPLOAD_ACCEPT, UPLOAD_MAX_BYTES, UPLOAD_MAX_COUNT, type UploadedFile } from '@/api/console/files'

const model = defineModel<UploadedFile[]>({ default: () => [] })
const props = withDefaults(defineProps<{ max?: number; disabled?: boolean }>(), { max: UPLOAD_MAX_COUNT, disabled: false })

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
      const up = await uploadFile(f, 'evidence')
      model.value = [...model.value, up]
    } catch {
      // http 层已弹出中文提示（格式、大小、频率限制等）
    } finally {
      uploading.value = false
    }
  }
}

function remove(i: number) {
  model.value = model.value.filter((_, j) => j !== i)
}

function sizeText(n: number) {
  return n >= 1024 * 1024 ? `${(n / 1024 / 1024).toFixed(1)} MB` : `${Math.max(1, Math.round(n / 1024))} KB`
}
</script>

<template>
  <div class="ev">
    <input ref="input" type="file" :accept="UPLOAD_ACCEPT" multiple hidden @change="onChange" />
    <a-button size="small" :loading="uploading" :disabled="disabled || model.length >= max" @click="pick">
      <template #icon><IconUpload /></template>上传材料
    </a-button>
    <span class="ev__hint">PDF / JPG / PNG，单个 ≤10MB，最多 {{ max }} 个；争议双方和平台都能查看</span>
    <div v-for="(f, i) in model" :key="f.key" class="ev__item">
      <IconFile class="ev__icon" />
      <a v-if="f.preview_url" :href="f.preview_url" target="_blank" rel="noopener" class="ev__name">{{ f.name }}</a>
      <span v-else class="ev__name">{{ f.name }}</span>
      <span class="ev__size">{{ sizeText(f.size) }}</span>
      <a-button type="text" size="mini" status="danger" :disabled="disabled" aria-label="删除" @click="remove(i)">
        <template #icon><IconDelete /></template>
      </a-button>
    </div>
  </div>
</template>

<style scoped>
.ev { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; width: 100%; }
.ev__hint { font-size: 12px; color: var(--st-text-3); }
.ev__item { flex-basis: 100%; display: flex; align-items: center; gap: 6px; font-size: 13px; padding: 4px 8px; background: var(--st-info-light); border-radius: 4px; }
.ev__icon { color: var(--st-text-3); }
.ev__name { flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--st-primary-active); }
.ev__size { font-size: 12px; color: var(--st-text-3); }
</style>
