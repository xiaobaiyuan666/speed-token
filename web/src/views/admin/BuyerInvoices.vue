<script setup lang="ts">
/**
 * 管理端「买家开票」。财务专用。
 * 页签：已申请（待导出）/ 开票中（已导出，待回填发票号）/ 已开具 / 已退回 / 需冲红 / 全部（?tab=）。
 * 批量导出：勾选或不勾（= 全部已申请）→ 生成批次并下载 CSV 给开票平台；开好后逐张回填发票号（可附电子发票文件），买家即可下载。
 * 开具后又有消费被退回的，系统标「需冲红」并写好差额，财务冲红重开后点「冲红已处理」。开具保留人工；开票口径待税务师确认。
 */
import TabCount from '@/components/TabCount.vue'
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import {
  batchCSVURL,
  exportBuyerInvoices,
  issueBuyerInvoice,
  listBuyerInvoices,
  redDoneBuyerInvoice,
  returnBuyerInvoice,
  type BuyerBill,
  type BuyerInvoicePage,
  type BuyerInvoiceTab,
} from '@/api/admin/buyer-invoices'
import { INVOICE_STATUS_LABEL, INVOICE_TYPE_LABEL, type InvoiceType } from '@/api/console/billing'
import { uploadAdminFile } from '@/api/admin/files'
import { formatTime } from '@/utils/format'
import { useQueryTab } from '@/utils/route-query'
import { useAutoQuery } from '@/composables/auto-query'

const TABS: { key: BuyerInvoiceTab; title: string }[] = [
  { key: 'requested', title: '已申请' },
  { key: 'exported', title: '开票中' },
  { key: 'issued', title: '已开具' },
  { key: 'returned', title: '已退回' },
  { key: 'red', title: '需冲红' },
  { key: 'all', title: '全部' },
]
const tab = useQueryTab<BuyerInvoiceTab>(['requested', 'exported', 'issued', 'returned', 'red', 'all'], 'requested')
const filter = reactive({ month: '', keyword: '' })
const page = reactive({ current: 1, pageSize: 20 })
const data = ref<BuyerInvoicePage | null>(null)
const loading = ref(false)
const loadError = ref('')
const selected = ref<string[]>([])

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    data.value = await listBuyerInvoices(
      { status: tab.value, month: filter.month || undefined, keyword: filter.keyword.trim() || undefined, page: page.current, page_size: page.pageSize },
      { silent: true },
    )
  } catch (e) {
    data.value = null
    loadError.value = (e as { display?: string }).display ?? '加载失败'
  } finally {
    loading.value = false
  }
}
watch(tab, () => {
  page.current = 1
  selected.value = []
  load()
})
onMounted(load)

const rows = computed(() => data.value?.items ?? [])
const canSelect = computed(() => tab.value === 'requested')

/* 批量导出 */
const exporting = ref(false)
/** 批量通过：选中的（或全部已申请的）确认后导出给开票平台，状态改为开票中 */
function confirmExport() {
  const n = selected.value.length || data.value?.counts.requested || 0
  Modal.confirm({
    title: selected.value.length ? `批量通过 ${n} 张开票申请` : `通过全部 ${n} 张已申请的开票`,
    content: '通过后导出开票文件，状态变为开票中。',
    okText: '确认通过并导出',
    onOk: () => doExport(),
  })
}
async function doExport() {
  exporting.value = true
  try {
    const r = await exportBuyerInvoices(selected.value.length ? selected.value : undefined)
    Message.success(`已导出 ${r.count} 张`)
    window.open(batchCSVURL(r.batch), '_blank')
    selected.value = []
    await load()
  } catch {
    /* http 已提示 */
  } finally {
    exporting.value = false
  }
}

