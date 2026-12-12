<script setup lang="ts">
/**
 * 发票字段（发起结算申请弹窗、上传发票弹窗共用）：发票文件（PDF / JPG / PNG，≤10MB，最多 3 个）、
 * 发票号码、开票日期、价税合计、税额（全部必填；价税合计默认填申请金额，当场比对，不一致直接提示）。
 * 上方放平台开票信息（购买方四项），每项一键复制，开票时照抄（GET /api/console/sell/platform-invoice-info）。
 * 文件经 POST /api/console/files（purpose=invoice）上传，提交时传 file_keys（files 的 key）与 file_key（第一个）。
 */
import { computed, onMounted, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import { openContact } from '@/composables/contact'
import { uploadFile, UPLOAD_ACCEPT, UPLOAD_MAX_BYTES, UPLOAD_MAX_COUNT } from '@/api/console/files'
import { getPlatformInvoiceInfo, type PlatformInvoiceInfo } from '@/api/console/sell-statements'
import CopyText from '@/components/CopyText.vue'
import { checkInvoice, type InvoiceValue } from './helpers'

const model = defineModel<InvoiceValue>({ required: true })
const props = defineProps<{ amountText?: string; amountMicros?: number; showErrors?: boolean }>()

const info = ref<PlatformInvoiceInfo | null>(null)
const infoLoaded = ref(false)
onMounted(async () => {
  try {
    info.value = (await getPlatformInvoiceInfo({ silent: true })).info
  } catch {
    info.value = null
  } finally {
    infoLoaded.value = true
  }
})
const infoRows = computed(() =>
  info.value
    ? [
        { k: '名称', v: info.value.name },
        { k: '纳税人识别号', v: info.value.tax_no },
        { k: '地址、电话', v: info.value.address_phone },
        { k: '开户行及账号', v: info.value.bank_account },
      ]
    : [],
)
const allInfoText = computed(() => infoRows.value.map((r) => `${r.k}：${r.v}`).join('\n'))
/** 当场校验（填过就提示；showErrors 时全部提示） */
const problems = computed(() => (props.amountMicros ? checkInvoice(model.value, props.amountMicros).problems : []))
function set<K extends keyof InvoiceValue>(k: K, v: InvoiceValue[K]) {
  model.value = { ...model.value, [k]: v }
}

const uploading = ref(false)

async function onPick(e: Event) {
  const input = e.target as HTMLInputElement
  const file = input.files?.[0]
  input.value = ''
  if (!file) return
  const ext = file.name.toLowerCase().split('.').pop() ?? ''
  if (!['pdf', 'jpg', 'jpeg', 'png'].includes(ext)) {
    Message.warning('只支持 PDF、JPG、PNG 文件')
    return
  }
  if (file.size > UPLOAD_MAX_BYTES) {
    Message.warning('单个文件不超过 10MB')
    return
  }
  uploading.value = true
  try {
    const r = await uploadFile(file, 'invoice')
    setFiles([...(model.value.files ?? []), { key: r.key, name: r.name || file.name }])
  } catch {
    /* uploadFile 出错时 http 已统一弹出中文提示 */
  } finally {
    uploading.value = false
  }
}

function setFiles(files: { key: string; name: string }[]) {
  model.value = { ...model.value, files, fileKey: files[0]?.key ?? '', fileName: files[0]?.name ?? '' }
}

function removeFile(i: number) {
  setFiles((model.value.files ?? []).filter((_, j) => j !== i))
}

const picker = ref<HTMLInputElement>()
</script>

<template>
  <div class="inv">
    <div class="inv-tip">
      请按申请金额<template v-if="amountText">（{{ amountText }}）</template>向平台开具发票，购买方信息照下面填写。
    </div>
    <div v-if="info" class="inv-buyer">
      <div class="inv-buyer__head">
        平台开票信息（购买方）
        <CopyText :text="allInfoText" display="全部复制" :mono="false" success-text="已复制全部开票信息" />
      </div>
      <div v-for="r in infoRows" :key="r.k" class="inv-buyer__row">
        <span class="inv-buyer__k">{{ r.k }}</span>
        <CopyText :text="r.v" :mono="false" />
      </div>
    </div>
    <div v-else-if="infoLoaded" class="inv-tip">平台开票信息还没配置好，请<a-link @click="openContact({ topic: 'invoice', draft: '请提供平台的开票信息（名称、税号、地址电话、开户行）。' })">联系平台</a-link>财务索取。</div>
    <div class="inv-file">
      <input ref="picker" type="file" :accept="UPLOAD_ACCEPT" class="inv-input" @change="onPick" />
      <span v-for="(f, i) in model.files ?? []" :key="f.key" class="inv-item">
        <icon-file />
        <span class="inv-name">{{ f.name }}</span>
        <a-link status="danger" @click="removeFile(i)">删除</a-link>
      </span>
      <a-button v-if="(model.files?.length ?? 0) < UPLOAD_MAX_COUNT" size="small" :loading="uploading" @click="picker?.click()">
        <template #icon><icon-upload /></template>{{ model.files?.length ? '继续添加' : '选择发票文件' }}
      </a-button>
      <span class="inv-hint">PDF / JPG / PNG，单个不超过 10MB，最多 {{ UPLOAD_MAX_COUNT }} 个</span>
    </div>
    <div class="inv-row">
      <a-input :model-value="model.invoiceNo" :max-length="40" placeholder="发票号码（必填）" @update:model-value="set('invoiceNo', $event)" />
      <a-date-picker :model-value="model.invoiceDate" value-format="YYYY-MM-DD" placeholder="开票日期（必填）" style="width: 180px" @update:model-value="set('invoiceDate', String($event ?? ''))" />
    </div>
    <div class="inv-row">
      <a-input :model-value="model.total" placeholder="价税合计（元）" @update:model-value="set('total', $event)"><template #prefix>价税合计 ¥</template></a-input>
      <a-input :model-value="model.tax" placeholder="免税填 0" @update:model-value="set('tax', $event)"><template #prefix>税额 ¥</template></a-input>
    </div>
    <ul v-if="problems.length && (showErrors || model.invoiceNo || model.invoiceDate || model.tax)" class="inv-problems">
      <li v-for="p in problems" :key="p">{{ p }}</li>
    </ul>
  </div>
</template>

<style scoped>
.inv { display: flex; flex-direction: column; gap: 8px; width: 100%; }
.inv-tip { font-size: 12px; color: var(--st-text-3); }
.inv-file { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.inv-input { display: none; }
.inv-item { display: inline-flex; align-items: center; gap: 6px; }
.inv-name { max-width: 260px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.inv-hint { font-size: 12px; color: var(--st-text-4); }
.inv-row { display: flex; gap: 8px; }
.inv-buyer { border: 1px solid var(--st-table-line); border-radius: 6px; padding: 8px 12px; font-size: 12px; background: var(--st-bg-page); }
.inv-buyer__head { display: flex; justify-content: space-between; align-items: center; font-weight: 600; color: var(--st-text-1); margin-bottom: 4px; }
.inv-buyer__row { display: flex; gap: 8px; line-height: 22px; }
.inv-buyer__k { flex: 0 0 84px; color: var(--st-text-3); }
.inv-problems { margin: 0; padding-left: 18px; font-size: 12px; color: var(--st-danger, #f53f3f); }
</style>
