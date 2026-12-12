<script setup lang="ts">
/**
 * 卖家中心「采购对账单」详情（照词元所「账单 → 对账 → 专票 → 付款」）。
 * 站内信 po_statement 的落地页 /sell/po-statements/:id。
 * 后付月结与允许超出预付的采购单，按北京时间自然月出单：用量条数、采购成本、扣款、预付抵扣、上期结转、应付净额。
 * 确认期内「确认」或「提异议」，逾期视为确认；确认后平台登记专票、付款，这里看发票与付款状态。
 * 净额为负（扣款多于成本）：还有下一期的结转下期；期末对账单（或终止后最后一张月度单）确认时负数转为追偿应收，
 * 这里显示「本期为负，转为追偿 x 元」并链接到追偿（扣款单详情 /sell/po-deductions/:id）。
 * 接口：GET /api/console/sell/po-statements/{id}；POST …/confirm、…/dispute。
 * 确认后、应付净额 > 0 时在这里上传增值税专票（附件、代码、号码、金额、税额、开票日期）；价税合计须等于应付净额，
 * 不等时页面直接提示差额、不能提交；提交后「待财务核对」，查验状态「待查验」（查验接口另一模块接入）；财务确认即视同平台登记发票。
 * 接口：GET / POST …/po-statements/{id}/invoices；POST /po-supplier-invoices/{id}/withdraw。
 */
