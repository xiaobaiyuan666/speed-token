<script setup lang="ts">
/**
 * 采购对账单与发票（照百度词元所的对账、发票流程）：
 * 后付月结与允许超额的采购单，每月 3 日（北京时间）出上一个自然月的对账单（用量、采购成本、扣款、应付净额）；
 * 供应商在卖家中心确认或提异议，确认期满没回视为确认。确认后财务登记专票（号码、金额 = 应付净额、税率、开票日期、附件），
 * 再生成「结清应付」付款批次，到付款台账登记付款，生效即「已付款」。登记前自动查验发票：作废、红冲、查无此票、与对账单不符的拦下；
 * 查验服务不可用时勾选「已人工查验」并写原因后才能登记。
 * 异议处理：重出（原单作废、按台账重出新单）或维持（回到待确认、确认期重新起算）；第二次起的异议须超管处理。
 * 用法：采购单详情传 poId；平台采购「对账单与发票」页签不传；审批中心传 status + compact。
 */
import { TAX_RATE_ALLOWED, TAX_RATE_REVIEW } from '@/utils/supplier'
import { computed, h, onMounted, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { Message, Modal, Notification } from '@arco-design/web-vue'
import dayjs from 'dayjs'
import Money from '@/components/Money.vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import {
  invoicePOStatement,
  listPOStatementChecks,
  listPOStatements,
  payPOStatement,
  resolvePOStatement,
  type InvoiceCheck,
  type POStatement,
  type POStatementStatus,
} from '@/api/admin/procurement'
import { INVOICE_VERIFY_MAP } from '@/utils/supplier'
import type { AdminUploadedFile } from '@/api/admin/files'
import { formatTime } from '@/utils/format'
import { errMsg, toastErr } from '../admin2/helpers'
import { usePaged } from '../admin2/usePaged'
import LabelTag from '../admin2/LabelTag.vue'
import FileLink from '../admin2/FileLink.vue'
import AdminUpload from '../admin2/AdminUpload.vue'
import { microsToYuanInput, pctToPpm, ppmPct, STMT_STATUS, yuanFenToMicros } from './labels'
import DeductionDrawer from './DeductionDrawer.vue'
import { useRowClick } from '@/composables/row-click'

/** 供应商发票状态（供应商发票并入本页，作为「发票」列的一行状态） */
const SUPPLIER_INV_TEXT: Record<string, string> = { pending: '待核对', accepted: '已确认', rejected: '已驳回', withdrawn: '已撤回' }
const props = defineProps<{ poId?: string; status?: POStatementStatus; compact?: boolean; onlyUnpaid?: boolean }>()
/** 对账单负净额转成的追偿，点开扣款单抽屉看追偿台账、做抵扣与收款 */
const recVisible = ref(false)
const recId = ref('')
function openRecovery(id: string) {
  recId.value = id
  recVisible.value = true
}
const emit = defineEmits<{ changed: [] }>()
const router = useRouter()
const admin = useAdminSessionStore()
const isFinance = computed(() => admin.hasRole(['finance']))
const isSuper = computed(() => admin.role === 'super')

const filters = reactive({ status: (props.status ?? '') as POStatementStatus | '', period: '' })
const list = usePaged<POStatement>((pq) =>
  listPOStatements({ ...pq, po_id: props.poId, status: (props.status ?? filters.status) || undefined, period: filters.period || undefined }),
)
/** 审批中心「待生成付款」：已登记发票且还没有付款批次的 */
const rows = computed(() => (props.onlyUnpaid ? list.items.value.filter((x) => !x.payment_id) : list.items.value))
function search() {
  list.reload()
}
function refresh() {
  list.load()
  emit('changed')
}
onMounted(search)
watch(
  () => props.status,
  () => search(),
)

const can = (x: POStatement) => ({
  resolve: x.status === 'disputed' && (x.dispute_count >= 2 ? isSuper.value : isFinance.value),
  // 供应商已上传、待核对的发票先在「供应商发票」里处理，这里不再手工登记
  invoice: isFinance.value && x.status === 'confirmed' && x.net_payable_micros > 0 && x.supplier_invoice?.status !== 'pending',
  pay: isFinance.value && x.status === 'invoiced' && !x.payment_id,
})

