<script setup lang="ts">
/**
 * 银行文件。财务、超管。
 * 页签（?tab=）：export 导出代发文件（待付款一键导出、代发批次）、imports 导入回单 / 流水（导入、核对、一次提交）、
 * unmatched 配不上的行、late 关单后到账、formats 文件格式与样例。
 * 系统不直连银行、不对外付款：代发文件拿到网银上传，在网银里复核放款；回单导入后按金额 + 收款账号尾号 + 单号配对。
 * 平台采购的付款 / 收款、对公充值按单号 + 金额 + 账号（户名）配上的由系统导入即登记（单管理员模式下直接生效），
 * 人工只处理配不上的、被拦下的（留在「配上待提交」并写明原因）与结算申请的回单（钱出平台，仍由财务核对后一次提交）。
 */
import { computed, onMounted, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import { useQueryTab } from '@/utils/route-query'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import { formatMoney, formatTime } from '@/utils/format'
import { fourEyesText, toastErr } from './admin2/helpers'
import { usePaged } from './admin2/usePaged'
import { useAdminSessionStore } from '@/stores/admin-session'
import {
  BATCH_STATUS,
  ROW_STATE,
  bankExportFileURL,
  cancelBankExport,
  createBankExport,
  getBankFormats,
  getBankImport,
  getBankPayables,
  handleBankRow,
  listBankExports,
  listBankImports,
  listBankRows,
  submitBankImport,
  uploadBankImport,
  voidBankImport,
  type BankFormats,
  type BankImport,
  type BankPayable,
  type BankRow,
  type ImportKind,
  type SubmitResult,
} from '@/api/admin/bankfiles'

const TABS = ['export', 'imports', 'unmatched', 'late', 'formats'] as const
const tab = useQueryTab(TABS, 'export')
// 「文件格式」不再单独作为页签：旧地址 ?tab=formats 落到导入页签（样例下载与列格式在导入页签里）
if (tab.value === 'formats') tab.value = 'imports'
const t = (v: string | null | undefined) => (v ? formatTime(v, 'MM-DD HH:mm') : '—')
const session = useAdminSessionStore()
const isSuper = computed(() => session.role === 'super')

// ---- 导出代发文件 ----
const payables = ref<BankPayable[]>([])
const payLoading = ref(false)
const picked = ref<string[]>([])
const keyOf = (p: BankPayable) => p.source + ':' + p.id
async function loadPayables() {
  payLoading.value = true
  try {
    payables.value = (await getBankPayables({ silent: true })).items
    picked.value = payables.value.filter((p) => p.exportable).map(keyOf)
  } catch (e) {
    toastErr(e)
  } finally {
    payLoading.value = false
  }
}
const payRows = computed(() => payables.value.map((p) => ({ ...p, _key: keyOf(p), disabled: !p.exportable })))
const fileInput = ref<HTMLInputElement | null>(null)
const pickedTotal = computed(() => payables.value.filter((p) => picked.value.includes(keyOf(p))).reduce((s, p) => s + p.amount_micros, 0))
const exporting = ref(false)
async function doExport() {
  const chosen = payables.value.filter((p) => picked.value.includes(keyOf(p)))
  const items = chosen.map((p) => ({ source: p.source, id: p.id }))
  if (!items.length) return Message.warning('请先勾选待付款项')
  // 曾在已下载、后来作废的批次里的单子，文件可能已经交给网银，先确认在网银核对过没付
  const prev = chosen.filter((p) => p.prev_downloaded_batch)
  if (prev.length) {
    const ok = await new Promise<boolean>((resolve) =>
      Modal.warning({
        title: '以下款项可能已付款',
        content: `${prev.map((p) => `${p.ref_no}（批次 ${p.prev_downloaded_batch}）`).join('、')} 曾在已下载后作废的代发批次中，文件可能已提交网银。请先在网银核对确认未付款后再导出，以免重复付款。`,
        okText: '已核对未付款，继续导出',
        hideCancel: false,
        cancelText: '取消',
        onOk: () => resolve(true),
        onCancel: () => resolve(false),
      }),
    )
    if (!ok) return
  }
  exporting.value = true
  try {
    const b = await createBankExport({ items, ack_prev_downloaded: prev.length > 0 || undefined })
    Message.success(`已生成代发批次 ${b.batch_no}（${b.item_count} 笔，${formatMoney(b.total_micros)}），几秒后可下载`)
    await Promise.all([loadPayables(), batches.reload()])
    setTimeout(() => void batches.reload(), 4000)
  } catch {
    /* http 已提示 */
  } finally {
    exporting.value = false
  }
}
const batches = usePaged((q) => listBankExports(q, { silent: true }), 10)
function download(id: string) {
  window.open(bankExportFileURL(id), '_blank')
  setTimeout(() => void batches.reload(), 1500)
}
const cancelId = ref('')
const cancelVisible = ref(false)
const cancelTarget = computed(() => batches.items.value.find((b) => b.id === cancelId.value) ?? null)
/** 作废要两人（提出 + 确认）：单管理员模式下没有待确认的申请时一步作废（后端同样处理并写审计） */
const twoStep = (b: { cancel_needs_two_persons: boolean; cancel_requested_by?: string | null } | null) =>
  !!b?.cancel_needs_two_persons && (!session.singleAdmin || !!b.cancel_requested_by)
const cancelTitle = computed(() => {
  const b = cancelTarget.value
  if (!b || !twoStep(b)) return '作废代发批次'
  return b.cancel_requested_by ? '确认作废代发批次' : fourEyesText('提出作废（须他人确认）', '提出作废（待确认）')
})
const cancelTip = computed(() => {
  const b = cancelTarget.value
  if (!b || !twoStep(b)) return b?.download_count ? '该批次已下载，请确认未在网银提交后作废。' : '仅在未提交网银或需重新导出时作废；已提交网银的批次请等待回单导入。'
  if (b.cancel_requested_by)
    return `${b.cancel_requested_by_name ?? fourEyesText('另一名财务', '财务')} 提出作废：${b.cancel_request_reason ?? ''}。该批次已下载，请在网银确认未提交（或已被银行退回）后再确认作废${fourEyesText('；确认人不能是提出人', '')}。`
  return fourEyesText('该批次已下载，可能已提交网银。作废须经其他财务或超管确认；已提交网银的批次请等待回单导入。', '该批次已下载，请确认未在网银提交后作废。')
})
async function doCancel(reason: string) {
  const b = await cancelBankExport(cancelId.value, reason)
  if (b.status === 'canceled') Message.success('已作废，相关款项可重新导出')
  else Message.info(fourEyesText('已提出作废，待其他财务或超管确认', '已提出作废，确认后生效'))
  await Promise.all([loadPayables(), batches.reload()])
}

// ---- 导入 ----
const kind = ref<ImportKind>('receipt')
const uploading = ref(false)
const imports = usePaged((q) => listBankImports(q, { silent: true }), 10)
const current = ref<BankImport | null>(null)
const drawer = ref(false)
async function onFile(e: Event) {
  const input = e.target as HTMLInputElement
  const f = input.files?.[0]
  input.value = ''
  if (!f) return
  uploading.value = true
  try {
    const x = await uploadBankImport(f, kind.value)
    current.value = x
    drawer.value = true
    void imports.reload()
    const c = x.counts
    Message.success(`导入 ${x.row_count} 行：系统已登记 ${(c.done ?? 0) + (c.late_handled ?? 0)}，待提交 ${c.matched ?? 0}，未匹配 ${(c.unmatched ?? 0) + (c.account_mismatch ?? 0)}`)
  } catch {
    /* http 已提示（格式不对、合计不符、重复导入写明原因） */
  } finally {
    uploading.value = false
  }
}
async function openImport(id: string) {
  try {
    current.value = await getBankImport(id)
    drawer.value = true
  } catch (e) {
    toastErr(e)
  }
}
const matchedRows = computed(() => (current.value?.rows ?? []).filter((r) => r.state === 'matched'))
const submitting = ref(false)
const lastResult = ref<SubmitResult | null>(null)
async function doSubmit() {
  if (!current.value) return
  const imp = current.value
  Modal.confirm({
    title: '确认提交？',
    content: `将逐笔登记 ${matchedRows.value.length} 行，合计 ${formatMoney(matchedRows.value.reduce((s, r) => s + r.amount_micros, 0))}。`,
    onOk: async () => {
      submitting.value = true
      try {
        lastResult.value = await submitBankImport(imp.id)
        Message.success(`已提交 ${lastResult.value.done} 行${lastResult.value.failed ? `，${lastResult.value.failed} 行未成功（原因见下方）` : ''}`)
        current.value = await getBankImport(imp.id)
        void imports.reload()
      } catch {
        /* 已提示 */
      } finally {
        submitting.value = false
      }
    },
  })
}
async function doVoid() {
  if (!current.value) return
  try {
    current.value = await voidBankImport(current.value.id)
    Message.success('已作废该导入')
    void imports.reload()
  } catch {
    /* 已提示 */
  }
}

// ---- 配不上 / 关单后到账 ----
const rows = ref<BankRow[]>([])
const rowsLoading = ref(false)
async function loadRows() {
  const st = tab.value === 'late' ? 'late' : 'unmatched'
  rowsLoading.value = true
  try {
    rows.value = (await listBankRows(st, { silent: true })).items
  } catch (e) {
    toastErr(e)
  } finally {
    rowsLoading.value = false
  }
}
const act = ref<{ id: string; action: 'late_credit' | 'late_return' | 'dismiss' } | null>(null)
const actVisible = ref(false)
const ACT_TEXT = {
  late_credit: {
    title: '补单入账',
    get tip() {
      return fourEyesText('恢复订单并生成入账记录，须经其他财务复核后入账。', '恢复订单并生成入账记录，需核对确认后入账。')
    },
    ok: '补单入账',
  },
  late_return: { title: '登记已原路退回', tip: '在网银将款项原路退回付款方后在此登记，不影响用户钱包。', ok: '登记已退回' },
  dismiss: { title: '标为不处理', tip: '如非平台款项、已在原页面人工登记等，请写明原因。', ok: '标为不处理' },
} as const
function openAct(id: string, action: 'late_credit' | 'late_return' | 'dismiss') {
  act.value = { id, action }
  actVisible.value = true
}
async function doAct(note: string) {
  if (!act.value) return
  await handleBankRow(act.value.id, act.value.action, note)
  Message.success('已处理')
  await loadRows()
}

// ---- 文件格式 ----
const formats = ref<BankFormats | null>(null)
async function loadFormats() {
  try {
    formats.value = await getBankFormats({ silent: true })
  } catch (e) {
    toastErr(e)
  }
}

function load() {
  if (tab.value === 'export') {
    void loadPayables()
    void batches.reload()
  } else if (tab.value === 'imports') void imports.reload()
  else void loadRows()
}
watch(tab, load)
onMounted(() => {
  load()
  void loadFormats()
})

const refLabel = (r: BankRow) =>
  r.ref_type === 'settlement_request' ? '结算申请' : r.ref_type === 'po_payment' ? '采购付款批次' : r.ref_type === 'recharge_order' ? '充值订单' : ''
</script>

<template>
  <div class="st-page">
    <PageHeader description="导出网银代发文件，导入回单与流水自动配对。" help="待付款项可一键生成网银代发文件；付款后导入回单或网银流水，系统按单号、金额与账号尾号自动匹配，核对后提交。系统不直连银行。" />
    <div class="st-card">
      <a-tabs v-model:active-key="tab">
        <a-tab-pane key="export" title="导出代发文件" />
        <a-tab-pane key="imports" title="导入回单 / 流水" />
        <a-tab-pane key="unmatched" title="未匹配记录" />
        <a-tab-pane key="late" title="关单后到账款项" />
      </a-tabs>

      <template v-if="tab === 'export'">
        <a-alert class="bf-tip">
          勾选待付款项生成网银代发文件，文件含收款账号全号，保留 {{ formats?.retention_hours ?? 24 }} 小时。
        </a-alert>
        <div class="bf-bar">
          <span>已选 {{ picked.length }} 笔，合计 <b>{{ formatMoney(pickedTotal) }}</b></span>
          <a-button type="primary" :loading="exporting" :disabled="!picked.length" @click="doExport">生成代发文件</a-button>
        </div>
        <a-table size="small"
          v-model:selected-keys="picked"
          row-key="_key"
          :data="payRows"
          :loading="payLoading"
          :pagination="false"
          :row-selection="{ type: 'checkbox', showCheckedAll: true }"
          :scroll="{ x: 960 }"
        >
          <template #empty><EmptyState title="没有待付款" /></template>
          <template #columns>
            <a-table-column title="单号" :width="240">
              <template #cell="{ record }">
                <div class="st-num">{{ record.ref_no }}</div>
                <div class="bf-sub">{{ record.label }}<a-tag v-if="record.system_reviewed" size="small" color="cyan" class="bf-ml">系统已审核</a-tag></div>
              </template>
            </a-table-column>
            <a-table-column title="收款方" :width="220">
              <template #cell="{ record }">{{ record.payee_name }}<div class="bf-sub">{{ record.bank_name }} 尾号 {{ record.account_no_tail }}</div></template>
            </a-table-column>
            <a-table-column title="金额" :width="140" align="right"><template #cell="{ record }">{{ formatMoney(record.amount_micros) }}</template></a-table-column>
            <a-table-column title="能否导出">
              <template #cell="{ record }">
                <a-tag v-if="record.exportable" color="green">可导出</a-tag>
                <span v-else class="bf-warn">{{ record.blocked_reason }}</span>
                <div v-if="record.prev_downloaded_batch" class="bf-warn">曾在已作废的批次 {{ record.prev_downloaded_batch }} 中下载，导出前请在网银核对未付款</div>
              </template>
            </a-table-column>
          </template>
        </a-table>

        <h4 class="bf-h">代发批次</h4>
        <a-table size="small" row-key="id" :data="batches.items.value" :loading="batches.loading.value" :pagination="batches.pager" :scroll="{ x: 960 }"
          @page-change="batches.onPageChange" @page-size-change="batches.onPageSizeChange">
          <template #empty><EmptyState title="暂无代发批次" /></template>
          <template #columns>
            <a-table-column title="批次" :width="230"><template #cell="{ record }"><span class="st-num">{{ record.batch_no }}</span><div class="bf-sub">{{ t(record.created_at) }} {{ record.created_by_name }}</div></template></a-table-column>
            <a-table-column title="笔数 / 合计" :width="180"><template #cell="{ record }">{{ record.item_count }} 笔 / {{ formatMoney(record.total_micros) }}<div class="bf-sub">已登记付款 {{ record.paid_count }} 笔</div></template></a-table-column>
            <a-table-column title="状态" :width="200">
              <template #cell="{ record }">
                <a-tag :color="BATCH_STATUS[record.status as keyof typeof BATCH_STATUS].color">{{ BATCH_STATUS[record.status as keyof typeof BATCH_STATUS].label }}</a-tag>
                <div v-if="record.error" class="bf-warn">{{ record.error }}</div>
                <div v-else-if="record.purged_at" class="bf-sub">文件已过保留期清空</div>
                <div v-else-if="record.cancel_reason" class="bf-sub">{{ record.cancel_reason }}</div>
                <div v-if="record.status !== 'canceled' && record.cancel_requested_by" class="bf-warn">
                  {{ record.cancel_requested_by_name }} 提出作废：{{ record.cancel_request_reason }}{{ fourEyesText('（待他人确认）', '（待确认）') }}
                </div>
              </template>
            </a-table-column>
            <a-table-column title="下载"><template #cell="{ record }">已下载 {{ record.download_count }} 次</template></a-table-column>
            <a-table-column title="操作" :width="170" fixed="right">
              <template #cell="{ record }">
                <a-space>
                  <a-link :disabled="!record.downloadable" @click="download(record.id)">下载</a-link>
                  <a-link v-if="record.status !== 'canceled'" status="danger" @click="(cancelId = record.id), (cancelVisible = true)">
                    {{ twoStep(record) ? (record.cancel_requested_by ? '确认作废' : '提出作废') : '作废' }}
                  </a-link>
                </a-space>
              </template>
            </a-table-column>
          </template>
        </a-table>
      </template>

      <template v-else-if="tab === 'imports'">
        <a-alert class="bf-tip">
          导入回单或网银流水，系统按单号、金额与账号尾号自动匹配。
        </a-alert>
        <div class="bf-bar">
          <a-radio-group v-model="kind" type="button">
            <a-radio value="receipt">回单 / 代发结果（付款）</a-radio>
            <a-radio value="statement">网银流水（收款）</a-radio>
          </a-radio-group>
          <label class="bf-upload">
            <a-button type="primary" :loading="uploading" @click="fileInput?.click()">选择 CSV 文件导入</a-button>
            <input ref="fileInput" type="file" accept=".csv,text/csv" hidden @change="onFile" />
          </label>
          <a-popover v-if="formats" trigger="click" position="bottom" :content-style="{ maxWidth: '420px' }">
            <a-link>查看列格式</a-link>
            <template #content>
              <div class="bf-fmt">
                <div class="bf-fmt__t">{{ kind === 'receipt' ? '回单 / 代发结果' : '网银流水' }}（{{ formats[kind].name }}）</div>
                <div class="bf-sub">表头在第 {{ formats[kind].header_row }} 行，金额单位：{{ formats[kind].amount_unit === 'fen' ? '分' : '元' }}</div>
                <div v-for="(names, f) in formats[kind].columns" :key="f" class="bf-sub">{{ names.join(' / ') }}</div>
                <div class="bf-fmt__t bf-gap">代发文件（导出）</div>
                <div class="bf-sub">{{ formats.payout.columns.map((c) => c.title).join('，') }}</div>
              </div>
            </template>
          </a-popover>
          <a-dropdown v-if="formats?.samples?.length">
            <a-link>下载样例文件</a-link>
            <template #content>
              <a-doption v-for="smp in formats.samples" :key="smp.name"><a :href="smp.url" target="_blank" rel="noopener" class="bf-dl">{{ smp.label }}</a></a-doption>
            </template>
          </a-dropdown>
          <span class="bf-sub">仅支持 UTF-8 编码的 CSV 文件</span>
        </div>
        <a-table size="small" row-key="id" :data="imports.items.value" :loading="imports.loading.value" :pagination="imports.pager" :scroll="{ x: 960 }"
          @page-change="imports.onPageChange" @page-size-change="imports.onPageSizeChange">
          <template #empty><EmptyState title="暂无导入记录" /></template>
          <template #columns>
            <a-table-column title="导入单号" :width="230"><template #cell="{ record }"><span class="st-num">{{ record.import_no }}</span><div class="bf-sub">{{ record.file_name }}</div></template></a-table-column>
            <a-table-column title="类型" :width="110"><template #cell="{ record }">{{ record.kind === 'receipt' ? '回单' : '流水' }}</template></a-table-column>
            <a-table-column title="行数 / 合计" :width="170"><template #cell="{ record }">{{ record.row_count }} 行 / {{ formatMoney(record.total_micros) }}</template></a-table-column>
            <a-table-column title="配对情况">
              <template #cell="{ record }">
                <a-space wrap size="mini">
                  <template v-for="(n, k) in record.counts" :key="k">
                    <a-tag v-if="n" size="small" :color="ROW_STATE[k as keyof typeof ROW_STATE]?.color">{{ ROW_STATE[k as keyof typeof ROW_STATE]?.label }} {{ n }}</a-tag>
                  </template>
                </a-space>
              </template>
            </a-table-column>
            <a-table-column title="导入" :width="150"><template #cell="{ record }">{{ t(record.created_at) }}<div class="bf-sub">{{ record.uploaded_by_name }}</div></template></a-table-column>
            <a-table-column title="" :width="90" fixed="right"><template #cell="{ record }"><a-link @click="openImport(record.id)">核对</a-link></template></a-table-column>
          </template>
        </a-table>
      </template>

      <template v-else-if="tab === 'unmatched' || tab === 'late'">
        <a-alert class="bf-tip">
          <template v-if="tab === 'unmatched'">
            未匹配记录请在原业务页面处理后标记。
          </template>
          <template v-else>
            订单关闭后到账的款项，可补单入账或原路退回。
          </template>
        </a-alert>
        <a-table size="small" row-key="id" :data="rows" :loading="rowsLoading" :pagination="false" :scroll="{ x: 1100 }">
          <template #empty><EmptyState title="暂无待处理记录" /></template>
          <template #columns>
            <a-table-column title="流水号" :width="180"><template #cell="{ record }"><span class="st-num">{{ record.serial }}</span><div class="bf-sub">{{ record.import_no }} 第 {{ record.line }} 行</div></template></a-table-column>
            <a-table-column title="日期" :width="110"><template #cell="{ record }">{{ record.date ?? '—' }}</template></a-table-column>
            <a-table-column title="对方" :width="200"><template #cell="{ record }">{{ record.counter_name || '—' }}<div class="bf-sub">尾号 {{ record.account_no_tail || '—' }}</div></template></a-table-column>
            <a-table-column title="金额" :width="130" align="right"><template #cell="{ record }">{{ formatMoney(record.amount_micros) }}</template></a-table-column>
            <a-table-column title="用途 / 附言" :width="220"><template #cell="{ record }">{{ record.memo }}</template></a-table-column>
            <a-table-column title="原因">
              <template #cell="{ record }">
                <a-tag size="small" :color="ROW_STATE[record.state as keyof typeof ROW_STATE].color">{{ ROW_STATE[record.state as keyof typeof ROW_STATE].label }}</a-tag>
                <div>{{ record.reason }}</div>
                <a-tag v-if="record.blocks_manual" size="small" color="red">不可登记</a-tag>
                <div v-if="record.ref_no" class="bf-sub">{{ refLabel(record) }} {{ record.ref_no }}</div>
                <div v-if="record.error" class="bf-warn">{{ record.error }}</div>
              </template>
            </a-table-column>
            <a-table-column title="操作" :width="190" fixed="right">
              <template #cell="{ record }">
                <a-space v-if="tab === 'late'">
                  <a-link @click="openAct(record.id, 'late_credit')">补单入账</a-link>
                  <a-link @click="openAct(record.id, 'late_return')">已原路退回</a-link>
                </a-space>
                <a-tooltip v-else-if="record.blocks_manual && !isSuper" content="收款账号或户名与记录不符，须经超管核实后标记">
                  <a-link disabled>标为不处理</a-link>
                </a-tooltip>
                <a-link v-else @click="openAct(record.id, 'dismiss')">标为不处理</a-link>
              </template>
            </a-table-column>
          </template>
        </a-table>
      </template>

    </div>

    <a-drawer v-model:visible="drawer" width="min(960px, 100vw)" :footer="false" unmount-on-close>
      <template #title>导入 {{ current?.import_no }}（{{ current?.kind === 'receipt' ? '回单 / 代发结果' : '网银流水' }}）</template>
      <template v-if="current">
        <a-space wrap class="bf-bar">
          <span>{{ current.row_count }} 行，合计 {{ formatMoney(current.total_micros) }}</span>
          <span v-if="current.declared_count != null" class="bf-sub">文件「合计」行：{{ current.declared_count }} 笔 / {{ current.declared_total_micros != null ? formatMoney(current.declared_total_micros) : '—' }}（已核对一致）</span>
          <a-button type="primary" :disabled="!matchedRows.length || current.status === 'voided'" :loading="submitting" @click="doSubmit">提交 {{ matchedRows.length }} 行</a-button>
          <a-button v-if="current.status === 'pending'" status="danger" @click="doVoid">作废该导入</a-button>
        </a-space>
        <a-alert v-for="b in current.batches ?? []" :key="b.batch_no" :type="b.complete ? 'success' : 'warning'" class="bf-tip">
          代发批次 {{ b.batch_no }}：批次 {{ b.batch_count }} 笔 {{ formatMoney(b.batch_total_micros) }}，本文件已匹配 {{ b.matched_count }} 笔 {{ formatMoney(b.matched_total_micros) }}
          {{ b.complete ? '，笔数与金额一致' : '，存在未匹配记录，原因见下方' }}
        </a-alert>
        <a-alert v-if="lastResult && lastResult.failed" type="warning" class="bf-tip">
          <div v-for="r in lastResult.rows.filter((x) => !x.ok)" :key="r.id">第 {{ r.line }} 行 {{ r.ref_no }}：{{ r.note }}</div>
        </a-alert>
        <a-table row-key="id" :data="current.rows ?? []" :pagination="{ pageSize: 50 }" :scroll="{ x: 1100 }" size="small">
          <template #columns>
            <a-table-column title="行" :width="60"><template #cell="{ record }">{{ record.line }}</template></a-table-column>
            <a-table-column title="流水号 / 日期" :width="170"><template #cell="{ record }"><span class="st-num">{{ record.serial }}</span><div class="bf-sub">{{ record.date ?? '今天' }}</div></template></a-table-column>
            <a-table-column title="对方" :width="190"><template #cell="{ record }">{{ record.counter_name }}<div class="bf-sub">尾号 {{ record.account_no_tail || '—' }}</div></template></a-table-column>
            <a-table-column title="金额" :width="120" align="right"><template #cell="{ record }">{{ formatMoney(record.amount_micros) }}<div v-if="!record.result_ok" class="bf-warn">银行处理失败</div></template></a-table-column>
            <a-table-column title="匹配单据" :width="220"><template #cell="{ record }"><template v-if="record.ref_no">{{ refLabel(record) }}<div class="st-num">{{ record.ref_no }}</div></template><span v-else>—</span></template></a-table-column>
            <a-table-column title="结果">
              <template #cell="{ record }">
                <a-tag size="small" :color="ROW_STATE[record.state as keyof typeof ROW_STATE].color">{{ ROW_STATE[record.state as keyof typeof ROW_STATE].label }}</a-tag>
                <div v-if="record.reason">{{ record.reason }}</div>
                <div v-if="record.handle_note" class="bf-sub">{{ record.handle_note }}</div>
                <div v-if="record.error" class="bf-warn">{{ record.error }}</div>
              </template>
            </a-table-column>
          </template>
        </a-table>
      </template>
    </a-drawer>

    <ReasonModal v-model:visible="cancelVisible" :title="cancelTitle" danger :tip="cancelTip"
      :options="cancelTarget?.cancel_requested_by ? ['已在网银核对，该批次未提交', '已被银行整批退回', '其他'] : ['尚未提交网银，需修改', '文件丢失或过期，已核对网银未提交', '其他']"
      :submit="doCancel" />
    <ReasonModal v-if="act" v-model:visible="actVisible" :title="ACT_TEXT[act.action].title" :tip="ACT_TEXT[act.action].tip" :ok-text="ACT_TEXT[act.action].ok"
      label="说明" :submit="doAct" />
  </div>
</template>

<style scoped>
.bf-tip { margin: 12px 0; }
.bf-bar { display: flex; align-items: center; gap: 12px; flex-wrap: wrap; margin: 12px 0; }
.bf-sub { color: var(--color-text-3); font-size: 12px; }
.bf-warn { color: rgb(var(--orangered-6)); font-size: 12px; }
.bf-ml { margin-left: 4px; }
.bf-h { margin: 24px 0 8px; }
.bf-desc { margin-top: 16px; }
.bf-upload { display: inline-block; }
.bf-fmt { display: flex; flex-direction: column; gap: 2px; }
.bf-fmt__t { font-weight: 600; font-size: 13px; }
.bf-gap { margin-top: 8px; }
.bf-dl { color: inherit; text-decoration: none; }
</style>
