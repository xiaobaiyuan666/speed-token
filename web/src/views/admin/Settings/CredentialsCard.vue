<script setup lang="ts">
/**
 * 访问凭证库支持按用途备注、选择与授权查看。
 * 添加多组阿里云 AccessKey，每组一个备注；短信、邮件推送（API 方式）、AI 安全护栏在各自卡片里从下拉框选择。
 * AccessKey ID 直接显示；Secret 加密保存，点「查看」输入两步验证码后显示 60 秒。被渠道选用的凭证不能删除。
 */
import { reactive, ref } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import { createCredential, deleteCredential, updateCredential, type Channel, type Credential } from '@/api/admin/channels'
import { formatTime } from '@/utils/format'
import { toastErr } from '../admin2/helpers'

const props = defineProps<{ items: Credential[]; channels: Channel[] }>()
const emit = defineEmits<{ (e: 'changed', items: Credential[]): void; (e: 'reveal', c: Credential): void }>()

const editor = reactive({ open: false, id: '', name: '', access_key_id: '', access_key_secret: '', saving: false })
const titleOf = (code: string) => props.channels.find((c) => c.code === code)?.title ?? code

function openNew() {
  Object.assign(editor, { open: true, id: '', name: '', access_key_id: '', access_key_secret: '', saving: false })
}
function openEdit(c: Credential) {
  Object.assign(editor, { open: true, id: c.id, name: c.name, access_key_id: c.access_key_id, access_key_secret: '', saving: false })
}
async function save() {
  if (!editor.name.trim() || !editor.access_key_id.trim() || (!editor.id && !editor.access_key_secret.trim())) {
    Message.warning(editor.id ? '备注与 AccessKey ID 要填' : '备注、AccessKey ID 与 AccessKey Secret 都要填')
    return
  }
  editor.saving = true
  const body = { provider: 'aliyun' as const, name: editor.name.trim(), access_key_id: editor.access_key_id.trim(), access_key_secret: editor.access_key_secret.trim() }
  try {
    const r = editor.id ? await updateCredential(editor.id, body, { silent: true }) : await createCredential(body, { silent: true })
    emit('changed', r.items)
    editor.open = false
    editor.access_key_secret = ''
    Message.success('已保存，选用它的渠道立即生效')
  } catch (e) {
    toastErr(e)
  } finally {
    editor.saving = false
  }
}
const deleting = ref('')
function remove(c: Credential) {
  Modal.warning({
    title: `删除访问凭证「${c.name}」？`, content: '删除后无法恢复，平台不再保存这组 Secret。阿里云控制台里的 AccessKey 不受影响。',
    hideCancel: false, okText: '删除',
    onOk: async () => {
      deleting.value = c.id
      try {
        const r = await deleteCredential(c.id, { silent: true })
        emit('changed', r.items)
        Message.success('已删除')
      } catch (e) {
        toastErr(e)
      } finally {
        deleting.value = ''
      }
    },
  })
}
</script>

<template>
  <a-card class="cr-card" :bordered="true">
    <template #title><span class="cr-title">访问凭证</span></template>
    <template #extra><a-button size="small" type="primary" @click="openNew">添加阿里云 AccessKey</a-button></template>
    <div class="cr-hint">
      统一保存阿里云 AccessKey，用备注区分用途（如「短信专用」「邮件专用」）；短信、邮件推送与 AI 安全护栏在上方各自的渠道配置中选择使用哪一组。
      建议为不同用途创建不同的 RAM 用户，只授予对应权限。Secret 加密保存，点「查看」并输入两步验证码可查看。
    </div>
    <a-table :data="items" :pagination="false" row-key="id" size="small" :scroll="{ x: 640 }">
      <template #empty><div class="cr-empty">还没有访问凭证</div></template>
      <template #columns>
        <a-table-column title="备注" data-index="name" :width="140" />
        <a-table-column title="AccessKey ID" :width="210">
          <template #cell="{ record }"><span class="cr-mono">{{ record.access_key_id }}</span></template>
        </a-table-column>
        <a-table-column title="AccessKey Secret" :width="150">
          <template #cell="{ record }">
            <a-tag size="small" class="st-tag st-tag--green">已设置</a-tag>
            <a-link class="cr-gap" @click="emit('reveal', record)">查看</a-link>
          </template>
        </a-table-column>
        <a-table-column title="使用中" :width="180">
          <template #cell="{ record }">
            <span v-if="!record.used_by.length" class="cr-sub">未使用</span>
            <a-tag v-for="c in record.used_by" :key="c" size="small" class="st-tag st-tag--blue cr-tag">{{ titleOf(c) }}</a-tag>
          </template>
        </a-table-column>
        <a-table-column title="最近修改" :width="150">
          <template #cell="{ record }"><span class="cr-sub">{{ formatTime(record.updated_at) }}</span></template>
        </a-table-column>
        <a-table-column title="操作" :width="110" fixed="right">
          <template #cell="{ record }">
            <a-link @click="openEdit(record)">编辑</a-link>
            <a-tooltip :content="record.used_by.length ? '正在使用中，请先在渠道里改选其他凭证' : ''">
              <a-link class="cr-gap" status="danger" :disabled="!!record.used_by.length" :loading="deleting === record.id" @click="remove(record)">删除</a-link>
            </a-tooltip>
          </template>
        </a-table-column>
      </template>
    </a-table>

    <a-modal :mask-closable="false" :visible="editor.open" :title="editor.id ? '编辑访问凭证' : '添加阿里云 AccessKey'" :ok-loading="editor.saving" ok-text="保存"
      unmount-on-close @ok="save" @cancel="editor.open = false">
      <a-form :model="editor" layout="vertical">
        <a-form-item label="备注" required extra="用来区分用途，如「短信专用」「邮件专用」，最多 40 字">
          <a-input v-model="editor.name" :max-length="40" placeholder="如 短信专用" />
        </a-form-item>
        <a-form-item label="AccessKey ID" required>
          <a-input v-model="editor.access_key_id" placeholder="LTAI 开头" allow-clear />
        </a-form-item>
        <a-form-item label="AccessKey Secret" :required="!editor.id" :extra="editor.id ? '留空保持不变；填写新值即替换' : '保存后加密存储，可随时点「查看」并输入两步验证码查看'">
          <a-input-password v-model="editor.access_key_secret" :invisible-button="false" autocomplete="new-password"
            :placeholder="editor.id ? '留空保持不变' : '填写'" />
        </a-form-item>
      </a-form>
    </a-modal>
  </a-card>
</template>

<style scoped>
.cr-card { contain: inline-size; min-width: 0; }
.cr-title { font-weight: 600; }
.cr-hint { font-size: 13px; color: var(--st-text-2); margin-bottom: 12px; }
.cr-mono { font-family: var(--st-font-mono, ui-monospace, monospace); font-size: 12px; }
.cr-sub { font-size: 12px; color: var(--st-text-3); }
.cr-gap { margin-left: 8px; }
.cr-tag { margin: 2px 4px 2px 0; }
.cr-empty { padding: 16px; color: var(--st-text-3); font-size: 13px; }
</style>