// ---- 详情 ----
const cur = ref<POStatement | null>(null)
const dv = ref(false)
function open(x: POStatement) {
  cur.value = x
  checks.value = null
  dv.value = true
}
function updated(x: POStatement, msg: string) {
  if (msg) Message.success(msg)
  cur.value = x
  checks.value = null
  refresh()
}
/** 发票查验记录（点开才查） */
const checks = ref<InvoiceCheck[] | null>(null)
const checksLoading = ref(false)
async function loadChecks() {
  if (!cur.value) return
  checksLoading.value = true
  try {
    checks.value = (await listPOStatementChecks(cur.value.id, { silent: true })).items ?? []
  } catch (e) {
    toastErr(e)
  } finally {
    checksLoading.value = false
  }
}

// ---- 异议处理 ----
const rv = ref(false)
const rf = reactive({ action: 'maintain' as 'reissue' | 'maintain', note: '' })
const rerr = ref('')
const rLoading = ref(false)
function openResolve(x: POStatement) {
  cur.value = x
  Object.assign(rf, { action: 'maintain', note: '' })
  rerr.value = ''
  rv.value = true
}
async function doResolve() {
  if (!cur.value) return false
  rerr.value = rf.note.trim() ? '' : '请写处理依据（供应商可见）'
  if (rerr.value) return false
  rLoading.value = true
  try {
    const x = await resolvePOStatement(cur.value.id, { action: rf.action, note: rf.note.trim() }, { silent: true })
    updated(x, rf.action === 'reissue' ? '已作废原单并按台账重出，新单待供应商确认' : '已维持原单，确认期重新起算')
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    rLoading.value = false
  }
}

// ---- 登记发票 ----
const iv = ref(false)
const ifm = reactive({
  invoice_no: '',
  invoice_code: '',
  check_code: '',
  amount: '',
  tax: '',
  tax_pct: 6 as number | undefined,
  invoice_date: '',
  manual: false,
  manual_reason: '',
})
/** 查验服务不可用（后端 400「人工查验」）后才显示人工查验的勾选与原因 */
const needManual = ref(false)
const ifiles = ref<AdminUploadedFile[]>([])
const ierr = reactive<Record<string, string>>({})
const iLoading = ref(false)
function openInvoice(x: POStatement) {
  cur.value = x
  Object.assign(ifm, {
    invoice_no: '',
    invoice_code: '',
    check_code: '',
    amount: microsToYuanInput(x.net_payable_micros),
    tax: '',
    tax_pct: 6,
    invoice_date: dayjs().format('YYYY-MM-DD'),
    manual: false,
    manual_reason: '',
  })
  needManual.value = false
  ifiles.value = []
  Object.keys(ierr).forEach((k) => delete ierr[k])
  iv.value = true
}
async function doInvoice() {
  const x = cur.value
  if (!x) return false
  Object.keys(ierr).forEach((k) => delete ierr[k])
  const amt = yuanFenToMicros(ifm.amount)
  const tax = pctToPpm(ifm.tax_pct)
  if (!ifm.invoice_no.trim()) ierr.invoice_no = '请填发票号码'
  if (!amt) ierr.amount = '请填价税合计，精确到分'
  else if (amt !== x.net_payable_micros) ierr.amount = `应等于对账单应付净额 ¥${microsToYuanInput(x.net_payable_micros)}`
  if (tax === null || tax < 0 || tax > 1_000_000) ierr.tax = '请填税率（0～100%）'
  // （增值税法第 10 条）：采购发票常规税率只有 6%、3%、1%、免税；9%、13% 后端要求勾选人工查验并写原因
  else if (!TAX_RATE_ALLOWED.has(tax)) ierr.tax = '采购发票税率只能是 6%、3%、1%、免税（0）；9%、13% 须人工核实'
  else if (TAX_RATE_REVIEW.has(tax)) needManual.value = true
  if (!ifm.invoice_date) ierr.invoice_date = '请选开票日期'
  if (!ifiles.value.length) ierr.file = '请上传发票附件'
  if (ifm.invoice_code.trim() && !/^(\d{10}|\d{12})$/.test(ifm.invoice_code.trim())) ierr.invoice_code = '发票代码是 10 位或 12 位数字（数电票留空）'
  if (ifm.check_code.trim() && !/^\d{6}$/.test(ifm.check_code.trim())) ierr.check_code = '校验码填后 6 位数字'
  const taxAmt = ifm.tax.trim() ? yuanFenToMicros(ifm.tax) : null
  if (ifm.tax.trim() && taxAmt === null) ierr.tax_amt = '税额精确到分'
  if (needManual.value && ifm.manual && [...ifm.manual_reason.trim()].length < 5) ierr.manual = '请写人工查验的原因（5～200 字）'
  if (Object.keys(ierr).length) return false
  iLoading.value = true
  try {
    const r = await invoicePOStatement(
      x.id,
      {
        invoice_no: ifm.invoice_no.trim(),
        amount_micros: amt!,
        tax_rate_ppm: tax!,
        invoice_date: ifm.invoice_date,
        file_key: ifiles.value[0].key,
        invoice_code: ifm.invoice_code.trim() || undefined,
        check_code: ifm.check_code.trim() || undefined,
        tax_micros: taxAmt ?? undefined,
        manual_checked: needManual.value && ifm.manual ? true : undefined,
        manual_reason: needManual.value && ifm.manual ? ifm.manual_reason.trim() : undefined,
      },
      { silent: true },
    )
    const head = r.invoice_verify_status === 'matched' ? '发票查验一致，已登记' : '已登记发票（人工查验）'
    if (r.payment_id) {
      // 登记成功的同一事务里系统已生成付款批次（提示照实说，并给「去登记付款」直达）
      const pid = r.payment_id
      updated(r, '')
      Notification.success({
        title: `${head}，付款批次已生成`,
        content: `对账单 ${r.statement_no} 系统已生成应付结清批次。去付款台账登记付款（金额与收款账户已带好）。`,
        footer: () => h('a', { style: 'cursor:pointer', onClick: () => goPayments(pid) }, '去登记付款'),
        duration: 10000,
      })
    } else updated(r, `${head}；付款批次没有自动生成（例如超过应付余额或自动生成已关），请核对后点「生成付款」`)
    return true
  } catch (e) {
    const m = errMsg(e)
    // 查验服务不可用：显示人工查验的勾选与原因；查验不符、发票无效：原因写在弹窗里
    if (m.includes('人工查验')) needManual.value = true
    ierr.verify = m
    return false
  } finally {
    iLoading.value = false
  }
}