/* 回填发票号 / 冲红已处理 / 退回 */
type Act = 'issue' | 'red' | 'return'
const dlg = reactive({ visible: false, act: 'issue' as Act, row: null as BuyerBill | null, invoiceNo: '', text: '', fileId: '', fileName: '', busy: false, uploading: false })
function open(act: Act, row: BuyerBill) {
  Object.assign(dlg, { visible: true, act, row, invoiceNo: '', text: '', fileId: '', fileName: '', busy: false })
}
/** 已开具后整月消费全部退回：只冲红、不重开 */
const voidOnly = computed(() => dlg.act === 'red' && dlg.row?.invoice_status === 'issued' && dlg.row.invoiceable_micros <= 0)
const dlgTitle = computed(() => ({ issue: '回填发票号', red: '冲红 / 改开已处理', return: '退回开票申请' })[dlg.act])
async function onFile(e: Event) {
  const f = (e.target as HTMLInputElement).files?.[0]
  if (!f) return
  dlg.uploading = true
  try {
    const r = await uploadAdminFile(f, 'invoice')
    dlg.fileId = r.id
    dlg.fileName = r.name
  } catch {
    /* http 已提示 */
  } finally {
    dlg.uploading = false
  }
}
async function submit() {
  const row = dlg.row
  if (!row) return
  dlg.busy = true
  try {
    if (dlg.act === 'issue') {
      await issueBuyerInvoice(row.id, { invoice_no: dlg.invoiceNo.trim(), file_id: dlg.fileId || undefined })
      Message.success('已回填发票号')
    } else if (dlg.act === 'red') {
      await redDoneBuyerInvoice(row.id, voidOnly.value ? { note: dlg.text.trim() } : { note: dlg.text.trim(), invoice_no: dlg.invoiceNo.trim() || undefined, file_id: dlg.fileId || undefined })
      Message.success('已记录冲红处理')
    } else {
      await returnBuyerInvoice(row.id, { reason: dlg.text.trim() })
      Message.success('已退回，买家改好开票信息后可重新申请')
    }
    dlg.visible = false
    await load()
  } catch {
    /* http 已提示 */
  } finally {
    dlg.busy = false
  }
}
function typeText(t: string | null) {
  return t ? INVOICE_TYPE_LABEL[t as InvoiceType] : '—'
}
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const filterQuery = useAutoQuery({ instant: () => [filter.month], text: () => [filter.keyword], run: () => { page.current = 1; load() } })
/** 重置：清空账期与关键词，回第 1 页重新加载 */
function reset() {
  Object.assign(filter, { month: '', keyword: '' })
  page.current = 1
  load()
  filterQuery.sync()
}
</script>

