<script setup lang="ts">
/**
 * 凭证上传：PDF / JPG / PNG，单个 ≤10MB，最多 3 个；上传后显示文件名 + 预览 + 删除。
 * v-model 是已上传文件（UploadedFile 的 key、name、preview_url），提交表单时取 key。
 */
import { ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import { IconDelete, IconFile, IconUpload } from '@arco-design/web-vue/es/icon'
import { UPLOAD_ACCEPT, UPLOAD_MAX_BYTES, UPLOAD_MAX_COUNT, uploadFile, type FilePurpose } from '@/api/console/files'

export interface UploadedItem {
  key: string
  name: string
  preview_url: string | null
}

const props = withDefaults(defineProps<{ purpose?: FilePurpose; max?: number; disabled?: boolean }>(), {
  purpose: 'kyc',
  max: UPLOAD_MAX_COUNT,
  disabled: false,
})
const files = defineModel<UploadedItem[]>({ default: () => [] })
const uploading = ref(false)
const input = ref<HTMLInputElement>()

function pick() {
  if (props.disabled || uploading.value) return
  if (files.value.length >= props.max) {
    Message.warning(`最多上传 ${props.max} 个文件`)
    return
  }
  input.value?.click()
}

async function onChange(ev: Event) {
  const el = ev.target as HTMLInputElement
  const list = Array.from(el.files ?? [])
  el.value = ''
  for (const f of list) {
    if (files.value.length >= props.max) {
      Message.warning(`最多上传 ${props.max} 个文件`)
      break
    }
    if (!/\.(pdf|jpe?g|png)$/i.test(f.name)) {
      Message.warning(`${f.name}：只支持 PDF、JPG、PNG`)
      continue
    }
    if (f.size > UPLOAD_MAX_BYTES) {
      Message.warning(`${f.name}：单个文件不能超过 10MB`)
      continue
    }
    uploading.value = true
    try {
      const r = await uploadFile(f, props.purpose)
      // 后端 FileDTO 带 preview_url（/api/console/files/{id}）
      files.value = [...files.value, { key: r.key, name: r.name || f.name, preview_url: r.preview_url ?? null }]
    } catch {
      /* uploadFile 不是 silent，http 已弹出错误提示 */
    } finally {
      uploading.value = false
    }
  }
}

function remove(i: number) {
  files.value = files.value.filter((_, idx) => idx !== i)
}
</script>

<template>
  <div class="upl">
    <input ref="input" type="file" :accept="UPLOAD_ACCEPT" multiple hidden @change="onChange" />
    <a-button :loading="uploading" :disabled="disabled || files.length >= max" @click="pick">
      <template #icon><IconUpload /></template>
      上传文件
    </a-button>
    <span class="upl__tip">PDF / JPG / PNG，单个 ≤10MB，最多 {{ max }} 个</span>
    <ul v-if="files.length" class="upl__list">
      <li v-for="(f, i) in files" :key="f.key">
        <IconFile />
        <a v-if="f.preview_url" :href="f.preview_url" target="_blank" rel="noopener" class="upl__name">{{ f.name }}</a>
        <span v-else class="upl__name">{{ f.name }}</span>
        <a-button v-if="!disabled" type="text" size="mini" status="danger" aria-label="删除" @click="remove(i)">
          <template #icon><IconDelete /></template>
        </a-button>
      </li>
    </ul>
  </div>
</template>

<style scoped>
.upl { width: 100%; }
.upl__tip { margin-left: 10px; font-size: 12px; color: var(--st-text-3); }
.upl__list { list-style: none; margin: 8px 0 0; padding: 0; display: grid; gap: 4px; }
.upl__list li { display: flex; align-items: center; gap: 6px; font-size: 13px; color: var(--st-text-2); }
.upl__name { max-width: 320px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--st-primary-active); text-decoration: none; }
span.upl__name { color: var(--st-text-2); }
</style>
