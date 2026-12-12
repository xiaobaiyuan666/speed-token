<script setup lang="ts">
/** 实名「待补充」时补充资料：追加材料和/或补充说明，提交后回到「审核中」，同一条记录。POST /api/console/account/kyc/{id}/supplement */
import { computed, reactive, ref, watch } from 'vue'
import { supplementKyc, type KycRecord } from '@/api/console/account'
import { errMsg } from '@/views/public/Login/helpers'
import UploadField, { type UploadedItem } from './UploadField.vue'

const props = defineProps<{ record: KycRecord | null }>()
const visible = defineModel<boolean>('visible', { default: false })
const emit = defineEmits<{ done: [KycRecord] }>()

const form = reactive({ files: [] as UploadedItem[], note: '' })
const mentionsMaterial = computed(() => /执照|授权|材料|照片|扫描|证明/.test(props.record?.opinion ?? ''))
const formError = ref('')

watch(visible, (v) => {
  if (v) {
    form.files = []
    form.note = ''
    formError.value = ''
  }
})

async function onOk(): Promise<boolean> {
  formError.value = ''
  if (!props.record) return false
  if (!form.files.length && !form.note.trim()) {
    formError.value = '请上传补充材料或填写补充说明'
    return false
  }
  try {
    const r = await supplementKyc(props.record.id, { materials: form.files.map((f) => f.key), note: form.note.trim() || undefined }, { silent: true })
    emit('done', r)
    return true
  } catch (e) {
    formError.value = errMsg(e, '提交失败，请稍后再试')
    return false
  }
}
</script>

<template>
  <a-modal v-model:visible="visible" title="补充实名资料" :width="560" ok-text="提交补充" :on-before-ok="onOk" unmount-on-close>
    <a-alert v-if="record?.opinion" type="warning" style="margin-bottom: 16px">平台说明：{{ record.opinion }}</a-alert>
    <!-- 显示上次提交的资料，平台说明里提到的项标出来，不用跳到账号页对照 -->
    <a-descriptions v-if="record" :column="1" size="small" bordered class="sm-sub" title="你上次提交的资料">
      <a-descriptions-item :label="record.kind === 'enterprise' ? '企业名称' : '姓名'">{{ record.real_name }}</a-descriptions-item>
      <a-descriptions-item label="证件号">{{ record.id_no_masked }}</a-descriptions-item>
      <a-descriptions-item v-if="record.legal_person_name" label="法定代表人">{{ record.legal_person_name }}</a-descriptions-item>
      <a-descriptions-item v-if="record.operator_name" label="经办人">{{ record.operator_name }} {{ record.operator_phone ?? '' }}</a-descriptions-item>
      <a-descriptions-item label="已传材料">
        {{ record.materials.length ? record.materials.map((m) => m.name).join('、') : '无' }}
        <span v-if="mentionsMaterial" class="sm-sub__hint">（平台说明提到了材料，请按要求补传）</span>
      </a-descriptions-item>
    </a-descriptions>
    <a-alert v-if="formError" type="error" style="margin-bottom: 16px">{{ formError }}</a-alert>
    <a-form :model="form" layout="vertical">
      <a-form-item label="补充材料">
        <UploadField v-model="form.files" purpose="kyc" />
      </a-form-item>
      <a-form-item label="补充说明">
        <a-textarea v-model="form.note" :max-length="500" show-word-limit :auto-size="{ minRows: 3, maxRows: 6 }" placeholder="说明补充了什么，或回应平台的问题" />
      </a-form-item>
    </a-form>
  </a-modal>
</template>

<style scoped>
.sm-sub { margin-bottom: 16px; }
.sm-sub__hint { color: var(--st-danger, #f53f3f); }
</style>