// ---- 生成付款 ----
function doPay(x: POStatement) {
  Modal.confirm({
    title: `生成付款 · ${x.statement_no}`,
    content: `生成一笔「结清应付」付款批次 ¥${microsToYuanInput(x.net_payable_micros)}，之后在付款台账登记付款，生效后对账单变为「已付款」。`,
    onOk: async () => {
      try {
        updated(await payPOStatement(x.id, { silent: true }), '已生成付款批次，请到付款台账登记付款')
      } catch (e) {
        toastErr(e)
      }
    },
  })
}
const goPayments = (pid?: string) => router.push({ path: '/admin/procurement', query: pid ? { tab: 'payments', register: pid } : { tab: 'payments' } })
const d = (v: string | null | undefined) => formatTime(v, 'YYYY-MM-DD HH:mm')
defineExpose({ refresh: () => list.load() })
/** 整行点开详情 */
const rowClick = useRowClick((r: any) => open(r))
</script>

<template>
  <div>
    <a-form v-if="!compact" :model="filters" layout="inline" class="sp-filter" @submit="search">
      <a-form-item label="状态">
        <a-select v-model="filters.status" allow-clear placeholder="全部" style="width: 160px" @change="search">
          <a-option v-for="(v, k) in STMT_STATUS" :key="k" :value="k">{{ v.label }}</a-option>
        </a-select>
      </a-form-item>
      <a-form-item label="账期">
        <a-month-picker v-model="filters.period" value-format="YYYY-MM" allow-clear style="width: 140px" @change="search" />
      </a-form-item>
    </a-form>
    <div v-if="!compact && !poId" class="sp-filter sp-hint">
      每月 3 日生成上月采购对账单，供应商 7 日内未确认视为确认。
      <a-tooltip content="每张采购单单独出具对账单并开具专票，不跨单合并或抵账；按入账时间归属月份。"><icon-question-circle class="sp-hint__icon" /></a-tooltip>
    </div>
    <a-table :row-class="rowClick.rowClass" @row-click="rowClick.onRowClick" size="small"
      row-key="id"
      :data="rows"
      :loading="list.loading.value"
      :pagination="list.pager"
      :scroll="{ x: 1350 }"
      @page-change="list.onPageChange"
      @page-size-change="list.onPageSizeChange"
    >
      <template #empty><a-empty :description="list.error.value ? '加载失败，请重试' : '没有对账单'" /></template>
      <template #columns>
        <a-table-column title="对账单号 / 账期" :width="200">
          <template #cell="{ record }">
            <a-link @click="open(record)">{{ record.statement_no }}</a-link>
            <a-tag v-if="record.is_final" size="small" color="purple" class="sp-ml">期末对账单</a-tag>
            <div v-if="record.is_final" class="sp-s">{{ d(record.cover_from) }} ~ {{ d(record.cover_to) }}</div>
            <div v-else class="sp-s">{{ record.period }}（{{ record.period_start }} ~ {{ record.period_end }}）</div>
          </template>
        </a-table-column>
        <a-table-column v-if="!poId" title="采购单 / 供应商" :width="190">
          <template #cell="{ record }">
            <a-link @click="router.push(`/admin/procurement/orders/${record.purchase_order_id}`)">{{ record.po_no }}</a-link>
            <div class="sp-s">{{ record.supplier?.display_name }}</div>
          </template>
        </a-table-column>
        <a-table-column title="采购成本" :width="120" align="right">
          <template #cell="{ record }"><Money :value="record.cost_micros" /><div class="sp-s">{{ record.records }} 条</div></template>
        </a-table-column>
        <a-table-column title="扣款 / 抵扣" :width="140" align="right">
          <template #cell="{ record }"><Money :value="record.deductions_micros" /> / <Money :value="record.offsets_micros" /></template>
        </a-table-column>
        <a-table-column title="应付净额" :width="120" align="right">
          <template #cell="{ record }">
            <Money :value="record.net_payable_micros" />
            <div v-if="record.to_recovery_micros && record.status === 'voided'" class="sp-s">原转追偿 <Money :value="record.to_recovery_micros" :tooltip="false" />，已随作废撤回</div>
            <div v-else-if="record.to_recovery_micros" class="sp-warn">为负，转追偿 <Money :value="record.to_recovery_micros" :tooltip="false" /></div>
          </template>
        </a-table-column>
        <a-table-column title="状态" :width="180">
          <template #cell="{ record }">
            <LabelTag :map="STMT_STATUS" :value="record.status" />
            <div v-if="record.status === 'pending_confirm'" class="sp-s">确认期至 {{ d(record.confirm_deadline) }}</div>
            <div v-if="record.auto_confirmed" class="sp-s">逾期视为确认</div>
            <div v-if="record.status === 'disputed'" class="sp-warn">第 {{ record.dispute_count }} 次异议{{ record.dispute_count >= 2 ? '（须超管处理）' : '' }}</div>
          </template>
        </a-table-column>
        <a-table-column title="发票" :width="170">
          <template #cell="{ record }">
            <template v-if="record.invoice_no">
              <span class="st-num">{{ record.invoice_no }}</span>
              <div class="sp-s">{{ record.invoice_date }} · 税率 {{ ppmPct(record.invoice_tax_rate_ppm) }}</div>
            </template>
            <span v-else-if="!record.supplier_invoice" class="sp-s">—</span>
            <div v-if="record.supplier_invoice" class="sp-s">供应商发票：{{ SUPPLIER_INV_TEXT[record.supplier_invoice.status] ?? record.supplier_invoice.status }}</div>
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="170" fixed="right">
          <template #cell="{ record }">
            <a-space>
              <a-link v-if="can(record).resolve" @click="openResolve(record)">处理异议</a-link>
              <a-link v-if="can(record).invoice" @click="openInvoice(record)">登记发票</a-link>
              <a-tag v-else-if="record.supplier_invoice?.status === 'pending'" size="small" class="st-tag st-tag--orange sp-tag-link" @click="router.push({ path: '/admin/procurement', query: { tab: 'statements', sub: 'invoices' } })">供应商已上传发票</a-tag>
              <a-link v-if="can(record).pay" @click="doPay(record)">生成付款</a-link>
              <a-link v-if="record.payment_id && record.status === 'invoiced'" @click="goPayments(record.payment_id)">去登记付款</a-link>
              <a-link @click="open(record)">详情</a-link>
            </a-space>
          </template>
        </a-table-column>
      </template>
    </a-table>

    <a-drawer v-model:visible="dv" width="min(560px, 100vw)" :footer="false" unmount-on-close>
      <template #title>
        采购对账单 {{ cur?.statement_no }} <a-tag v-if="cur?.is_final" color="purple" class="sp-ml">期末对账单</a-tag>
        <LabelTag v-if="cur" :map="STMT_STATUS" :value="cur.status" class="sp-ml" />
      </template>
      <template v-if="cur">
        <div class="sp-actions">
          <a-button v-if="can(cur).resolve" size="small" type="primary" @click="openResolve(cur)">处理异议</a-button>
          <a-button v-if="can(cur).invoice" size="small" type="primary" @click="openInvoice(cur)">登记发票</a-button>
          <a-button v-if="can(cur).pay" size="small" type="primary" @click="doPay(cur)">生成付款</a-button>
        </div>
        <a-alert v-if="cur.status === 'disputed'" type="warning" class="sp-gap">供应商异议：{{ cur.dispute_reason }}</a-alert>
        <a-alert v-if="cur.replaced_by" class="sp-gap">本单已作废，按台账重出为新单 <span class="st-num">{{ cur.replaced_by }}</span>。</a-alert>
        <a-alert v-if="(cur.supplier_overdue_micros ?? 0) > 0 && cur.status !== 'paid' && cur.status !== 'voided'" type="warning" class="sp-gap">
          该供应商有逾期未付的平台采购款 <Money :value="cur.supplier_overdue_micros!" :tooltip="false" />（退还未用预付或追偿，见「扣款与追偿」已逾期）。
          不同采购单之间不自动抵账。
        </a-alert>
        <a-descriptions :column="1" size="medium" bordered>
          <a-descriptions-item label="采购单"><span class="st-num">{{ cur.po_no }}</span> · {{ cur.supplier?.display_name }}</a-descriptions-item>
          <a-descriptions-item v-if="cur.is_final" label="覆盖期间（期末对账单）">
            {{ d(cur.cover_from) }} ~ {{ d(cur.cover_to) }}（北京时间）
          </a-descriptions-item>
          <a-descriptions-item v-else label="账期">{{ cur.period }}（{{ cur.period_start }} ~ {{ cur.period_end }}，北京时间）</a-descriptions-item>
          <a-descriptions-item label="用量记录">{{ cur.records }} 条</a-descriptions-item>
          <a-descriptions-item v-if="cur.opening_micros" label="期初应付（起算时已有）"><Money :value="cur.opening_micros" trim /></a-descriptions-item>
          <a-descriptions-item label="采购成本"><Money :value="cur.cost_micros" trim /></a-descriptions-item>
          <a-descriptions-item label="质量扣款（冲抵应付）"><Money :value="-cur.deductions_micros" signed /></a-descriptions-item>
          <a-descriptions-item label="预付到账抵扣应付"><Money :value="-cur.offsets_micros" signed /></a-descriptions-item>
          <a-descriptions-item label="多退预付转应付"><Money :value="cur.other_micros" signed /></a-descriptions-item>
          <a-descriptions-item label="上期结转"><Money :value="cur.carry_in_micros" signed /></a-descriptions-item>
          <a-descriptions-item v-if="cur.rounding_micros" label="尾差抹零（四舍五入到分）"><Money :value="cur.rounding_micros" signed trim /></a-descriptions-item>
          <a-descriptions-item label="应付净额（到分）"><b><Money :value="cur.net_payable_micros" /></b></a-descriptions-item>
          <a-descriptions-item v-if="cur.recovery_credit_micros" label="已收回追偿抵入（原单作废时）"><Money :value="cur.recovery_credit_micros" signed /></a-descriptions-item>
          <a-descriptions-item label="结转下期（净额为负时）"><Money :value="cur.carry_out_micros" signed /></a-descriptions-item>
          <a-descriptions-item v-if="cur.to_recovery_micros || cur.recovery" :label="cur.status === 'voided' ? '原转为追偿（已随作废撤回）' : '本期为负，转为追偿'">
            <Money :value="cur.to_recovery_micros" />
            <template v-if="cur.recovery">
              · 扣款单 <a-link @click="openRecovery(cur.recovery.deduction_id)">{{ cur.recovery.deduction_no }}</a-link>
              · 已收回 <Money :value="cur.recovery.recovered_micros - cur.recovery.withdrawn_micros" :tooltip="false" />
              <template v-if="cur.recovery.withdrawn_micros"> · 重出撤回 <Money :value="cur.recovery.withdrawn_micros" :tooltip="false" /></template>
              · 未收回 <Money :value="cur.recovery.outstanding_micros" :tooltip="false" />
            </template>
            <div v-if="cur.status === 'voided'" class="sp-s">本单已作废并重新生成，未收回的追偿已撤回，已收回部分抵入新对账单。</div>
            <div v-else class="sp-s">对账单净额为负时转为追偿应收，收回前采购单不予关闭。</div>
          </a-descriptions-item>
          <a-descriptions-item label="确认">
            <template v-if="cur.confirmed_at">{{ d(cur.confirmed_at) }}{{ cur.auto_confirmed ? '（逾期视为确认）' : '（供应商确认）' }}</template>
            <template v-else>确认期至 {{ d(cur.confirm_deadline) }}</template>
          </a-descriptions-item>
          <a-descriptions-item v-if="cur.resolve_note" label="异议处理">{{ cur.resolve_note }}</a-descriptions-item>
          <a-descriptions-item label="发票">
            <template v-if="cur.invoice_no">
              专票 <span class="st-num">{{ cur.invoice_code ? cur.invoice_code + ' ' : '' }}{{ cur.invoice_no }}</span> · <Money :value="cur.invoice_amount_micros" /> · 税率 {{ ppmPct(cur.invoice_tax_rate_ppm) }}
              <template v-if="cur.invoice_tax_micros != null">（税额 <Money :value="cur.invoice_tax_micros" :tooltip="false" />）</template> · {{ cur.invoice_date }}
              <FileLink :file-key="cur.invoice_file_key" text="发票附件" />
              <div v-if="cur.invoice_verify_status" class="sp-s">
                <LabelTag :map="INVOICE_VERIFY_MAP" :value="cur.invoice_verify_status" />
                <span v-if="cur.invoice_verify_note">{{ cur.invoice_verify_note }}</span>
              </div>
              <div v-if="cur.invoice_manual_reason" class="sp-s">人工查验原因：{{ cur.invoice_manual_reason }}</div>
            </template>
            <span v-else>—</span>
          </a-descriptions-item>
          <a-descriptions-item label="查验记录">
            <a-link v-if="!checks" :loading="checksLoading" @click="loadChecks">查看</a-link>
            <span v-else-if="!checks.length" class="sp-s">没有查验记录</span>
            <div v-for="c in checks || []" v-else :key="c.id" class="sp-s">
              {{ d(c.created_at) }} · {{ c.target === 'supplier_upload' ? '供应商上传' : '财务登记' }} · 号码 {{ c.query.invoice_number }} · <b>{{ c.outcome_text }}</b>
              <template v-if="c.reasons.length">：{{ c.reasons.join('；') }}</template>（{{ c.provider }}）
            </div>
          </a-descriptions-item>
          <a-descriptions-item label="付款">
            <template v-if="cur.paid_at">已付款 {{ d(cur.paid_at) }}</template>
            <template v-else-if="cur.payment_id">已生成付款批次，待在付款台账登记</template>
            <span v-else>—</span>
          </a-descriptions-item>
        </a-descriptions>
      </template>
    </a-drawer>

    <a-modal :mask-closable="false" v-model:visible="rv" title="处理对账单异议" :width="560" :ok-loading="rLoading" :on-before-ok="doResolve" unmount-on-close>
      <a-alert v-if="cur" type="warning" class="sp-gap">供应商异议：{{ cur.dispute_reason }}</a-alert>
      <a-form layout="vertical" :model="rf">
        <a-form-item label="处理方式" required>
          <a-radio-group v-model="rf.action" type="button">
            <a-radio value="maintain">维持原单</a-radio>
            <a-radio value="reissue">作废并按台账重出</a-radio>
          </a-radio-group>
          <template #extra>{{ rf.action === 'maintain' ? '回到「待供应商确认」，确认期重新起算。' : '原单作废，按当前台账重新生成一张对账单发给供应商确认。' }}</template>
        </a-form-item>
        <a-form-item label="处理依据（供应商可见）" required :validate-status="rerr ? 'error' : undefined" :help="rerr || undefined">
          <a-textarea v-model="rf.note" :max-length="1000" :auto-size="{ minRows: 3, maxRows: 6 }" />
        </a-form-item>
      </a-form>
    </a-modal>

    <a-modal :mask-closable="false" v-model:visible="iv" title="登记发票" :width="560" :ok-loading="iLoading" :on-before-ok="doInvoice" unmount-on-close>
      <a-alert class="sp-gap">登记供应商开来的增值税专用发票。价税合计须等于对账单应付净额；登记前系统自动查验，作废、红冲、查无此票或与对账单不符的会被拦下。</a-alert>
      <a-alert v-if="ierr.verify" :type="needManual ? 'warning' : 'error'" class="sp-gap">{{ ierr.verify }}</a-alert>
      <a-form layout="vertical" :model="ifm">
        <a-row :gutter="12">
          <a-col :span="12">
            <a-form-item label="发票代码" :validate-status="ierr.invoice_code ? 'error' : undefined" :help="ierr.invoice_code || '数电票没有代码，留空'">
              <a-input v-model="ifm.invoice_code" :max-length="12" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item label="发票号码" required :validate-status="ierr.invoice_no ? 'error' : undefined" :help="ierr.invoice_no || undefined">
              <a-input v-model="ifm.invoice_no" :max-length="64" />
            </a-form-item>
          </a-col>
        </a-row>
        <a-row :gutter="12">
          <a-col :span="12">
            <a-form-item label="价税合计（元）" required :validate-status="ierr.amount ? 'error' : undefined" :help="ierr.amount || undefined">
              <a-input v-model="ifm.amount" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item label="税率" required :validate-status="ierr.tax ? 'error' : undefined" :help="ierr.tax || '模型调用属于信息技术服务 6%；小规模 3% / 1%；免税填 0。9%、13% 须人工核实'">
              <a-input-number v-model="ifm.tax_pct" :min="0" :max="100" :precision="2" style="width: 100%"><template #suffix>%</template></a-input-number>
            </a-form-item>
          </a-col>
        </a-row>
        <a-row :gutter="12">
          <a-col :span="12">
            <a-form-item label="税额（元，选填）" :validate-status="ierr.tax_amt ? 'error' : undefined" :help="ierr.tax_amt || '不填按价税合计和税率算'">
              <a-input v-model="ifm.tax" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item label="校验码后 6 位（选填）" :validate-status="ierr.check_code ? 'error' : undefined" :help="ierr.check_code || '专票可不填'">
              <a-input v-model="ifm.check_code" :max-length="6" />
            </a-form-item>
          </a-col>
        </a-row>
        <a-form-item label="开票日期" required :validate-status="ierr.invoice_date ? 'error' : undefined" :help="ierr.invoice_date || undefined">
          <a-date-picker v-model="ifm.invoice_date" value-format="YYYY-MM-DD" style="width: 100%" />
        </a-form-item>
        <template v-if="needManual">
          <a-checkbox v-model="ifm.manual" class="sp-gap">已在国家税务总局全国增值税发票查验平台人工查验，结果一致</a-checkbox>
          <a-form-item v-if="ifm.manual" label="人工查验的原因" required :validate-status="ierr.manual ? 'error' : undefined" :help="ierr.manual || '5～200 字，写进审计日志'">
            <a-input v-model="ifm.manual_reason" :max-length="200" placeholder="例如：查验服务超时，已在税务总局查验平台核对一致" />
          </a-form-item>
        </template>
        <a-form-item label="发票附件" required :validate-status="ierr.file ? 'error' : undefined" :help="ierr.file || 'PDF / JPG / PNG，≤10MB'">
          <AdminUpload v-model="ifiles" purpose="payout_voucher" />
        </a-form-item>
      </a-form>
    </a-modal>
    <DeductionDrawer v-model:visible="recVisible" :deduction-id="recId" @changed="refresh" />
  </div>
</template>

<style scoped>
.sp-filter { margin-bottom: 12px; }
.sp-s { font-size: 12px; color: var(--st-text-3); }
.sp-warn { font-size: 12px; color: var(--st-danger); }
.sp-ml { margin-left: 8px; }
.sp-gap { margin-bottom: 12px; }
.sp-actions { display: flex; gap: 8px; margin-bottom: 12px; }
.sp-actions:empty { display: none; }
.sp-hint { font-size: 12px; color: var(--st-text-3); }
.sp-hint__icon { margin-left: 4px; cursor: help; vertical-align: -2px; }
.sp-tag-link { cursor: pointer; }
</style>