import { computed, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import Money from '@/components/Money.vue'
import EmptyState from '@/components/EmptyState.vue'
import { isApiError } from '@/api/errors'
import { confirmSellerStatement, disputeSellerStatement, getSellerStatement, type SellerPOStatement } from '@/api/console/sell-purchase-orders'
import { formatMoney, formatNumber, formatPpm, formatTime } from '@/utils/format'
import { errMsg } from './Statements/helpers'
import { leftText, STATEMENT_STATUS } from './PurchaseOrders/labels'
import { listStatementInvoices, recheckStatementInvoice, submitStatementInvoice, withdrawStatementInvoice, type SellerPOInvoice } from '@/api/console/sell-supplier'
import { fenYuanToMicros, INVOICE_STATUS, INVOICE_VERIFY } from '@/utils/supplier'
import UploadField, { type UploadedItem } from './Account/UploadField.vue'

const route = useRoute()
const router = useRouter()
const id = computed(() => String(route.params.id ?? ''))

const loading = ref(true)
const notFound = ref(false)
const loadError = ref('')
const s = ref<SellerPOStatement | null>(null)

async function load() {
  if (!id.value) return
  loading.value = true
  loadError.value = ''
  notFound.value = false
  try {
    s.value = await getSellerStatement(id.value, { silent: true })
    void loadInvoices()
  } catch (e) {
    if (isApiError(e) && (e.status === 404 || e.code === 'not_found')) notFound.value = true
    else loadError.value = errMsg(e, '对账单加载失败')
  } finally {
    loading.value = false
  }
}
watch(id, () => void load(), { immediate: true })

const status = computed(() => (s.value ? STATEMENT_STATUS[s.value.status] : null))
const canAct = computed(() => {
  const x = s.value
  return !!x && x.status === 'pending_confirm' && new Date(x.confirm_deadline).getTime() > Date.now()
})
/** 计算过程一行行列出（扣减项显示为负数） */
const lines = computed(() => {
  const x = s.value
  if (!x) return []
  const out: { k: string; v: number; hint: string; detail?: boolean }[] = []
  if (x.opening_micros) out.push({ k: '期初应付', v: x.opening_micros, hint: '开始按月出对账单时已有、还没付的平台应付，只在第一张对账单上' })
  out.push({ k: x.is_final ? '期内采购成本' : '本月采购成本', v: x.cost_micros, hint: `${formatNumber(x.records)} 条用量记平台应付（后付或超出预付部分）的采购成本` })
  if (x.deductions_micros) out.push({ k: '质量扣款', v: -x.deductions_micros, hint: '本月生效、冲抵平台应付的扣款' })
  if (x.offsets_micros) out.push({ k: '预付抵扣', v: -x.offsets_micros, hint: '本月到账的预付先抵应付' })
  if (x.other_micros) out.push({ k: '其他应付', v: x.other_micros, hint: '例如结清时多退还的部分转回应付' })
  if (x.carry_in_micros) out.push({ k: '上期结转', v: x.carry_in_micros, hint: '上期扣款多于应付，结转到本期抵减' })
  if (x.recovery_credit_micros) out.push({ k: '已收回追偿抵入', v: x.recovery_credit_micros, hint: '原对账单作废重出前你已付的追偿，抵入本单（为正时平台按应付付回给你）' })
  if (x.rounding_micros) out.push({ k: '尾差抹零', v: x.rounding_micros, hint: '应付净额四舍五入到分（不足半分舍去、满半分进一分）的差额', detail: true })
  return out
})

/** 本期为负、转为追偿 */
const recovery = computed(() => s.value?.recovery ?? null)
const recoveryPaid = computed(() => (recovery.value ? recovery.value.recovered_micros - recovery.value.withdrawn_micros : 0))

/* ---------------- 上传发票 ---------------- */
const invoices = ref<SellerPOInvoice[]>([])
async function loadInvoices() {
  if (!id.value) return
  try {
    invoices.value = (await listStatementInvoices(id.value, { silent: true })).items ?? []
  } catch {
    invoices.value = []
  }
}
const pendingInvoice = computed(() => invoices.value.find((x) => x.status === 'pending') ?? null)
const canUpload = computed(() => !!s.value && s.value.status === 'confirmed' && s.value.net_payable_micros > 0 && !pendingInvoice.value)
const inv = reactive({ visible: false, code: '', number: '', check: '', amount: '', tax: '', date: '', files: [] as UploadedItem[], tried: false, saving: false })
function openInvoice() {
  Object.assign(inv, { visible: true, code: '', number: '', check: '', amount: '', tax: '', date: new Date().toISOString().slice(0, 10), files: [], tried: false, saving: false })
}
const invAmount = computed(() => (inv.amount.trim() === '' ? null : fenYuanToMicros(inv.amount)))
const invTax = computed(() => (inv.tax.trim() === '' ? null : fenYuanToMicros(inv.tax)))
const invTotal = computed(() => (invAmount.value !== null && invTax.value !== null ? invAmount.value + invTax.value : null))
const invDiff = computed(() => (invTotal.value !== null && s.value ? invTotal.value - s.value.net_payable_micros : null))
const invErrors = computed(() => {
  const e: string[] = []
  const code = inv.code.trim()
  const no = inv.number.trim()
  if (code && !/^(\d{10}|\d{12})$/.test(code)) e.push('发票代码是 10 位或 12 位数字（数电票没有代码，留空）')
  if (code && !/^\d{8}$/.test(no)) e.push('有发票代码的专票，号码是 8 位数字')
  if (!code && !/^\d{20}$/.test(no)) e.push('数电票（没有代码）的号码是 20 位数字')
  if (inv.check.trim() && !/^\d{6}$/.test(inv.check.trim())) e.push('校验码填后 6 位数字（专票可不填）')
  if (invAmount.value === null || invAmount.value <= 0) e.push('请填金额（不含税），精确到分')
  if (invTax.value === null) e.push('请填税额，精确到分（免税填 0）')
  if (invDiff.value !== null && invDiff.value !== 0)
    e.push(`价税合计 ${formatMoney(invTotal.value)} 与应付净额 ${formatMoney(s.value?.net_payable_micros)} 不符，${invDiff.value > 0 ? '多' : '少'} ${formatMoney(Math.abs(invDiff.value))}`)
  if (!inv.date) e.push('请选开票日期')
  if (!inv.files.length) e.push('请上传发票（图片或 PDF）')
  return e
})
async function submitInvoice() {
  inv.tried = true
  if (invErrors.value.length || !s.value) return
  inv.saving = true
  try {
    await submitStatementInvoice(
      s.value.id,
      {
        invoice_code: inv.code.trim(),
        invoice_number: inv.number.trim(),
        amount_micros: invAmount.value!,
        tax_micros: invTax.value!,
        invoice_date: inv.date,
        file_key: inv.files[0].key,
        check_code: inv.check.trim() || undefined,
      },
      { silent: true },
    )
    Message.success('发票已提交，系统已自动查验，平台财务核对后登记并付款')
    inv.visible = false
    void loadInvoices()
  } catch (e) {
    Message.error(errMsg(e, '提交失败，请稍后再试'))
  } finally {
    inv.saving = false
  }
}
function withdrawInvoice(x: SellerPOInvoice) {
  Modal.confirm({
    title: '撤回这张发票？',
    content: '撤回后可以重新上传。',
    onBeforeOk: async () => {
      try {
        await withdrawStatementInvoice(x.id, { silent: true })
        Message.success('已撤回')
        void loadInvoices()
        return true
      } catch (e) {
        Message.error(errMsg(e))
        return false
      }
    },
  })
}

/* ---------------- 申请人工查验 ---------------- */
const rc = reactive({ visible: false, reason: '', err: '', saving: false, cur: null as SellerPOInvoice | null })
function openRecheck(x: SellerPOInvoice) {
  Object.assign(rc, { visible: true, reason: '', err: '', saving: false, cur: x })
}
async function doRecheck() {
  const x = rc.cur
  if (!x) return false
  const n = [...rc.reason.trim()].length
  if (n < 5 || n > 500) {
    rc.err = '请写明为什么认为查验结果有误（5～500 字），例如：在国家税务总局查验平台查询结果正常'
    return false
  }
  rc.saving = true
  try {
    await recheckStatementInvoice(x.id, { reason: rc.reason.trim() }, { silent: true })
    Message.success('已申请人工查验，财务核对后会通知你')
    void loadInvoices()
    return true
  } catch (e) {
    rc.err = errMsg(e)
    return false
  } finally {
    rc.saving = false
  }
}

/* ---------------- 确认 ---------------- */
function openConfirm() {
  const x = s.value
  if (!x) return
  Modal.confirm({
    title: '确认对账单？',
    content:
      x.net_payable_micros > 0
        ? `确认 ${x.period} 应付净额 ${formatMoney(x.net_payable_micros)} 无误。确认后平台登记发票并付款，不能再提异议。`
        : x.carry_out_micros < 0
          ? `本期为负 ${formatMoney(-x.carry_out_micros)}（扣款多于成本），确认后本单结清：还有下一期的结转到下期抵减；采购单已终止或结清、没有下一期的，负数转为追偿应收，需要你支付（平台也可能用暂挂的开放市场收入或保证金抵扣）。`
          : `本期应付净额为 0，确认后直接结清，不需要开票。`,
    okText: '确认无误',
    onBeforeOk: async () => {
      try {
        s.value = await confirmSellerStatement(x.id, { silent: true })
        Message.success('已确认')
        return true
      } catch (e) {
        Message.error(errMsg(e, '操作失败，请稍后再试'))
        if (isApiError(e) && e.status === 409) void load()
        return false
      }
    },
  })
}

/* ---------------- 异议 ---------------- */
const dispute = reactive({ visible: false, reason: '', tried: false, saving: false })
function openDispute() {
  dispute.reason = ''
  dispute.tried = false
  dispute.visible = true
}
const disputeError = computed(() => {
  const r = dispute.reason.trim()
  if (!r) return '请写异议说明'
  if ([...r].length > 2000) return '最多 2000 字'
  return ''
})
async function submitDispute() {
  dispute.tried = true
  if (disputeError.value || !s.value) return
  dispute.saving = true
  try {
    s.value = await disputeSellerStatement(s.value.id, dispute.reason.trim(), { silent: true })
    Message.success('已提交异议，平台财务会核对后处理')
    dispute.visible = false
  } catch (e) {
    Message.error(errMsg(e, '提交失败，请稍后再试'))
    if (isApiError(e) && e.status === 409) void load()
  } finally {
    dispute.saving = false
  }
}
</script>

<template>
  <div class="st-page">
    <template v-if="loading && !s">
      <PageHeader title="采购对账单" />
      <div class="st-card"><a-skeleton animation><a-skeleton-line :rows="6" /></a-skeleton></div>
    </template>
    <template v-else-if="notFound">
      <PageHeader title="采购对账单" />
      <div class="st-card">
        <EmptyState title="对账单不存在" description="可能不是你的采购对账单">
          <a-button @click="router.push('/sell/po-statements')">返回列表</a-button>
        </EmptyState>
      </div>
    </template>
    <template v-else-if="loadError || !s">
      <PageHeader title="采购对账单" />
      <a-alert type="error">{{ loadError || '加载失败' }} <a-link @click="load">重试</a-link></a-alert>
    </template>
    <template v-else>
      <PageHeader :title="`采购对账单 ${s.statement_no}`" :breadcrumb="['卖家中心', '采购对账单', s.statement_no]">
        <template #extra>
          <a-tag v-if="s.is_final" size="large" color="purple">期末对账单</a-tag>
          <a-tag size="large" :class="['st-tag', `st-tag--${status?.tone ?? 'gray'}`]">{{ status?.label ?? s.status }}</a-tag>
          <a-button @click="router.push(`/sell/purchase-orders/${s.purchase_order_id}`)">查看采购单</a-button>
          <a-button v-if="canUpload" type="primary" @click="openInvoice">上传发票</a-button>
          <template v-if="canAct">
            <a-button @click="openDispute">提异议</a-button>
            <a-button type="primary" @click="openConfirm">确认无误</a-button>
          </template>
        </template>
      </PageHeader>

      <a-alert v-if="canAct" type="warning" :show-icon="true">
        请在 <b>{{ formatTime(s.confirm_deadline) }}</b>（{{ leftText(s.confirm_deadline) }}）前核对并确认或提异议，<b>逾期视为确认</b>。
      </a-alert>
      <a-alert v-else-if="s.status === 'disputed'" type="info">你已提异议，平台财务核对后会重出对账单或维持并说明依据。</a-alert>
      <a-alert v-else-if="s.status === 'voided'" type="info">
        这张对账单已作废，平台按台账重出了新单。<a-link v-if="s.replaced_by" @click="router.push(`/sell/po-statements/${s.replaced_by}`)">查看新对账单</a-link>
      </a-alert>
      <a-alert v-if="s.resolve_note && s.status === 'pending_confirm'" type="info" class="sd-gap">平台处理意见：{{ s.resolve_note }}</a-alert>
      <a-alert v-if="s.to_recovery_micros > 0 && recovery && s.status !== 'voided'" :type="recovery.outstanding_micros > 0 ? 'warning' : 'success'" class="sd-gap">
        本期为负（扣款多于成本），对账单已结清，<b>转为追偿 <Money :value="s.to_recovery_micros" :tooltip="false" /></b>：
        已收回 <Money :value="recoveryPaid" :tooltip="false" />，未收回 <Money :value="recovery.outstanding_micros" :tooltip="false" />。
        <a-link @click="router.push(`/sell/po-deductions/${recovery.deduction_id}`)">查看追偿 {{ recovery.deduction_no }}</a-link>
      </a-alert>
      <a-alert v-else-if="s.status === 'voided' && recovery" type="info" class="sd-gap">
        这张单原来转为追偿 <Money :value="recovery.amount_micros" :tooltip="false" />，作废重出时撤回了未收回的
        <Money :value="recovery.withdrawn_micros" :tooltip="false" />；已收回的 <Money :value="recoveryPaid" :tooltip="false" /> 抵入了新对账单。
        <a-link @click="router.push(`/sell/po-deductions/${recovery.deduction_id}`)">查看追偿 {{ recovery.deduction_no }}</a-link>
      </a-alert>

      <div class="sd-cards">
        <div class="st-stat-card">
          <div class="st-stat-card__label">应付净额</div>
          <div class="st-stat-card__value"><Money :value="s.net_payable_micros" /></div>
          <div class="st-stat-card__foot">
            <template v-if="s.is_final">期末：{{ formatTime(s.cover_from) }} ~ {{ formatTime(s.cover_to) }}（北京时间）</template>
            <template v-else>{{ s.period }}（{{ s.period_start }} ~ {{ s.period_end }}，北京时间）</template><template v-if="s.carry_out_micros"> · 结转下期 <Money :value="s.carry_out_micros" :tooltip="false" /></template><template v-if="s.to_recovery_micros && s.status !== 'voided'"> · 本期为负，转为追偿 <Money :value="s.to_recovery_micros" :tooltip="false" /></template><template v-else-if="s.to_recovery_micros"> · 原转追偿 <Money :value="s.to_recovery_micros" :tooltip="false" />（已随作废撤回）</template>
            <div>按平台入账时间归月：月末最后几分钟的调用如果在下月才入账，记到下月的对账单。</div>
          </div>
        </div>
        <div class="st-stat-card">
          <div class="st-stat-card__label">采购成本</div>
          <div class="st-stat-card__value"><Money :value="s.cost_micros" /></div>
          <div class="st-stat-card__foot">{{ formatNumber(s.records) }} 条用量</div>
        </div>
        <div class="st-stat-card">
          <div class="st-stat-card__label">发票</div>
          <div class="st-stat-card__value sd-small">{{ s.invoice_no ? `专票 ${s.invoice_no}` : '未登记' }}</div>
          <div class="st-stat-card__foot">
            <template v-if="s.invoice_no">
              价税合计 <Money :value="s.invoice_amount_micros" :tooltip="false" /> · 税率 {{ formatPpm(s.invoice_tax_rate_ppm) }} · {{ s.invoice_date }}
            </template>
            <template v-else-if="pendingInvoice">你已上传 {{ pendingInvoice.invoice_number }}，待平台财务核对</template>
            <template v-else-if="s.net_payable_micros > 0 && s.status === 'confirmed'">请按应付净额开增值税专票，点右上角「上传发票」</template>
            <template v-else-if="s.net_payable_micros > 0">确认后按应付净额开增值税专票，在这里上传</template>
            <template v-else>净额为 0，不需要开票</template>
          </div>
        </div>
        <div class="st-stat-card">
          <div class="st-stat-card__label">付款</div>
          <div class="st-stat-card__value sd-small">{{ s.paid_at ? '已付款' : s.payment_id ? '付款处理中' : '未付款' }}</div>
          <div class="st-stat-card__foot">
            <template v-if="s.paid_at">{{ formatTime(s.paid_at) }}</template>
            <template v-else-if="s.payment_id">平台已生成付款批次，付款记录见采购单</template>
            <template v-else>—</template>
          </div>
        </div>
      </div>

      <div class="st-card">
        <div class="st-section-title">明细</div>
        <div class="sd-lines">
          <div v-for="l in lines" :key="l.k" class="sd-line">
            <div class="sd-line__k">{{ l.k }}<div class="sd-line__hint">{{ l.hint }}</div></div>
            <div class="sd-line__v"><Money :value="l.v" signed :detail="l.detail" /></div>
          </div>
          <div class="sd-line sd-line--total">
            <div class="sd-line__k">应付净额</div>
            <div class="sd-line__v"><Money :value="s.net_payable_micros" /></div>
          </div>
          <div v-if="s.to_recovery_micros" class="sd-line">
            <div v-if="s.status === 'voided'" class="sd-line__k">原转为追偿（已撤回）<div class="sd-line__hint">这张单已作废重出：没收回的部分不再追偿，已收回的抵入新对账单</div></div>
            <div v-else class="sd-line__k">本期为负，转为追偿<div class="sd-line__hint">没有下一期可结转，负数四舍五入到分转成追偿应收，由你支付</div></div>
            <div class="sd-line__v">
              <Money :value="s.to_recovery_micros" />
              <div v-if="recovery"><a-link @click="router.push(`/sell/po-deductions/${recovery.deduction_id}`)">查看追偿</a-link></div>
            </div>
          </div>
        </div>
        <div v-if="s.is_final" class="sd-note">这是期末对账单：采购单终止或到期结清时立即出，覆盖上一张月度对账单截止到当时的应付，之后不再出月度对账单；付清后采购单关闭。</div>
        <div class="sd-note">净额 = 采购成本 − 质量扣款 − 预付抵扣 + 其他应付 + 上期结转，四舍五入到分；为负时本期不付款，负数部分结转到下期；采购单已终止或结清、没有下一期时，确认后负数转为追偿应收（照常可用暂挂收入、保证金抵扣或付款）。按平台计量的 token × 采购价计算，与采购单付款记录逐条对得上。</div>
      </div>

      <div v-if="invoices.length || canUpload" class="st-card">
        <div class="st-section-title">我上传的发票</div>
        <a-alert v-if="canUpload" type="warning" class="sd-gap">
          对账单已确认：请按应付净额 <b>{{ formatMoney(s.net_payable_micros) }}</b> 开增值税专用发票并上传（价税合计必须等于应付净额）。
        </a-alert>
        <a-table v-if="invoices.length" :data="invoices" row-key="id" :pagination="false" size="small" :scroll="{ x: 900 }">
          <template #columns>
            <a-table-column title="发票代码 / 号码" :width="230">
              <template #cell="{ record }"><div class="st-num">{{ record.invoice_code || '数电票' }}</div><div class="st-num">{{ record.invoice_number }}</div></template>
            </a-table-column>
            <a-table-column title="金额 / 税额" :width="160">
              <template #cell="{ record }"><Money :value="record.amount_micros" :tooltip="false" /> / <Money :value="record.tax_micros" :tooltip="false" /></template>
            </a-table-column>
            <a-table-column title="价税合计" :width="120"><template #cell="{ record }"><Money :value="record.total_micros" :tooltip="false" /></template></a-table-column>
            <a-table-column title="开票日期" data-index="invoice_date" :width="110" />
            <a-table-column title="附件" :width="100">
              <template #cell="{ record }"><a v-if="record.file_url" :href="record.file_url" target="_blank" rel="noopener">查看</a></template>
            </a-table-column>
            <a-table-column title="状态" :width="200">
              <template #cell="{ record }">
                <a-tag :class="['st-tag', `st-tag--${INVOICE_STATUS[record.status as 'pending'].color}`]">{{ INVOICE_STATUS[record.status as 'pending'].label }}</a-tag>
                <a-tag v-if="record.status === 'pending'" :class="['st-tag', `st-tag--${INVOICE_VERIFY[record.verify_status as 'pending'].color}`]">{{ INVOICE_VERIFY[record.verify_status as 'pending'].label }}</a-tag>
                <div v-if="record.status === 'pending' && !record.recheck_requested_at && (record.verify_status === 'mismatched' || record.verify_status === 'invalid')" class="sd-reject">
                  {{ record.verify_note }}。请撤回后重新开票上传
                </div>
                <div v-if="record.review_note && record.status === 'rejected'" class="sd-reject">{{ record.auto_rule ? '系统查验退回' : '退回原因' }}：{{ record.review_note }}</div>
                <div v-if="record.status === 'pending' && record.recheck_requested_at" class="sd-muted">
                  已申请人工查验，等财务核对<template v-if="record.verify_note">（系统查验结果：{{ record.verify_note }}）</template>
                </div>
              </template>
            </a-table-column>
            <a-table-column title="上传时间" :width="160"><template #cell="{ record }">{{ formatTime(record.created_at) }}</template></a-table-column>
            <a-table-column title="" :width="120">
              <template #cell="{ record }">
                <!-- 已申请人工查验的等财务结论，不给撤回（撤回会把刚提交的申请一起作废） -->
                <a-link v-if="record.status === 'pending' && !record.recheck_requested_at" @click="withdrawInvoice(record)">撤回</a-link>
                <a-link v-else-if="record.can_recheck" @click="openRecheck(record)">申请人工查验</a-link>
              </template>
            </a-table-column>
          </template>
        </a-table>
      </div>

      <div class="st-card">
        <div class="st-section-title">确认记录</div>
        <a-descriptions :column="{ xs: 1, md: 2 }" size="medium" :label-style="{ width: '120px' }">
          <a-descriptions-item label="采购单"><a-link class="st-num" @click="router.push(`/sell/purchase-orders/${s.purchase_order_id}`)">{{ s.po_no }}</a-link></a-descriptions-item>
          <a-descriptions-item label="生成时间">{{ formatTime(s.created_at) }}</a-descriptions-item>
          <a-descriptions-item label="确认期限">{{ formatTime(s.confirm_deadline) }}</a-descriptions-item>
          <a-descriptions-item label="确认">
            <template v-if="s.confirmed_at">{{ formatTime(s.confirmed_at) }}<span class="sd-muted">{{ s.auto_confirmed ? '（逾期视为确认）' : '（你已确认）' }}</span></template>
            <span v-else class="sd-muted">未确认</span>
          </a-descriptions-item>
          <a-descriptions-item v-if="s.dispute_count" label="异议">
            {{ s.dispute_count }} 次<template v-if="s.dispute_reason">：{{ s.dispute_reason }}</template>
          </a-descriptions-item>
          <a-descriptions-item v-if="s.resolve_note" label="平台处理意见">{{ s.resolve_note }}</a-descriptions-item>
        </a-descriptions>
      </div>
    </template>

    <a-modal
      v-model:visible="inv.visible"
      title="上传增值税专用发票"
      :width="600"
      :mask-closable="false"
      :ok-loading="inv.saving"
      :ok-button-props="{ disabled: inv.tried && invErrors.length > 0 }"
      ok-text="提交"
      unmount-on-close
      @before-ok="(done: (v: boolean) => void) => { submitInvoice().finally(() => done(false)) }"
    >
      <p class="sd-p">
        购买方为平台（开票信息见「卖家资料」）。价税合计（金额 + 税额）必须等于这张对账单的应付净额 <b>{{ formatMoney(s?.net_payable_micros) }}</b>，不一致不能提交。
        提交后平台财务核对，确认后即登记发票并安排付款；被退回会告诉你原因，改好重新上传。
      </p>
      <a-form :model="inv" layout="vertical">
        <a-form-item label="发票（图片或 PDF）" required>
          <UploadField v-model="inv.files" purpose="invoice" :max="1" />
        </a-form-item>
        <a-row :gutter="12">
          <a-col :span="12"><a-form-item label="发票代码（数电票留空）"><a-input v-model="inv.code" :max-length="12" placeholder="10 或 12 位数字" /></a-form-item></a-col>
          <a-col :span="12"><a-form-item label="发票号码" required><a-input v-model="inv.number" :max-length="20" placeholder="8 位；数电票 20 位" /></a-form-item></a-col>
          <a-col :span="8"><a-form-item label="金额（不含税，元）" required><a-input v-model="inv.amount" placeholder="如 100.00" /></a-form-item></a-col>
          <a-col :span="8"><a-form-item label="税额（元）" required><a-input v-model="inv.tax" placeholder="如 6.00" /></a-form-item></a-col>
          <a-col :span="8"><a-form-item label="开票日期" required><a-date-picker v-model="inv.date" value-format="YYYY-MM-DD" style="width: 100%" /></a-form-item></a-col>
          <a-col :span="12"><a-form-item label="校验码后 6 位（选填）"><a-input v-model="inv.check" :max-length="6" placeholder="专票可不填" /></a-form-item></a-col>
        </a-row>
      </a-form>
      <div v-if="invTotal !== null" :class="['sd-total', invDiff === 0 ? 'is-ok' : 'is-bad']">
        价税合计 {{ formatMoney(invTotal) }}{{ invDiff === 0 ? '，与应付净额一致' : `，与应付净额 ${formatMoney(s?.net_payable_micros)} 不符` }}
      </div>
      <a-alert v-if="inv.tried && invErrors.length" type="error" class="sd-gap">
        <div v-for="e in invErrors" :key="e">{{ e }}</div>
      </a-alert>
    </a-modal>

    <a-modal
      v-model:visible="dispute.visible"
      title="对账单提异议"
      :width="520"
      :mask-closable="false"
      :ok-loading="dispute.saving"
      ok-text="提交异议"
      unmount-on-close
      @before-ok="(done: (v: boolean) => void) => { submitDispute().finally(() => done(false)) }"
    >
      <p class="sd-p">写明你核对出的差异（哪天、哪个模型、你那边的数字），平台财务会按台账核对后重出或维持并说明依据。</p>
      <a-form :model="dispute" layout="vertical">
        <a-form-item label="异议说明" required :validate-status="dispute.tried && disputeError ? 'error' : undefined" :help="dispute.tried && disputeError ? disputeError : undefined">
          <a-textarea v-model="dispute.reason" :max-length="2000" show-word-limit :auto-size="{ minRows: 4, maxRows: 8 }" />
        </a-form-item>
      </a-form>
    </a-modal>

    <!-- 申请人工查验 -->
    <a-modal v-model:visible="rc.visible" title="申请人工查验" :ok-loading="rc.saving" :on-before-ok="doRecheck" unmount-on-close>
      <p v-if="rc.cur" class="sd-muted">
        发票 {{ rc.cur.invoice_number }} 经系统查验未通过：{{ rc.cur.review_note }}。如果你确认这张发票没有问题、是查验结果有误，写明情况后提交，
        这张发票会回到「待财务核对」，财务到国家税务总局全国增值税发票查验平台人工核对。
      </p>
      <a-textarea v-model="rc.reason" :max-length="500" show-word-limit :auto-size="{ minRows: 3, maxRows: 6 }" placeholder="例如：在税务总局查验平台查询结果正常，截图已发给对接人" @input="rc.err = ''" />
      <div v-if="rc.err" class="sd-reject">{{ rc.err }}</div>
    </a-modal>
  </div>
</template>

<style scoped>
.sd-cards { display: grid; grid-template-columns: repeat(auto-fit, minmax(200px, 1fr)); gap: 16px; }
.sd-cards .st-stat-card { height: auto; min-height: 104px; }
.sd-small { font-size: 18px; }
.sd-gap { margin-top: 8px; }
.sd-muted { color: var(--st-text-3); }
.sd-lines { display: flex; flex-direction: column; max-width: 640px; }
.sd-line { display: flex; justify-content: space-between; gap: 16px; padding: 10px 0; border-bottom: 1px solid var(--st-table-line); font-size: 13px; }
.sd-line__hint { font-size: 12px; color: var(--st-text-3); margin-top: 2px; }
.sd-line__v { flex: none; text-align: right; }
.sd-line--total { font-weight: 600; border-bottom: none; }
.sd-note { margin-top: 10px; font-size: 12px; color: var(--st-text-3); }
.sd-p { margin: 0 0 12px; color: var(--st-text-2); font-size: 13px; line-height: 22px; }
.sd-reject { margin-top: 4px; font-size: 12px; color: rgb(var(--danger-6)); }
.sd-total { margin-top: 4px; font-size: 13px; font-weight: 600; }
.sd-total.is-ok { color: rgb(var(--success-6)); }
.sd-total.is-bad { color: rgb(var(--danger-6)); }
</style>