<template>
  <div class="st-page">
    <PageHeader
      description="处理买家开票申请：审核、导出开票文件并回填发票号。"
      help="开具后发生退款的，系统将标记「需冲红」并计算差额。"
    />
    <div class="st-card bi-card">
      <a-alert v-if="data && !data.enabled" type="warning" class="bi-gap">
        在线开票申请未启用，已提交的申请可继续处理。
      </a-alert>
      <a-tabs v-model:active-key="tab" type="rounded" class="bi-gap">
        <a-tab-pane v-for="t in TABS" :key="t.key">
          <template #title>
            {{ t.title }}
            <TabCount v-if="t.key === 'requested' || t.key === 'red'" :count="data?.counts[t.key]" />
            <TabCount v-else-if="t.key !== 'all'" :count="data?.counts[t.key]" kind="total" />
          </template>
        </a-tab-pane>
      </a-tabs>
      <div class="bi-filter">
        <a-month-picker v-model="filter.month" value-format="YYYY-MM" placeholder="账期" allow-clear style="width: 140px" />
        <a-input v-model="filter.keyword" allow-clear placeholder="抬头 / 发票号" style="width: 220px" @press-enter="filterQuery.flush()" />
        <a-button @click="reset">重置</a-button>
        <span class="bi-filter__ops">
          <span v-if="data" class="bi-sub">合计 <Money :value="data.amount_micros" /></span>
          <a-button v-if="tab === 'requested'" type="primary" :loading="exporting" :disabled="!data?.counts.requested" @click="confirmExport">
            <template #icon><icon-download /></template>{{ selected.length ? `批量通过（${selected.length} 张）` : '全部通过并导出' }}
          </a-button>
        </span>
      </div>
      <a-alert v-if="loadError" type="error" class="bi-gap">{{ loadError }}<template #action><a-button size="mini" @click="load">重试</a-button></template></a-alert>

      <a-table size="small"
        v-model:selected-keys="selected"
        :data="rows"
        :loading="loading"
        row-key="id"
        :row-selection="canSelect ? { type: 'checkbox', showCheckedAll: true } : undefined"
        :pagination="{ current: page.current, pageSize: page.pageSize, total: data?.total ?? 0, showTotal: true }"
        :scroll="{ x: 1280 }"
        @page-change="(p: number) => { page.current = p; load() }"
      >
        <template #empty><EmptyState title="没有开票申请" description="买家在钱包「账单与开票」申请后会出现在这里" /></template>
        <template #columns>
          <a-table-column title="申请单号 / 账期" :width="190">
            <template #cell="{ record }"><div class="st-num">{{ record.id }}</div><div class="bi-sub">{{ record.month }}</div></template>
          </a-table-column>
          <a-table-column title="买家" :width="170">
            <template #cell="{ record }"><div>{{ record.user_name }}</div><div class="bi-sub st-num">{{ record.user_id }}</div></template>
          </a-table-column>
          <a-table-column title="抬头 / 税号" :width="230">
            <template #cell="{ record }">
              <div>{{ record.invoice_title?.title ?? '—' }}</div>
              <div class="bi-sub st-num">{{ record.invoice_title?.tax_no || '无税号' }}</div>
            </template>
          </a-table-column>
          <a-table-column title="类型" :width="130"><template #cell="{ record }">{{ typeText(record.invoice_type) }}</template></a-table-column>
          <a-table-column title="开票金额" align="right" :width="120">
            <template #cell="{ record }"><b><Money :value="record.invoice_amount_micros ?? 0" /></b></template>
          </a-table-column>
          <a-table-column title="状态" :width="230">
            <template #cell="{ record }">
              <span>{{ INVOICE_STATUS_LABEL[record.invoice_status as keyof typeof INVOICE_STATUS_LABEL] }}</span>
              <span v-if="record.export_batch" class="bi-sub">
                · 批次 <a-link class="st-num" :href="batchCSVURL(record.export_batch)" target="_blank">{{ record.export_batch }}</a-link>
              </span>
              <div v-if="record.invoice_no" class="bi-sub st-num">发票号 {{ record.invoice_no }}</div>
              <div v-if="record.red_flagged_at && !record.red_done_at" class="bi-warn">{{ record.red_note }}（差额 <Money :value="record.red_needed_micros" />）</div>
              <div v-if="record.return_reason && record.invoice_status === 'returned'" class="bi-sub">退回：{{ record.return_reason }}</div>
            </template>
          </a-table-column>
          <a-table-column title="申请时间" :width="130">
            <template #cell="{ record }"><span class="st-num">{{ formatTime(record.requested_at, 'MM-DD HH:mm') }}</span></template>
          </a-table-column>
          <a-table-column title="操作" :width="200" fixed="right">
            <template #cell="{ record }">
              <span class="bi-acts">
                <a-button v-if="record.invoice_status === 'exported' || record.invoice_status === 'requested'" type="text" size="small" @click="open('issue', record)">回填发票号</a-button>
                <a-button v-if="record.red_flagged_at && !record.red_done_at && record.invoice_status === 'issued'" type="text" size="small" @click="open('red', record)">冲红已处理</a-button>
                <a-button v-if="record.invoice_status === 'exported' || record.invoice_status === 'requested'" type="text" size="small" status="danger" @click="open('return', record)">退回</a-button>
                <a-link v-if="record.invoice_file_url" :href="record.invoice_file_url" target="_blank">发票文件</a-link>
              </span>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </div>

    <a-modal :mask-closable="false" v-model:visible="dlg.visible" :title="dlgTitle" :ok-loading="dlg.busy" @ok="submit">
      <template v-if="dlg.row">
        <p class="bi-sub">{{ dlg.row.invoice_title?.title }} · {{ dlg.row.month }} · <Money :value="dlg.row.invoice_amount_micros ?? 0" /></p>
        <a-alert v-if="dlg.row.red_flagged_at && !dlg.row.red_done_at" type="warning" class="bi-gap">{{ dlg.row.red_note }}</a-alert>
        <a-alert v-if="voidOnly" type="info" class="bi-gap">可开票金额为 0，冲红原发票即可，无需重开。</a-alert>
        <template v-if="dlg.act !== 'return' && !voidOnly">
          <a-input v-model="dlg.invoiceNo" :placeholder="dlg.act === 'issue' ? '发票号码（必填）' : '重开的发票号码（已开具的必填）'" class="bi-gap" />
          <div class="bi-gap">
            <input type="file" accept=".pdf,.png,.jpg,.jpeg" :disabled="dlg.uploading" @change="onFile" />
            <span v-if="dlg.fileName" class="bi-sub">已上传：{{ dlg.fileName }}</span>
            <div class="bi-sub">可选：上传电子发票文件（PDF、JPG、PNG；OFD 版请先下载 PDF 版），买家在钱包里直接下载。</div>
          </div>
        </template>
        <a-textarea
          v-if="dlg.act !== 'issue'"
          v-model="dlg.text"
          :max-length="300"
          show-word-limit
          :placeholder="dlg.act === 'return' ? '退回原因（必填，会发给买家）' : '处理说明（必填），如：已冲红原发票并按新金额重开'"
        />
      </template>
    </a-modal>
  </div>
</template>

<style scoped>
.bi-card { padding-top: 8px; }
.bi-gap { margin-bottom: 12px; }
.bi-filter { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; margin-bottom: 12px; }
.bi-filter__ops { margin-left: auto; display: inline-flex; gap: 12px; align-items: center; }
.bi-sub { font-size: 12px; color: var(--st-text-3); }
.bi-warn { font-size: 12px; color: var(--st-danger); }
.bi-acts { display: inline-flex; gap: 4px; flex-wrap: wrap; align-items: center; }
</style>
