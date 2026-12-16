<script setup lang="ts">
/**
 * 采购单编辑（运营、超管）：新建 /admin/procurement/orders/new?codes=短码,短码（采购工作台带入），
 * 改草稿 /admin/procurement/orders/:id/edit。只有草稿可改，保存是整单替换（PUT）。
 *
 * 左侧：供应商、采购行（采购价、上线售价、预留 RPM / TPM、独家、售价下限豁免）、付款方式与分批计划、有效期与到期处理、超额、质量与数据条款。
 * 右侧：实时估算（只作参考，口径写在面板上）：
 *   按来源挂牌近 30 天成交额 ÷ 30 得日均成交，按综合价（3 × 输入 + 输出）折成用量；非独家按预留 TPM 占声明 TPM 的比例折算，独家按全部；
 *   日均采购成本 = 用量 × 采购价，日均销售额 = 用量 × 售价；够用天数 = 预付总额 ÷ 日均采购成本；毛利率 = 1 − 采购价 ÷ 售价（按用量加权）。
 *   预付上限参考与后端提交校验同口径（min(20 万, 近 30 天日均成交 × 30)，没有成交按 1 万），以后端为准。
 * 第二步：
 *   采购价可选「官方参考价 × 折扣」：草稿按当前参考价试算，提交审批时以当时参考价锁定为采购价快照，之后参考价变动不影响已提交、已签署的单（要调价就重新发起采购单）；
 *   结构化扣款规则（可用性、故障响应、掉包），缺项后端补系统默认；
 *   供应商卖家等级：观察的提交要写复核意见，预付上限参考乘等级系数；履约保证金提示（全额预付超 5 万或含中转类挂牌且有预付，默认预付额 20%，以后端为准）。
 */
import { computed, nextTick, onMounted, reactive, ref } from 'vue'
import { useUnsavedGuard } from '@/composables/unsaved'
import { useRoute, useRouter } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import dayjs from 'dayjs'
import PageHeader from '@/components/PageHeader.vue'
import Money from '@/components/Money.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import {
  deletePurchaseOrder,
  createPurchaseOrder2,
  getPurchaseOrder2,
  listProcurementCandidates2,
  updatePurchaseOrder2,
  type PODataTerms,
  type PODetail2,
  type POInput2,
  type POPriceMode,
  type POQualityRules,
  type POPaymentTerms,
  type POUnusedPolicy,
  type Prices4,
  type ProcurementCandidate2 as ProcurementCandidate,
  type SupplierType,
} from '@/api/admin/procurement'
import { formatMoney, formatNumber } from '@/utils/format'
import { toastErr } from './admin2/helpers'
import CopyText from '@/components/CopyText.vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import SupplierGrade from './Procurement/SupplierGrade.vue'
import {
  blend,
  DEFAULT_QUALITY_TERMS,
  GRADE_CAP_FACTOR,
  GRADE_HINT,
  pctToPpm,
  PO_DEPOSIT_FULL_THRESHOLD,
  PO_DEPOSIT_RATIO_PPM,
  ppmToPctInput,
  microsToUnitInput,
  microsToYuanInput,
  PAYMENT_TERMS,
  PAYMENT_TERMS_HINT,
  PO_PREPAY_CAP,
  PO_PREPAY_DAYS,
  PO_PREPAY_NEW_CAP,
  PO_REVIEW_THRESHOLD,
  SUPPLIER_TYPE,
  UNUSED_POLICY,
  unitPriceToMicros,
  yuanFenToMicros,
} from './Procurement/labels'

const route = useRoute()
const session = useAdminSessionStore()
const router = useRouter()
const editId = computed(() => (route.params.id ? String(route.params.id) : ''))

interface Row {
  listing_id: string
  short_code: string
  model_code: string
  asset_name: string
  /** 来源挂牌的平台数据（工作台里查得到时有） */
  cand: ProcurementCandidate | null
  open_price: Prices4 | null
  rpm_limit: number | null
  tpm_limit: number | null
  cost_in: string
  cost_out: string
  cost_cr: string
  cost_cw: string
  sale_in: string
  sale_out: string
  sale_cr: string
  sale_cw: string
  floor_override: boolean
  reserved_rpm: number | undefined
  reserved_tpm: number | undefined
  exclusive: boolean
  /** 第二步：采购价定价方式；ref_discount 时 cost_* 不用 */
  price_mode: POPriceMode
  /** 折扣百分数（85 = 参考价 × 85%） */
  discount_pct: number | undefined
  /** 草稿已存的参考价快照（编辑时有） */
  ref_snapshot: Prices4 | null
}

const loading = ref(true)
const loadFailed = ref(false)
const saving = ref(false)
const detail = ref<PODetail2 | null>(null)
const supplier = ref<{ id: string; display_name: string } | null>(null)
const rows = ref<Row[]>([])
const form = reactive({
  supplier_type: 'service_provider' as SupplierType,
  payment_terms: 'prepay_tranche' as POPaymentTerms,
  prepay_total: '',
  tranche_amount: '',
  tranche_trigger_pct: 80,
  low_balance_alert: '',
  range: [dayjs().format('YYYY-MM-DD'), dayjs().add(89, 'day').format('YYYY-MM-DD')] as string[],
  unused_policy: 'extend_then_refund' as POUnusedPolicy,
  extend_days: 30,
  overage_allowed: false,
  quality_terms: DEFAULT_QUALITY_TERMS,
  retention: 'none' as NonNullable<PODataTerms['retention']>,
  retention_days: undefined as number | undefined,
  training: false,
  region: 'domestic' as NonNullable<PODataTerms['region']>,
  data_note: '',
  remark: '',
})
/** 结构化扣款规则（百分数 / 小时；默认值与后端 DefaultQualityRules 一致，系统设置 po_quality_defaults 可改） */
const DEFAULT_RULES_FORM = {
  av_target: 99,
  av_step: 1,
  av_deduct: 5,
  av_cap: 30,
  rs_respond_h: 4,
  rs_plan_h: 24,
  rs_fix_h: 72,
  rs_respond: 1,
  rs_plan: 2,
  rs_fix: 5,
  rs_window: 30,
  sub_penalty: 0,
}
const rulesForm = reactive<Record<keyof typeof DEFAULT_RULES_FORM, number | undefined>>({ ...DEFAULT_RULES_FORM })
function rulesFrom(r: POQualityRules | null | undefined) {
  Object.assign(rulesForm, DEFAULT_RULES_FORM)
  if (!r) return
  if (r.availability) {
    rulesForm.av_target = ppmToPctInput(r.availability.target_ppm)
    rulesForm.av_step = ppmToPctInput(r.availability.step_ppm)
    rulesForm.av_deduct = ppmToPctInput(r.availability.deduct_ppm_per_step)
    rulesForm.av_cap = ppmToPctInput(r.availability.cap_ppm)
  }
  if (r.response) {
    Object.assign(rulesForm, {
      rs_respond_h: r.response.respond_hours,
      rs_plan_h: r.response.plan_hours,
      rs_fix_h: r.response.fix_hours,
      rs_respond: ppmToPctInput(r.response.respond_ppm),
      rs_plan: ppmToPctInput(r.response.plan_ppm),
      rs_fix: ppmToPctInput(r.response.fix_ppm),
      rs_window: r.response.window_days,
    })
  }
  if (r.substitution) rulesForm.sub_penalty = ppmToPctInput(r.substitution.penalty_ppm)
}
function rulesBody(): POQualityRules | null {
  const f = rulesForm
  const pp = (v: number | undefined) => pctToPpm(v ?? null)
  const vals = [f.av_target, f.av_step, f.av_deduct, f.av_cap, f.rs_respond, f.rs_plan, f.rs_fix, f.sub_penalty].map(pp)
  const hours = [f.rs_respond_h, f.rs_plan_h, f.rs_fix_h, f.rs_window]
  if (vals.some((v) => v === null || v < 0 || v > 1_000_000) || hours.some((h) => !h || h <= 0)) return null
  if (!(f.rs_respond_h! <= f.rs_plan_h! && f.rs_plan_h! <= f.rs_fix_h!)) return null
  if (vals[4]! + vals[5]! + vals[6]! > 1_000_000 || !vals[0] || !vals[1]) return null
  return {
    availability: { target_ppm: vals[0]!, step_ppm: vals[1]!, deduct_ppm_per_step: vals[2]!, cap_ppm: vals[3]! },
    response: {
      respond_hours: f.rs_respond_h!,
      plan_hours: f.rs_plan_h!,
      fix_hours: f.rs_fix_h!,
      respond_ppm: vals[4]!,
      plan_ppm: vals[5]!,
      fix_ppm: vals[6]!,
      window_days: f.rs_window!,
    },
    substitution: { clawback: true, penalty_ppm: vals[7]! },
  }
}
const errors = reactive<Record<string, string>>({})
/** 改过未保存时离开页面（返回、点菜单、刷新）先确认；加载完、保存后记基准 */
const guard = useUnsavedGuard(() => [form, rulesForm, supplier.value?.id ?? '', rows.value.map((r) => ({ ...r, cand: null }))])

function rowFromCandidate(c: ProcurementCandidate): Row {
  const half = (n: number) => Math.max(1, Math.floor(n / 2))
  return {
    listing_id: c.listing_id,
    short_code: c.short_code,
    model_code: c.model_code,
    asset_name: c.asset_name,
    cand: c,
    open_price: c.price,
    rpm_limit: c.rpm_limit,
    tpm_limit: c.tpm_limit,
    cost_in: '',
    cost_out: '',
    cost_cr: '',
    cost_cw: '',
    sale_in: microsToUnitInput(c.price.in_micros_per_m),
    sale_out: microsToUnitInput(c.price.out_micros_per_m),
    sale_cr: microsToUnitInput(c.price.cache_read_micros_per_m),
    sale_cw: microsToUnitInput(c.price.cache_write_micros_per_m),
    floor_override: false,
    reserved_rpm: half(c.rpm_limit),
    reserved_tpm: half(c.tpm_limit),
    exclusive: false,
    price_mode: 'fixed',
    discount_pct: undefined,
    ref_snapshot: null,
  }
}

/** 按短码在工作台里找来源挂牌（候选接口按短码模糊匹配，取完全相同的那条） */
async function findCandidate(code: string): Promise<ProcurementCandidate | null> {
  try {
    const r = await listProcurementCandidates2({ q: code, page_size: 20 }, { silent: true })
    return r?.items?.find((x) => x.short_code === code) ?? null
  } catch {
    return null
  }
}

async function loadNew() {
  const codes = String(route.query.codes ?? '')
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean)
  if (!codes.length) return
  const found = await Promise.all(codes.map(findCandidate))
  const ok = found.filter((c): c is ProcurementCandidate => !!c && !c.live_po_id)
  if (ok.length < codes.length) Message.warning('部分挂牌已不在采购工作台（已下架、已在其他采购单上或卖家状态变化），已略过')
  const sellers = new Set(ok.map((c) => c.seller.id))
  const first = ok[0]
  if (!first) return
  if (sellers.size > 1) Message.warning('一张采购单只对一个供应商，只保留第一个卖家的挂牌')
  supplier.value = first.seller
  rows.value = ok.filter((c) => c.seller.id === first.seller.id).map(rowFromCandidate)
}

async function loadEdit(id: string) {
  const d = await getPurchaseOrder2(id)
  detail.value = d
  if (d.status !== 'draft') {
    Message.warning('只有草稿可以修改')
    router.replace(`/admin/procurement/orders/${id}`)
    return
  }
  supplier.value = d.supplier
  const cands = await Promise.all(d.items.map((it) => findCandidate(it.source_short_code)))
  rows.value = d.items.map((it, i) => {
    const c = cands[i]
    return {
      listing_id: it.source_listing_id,
      short_code: it.source_short_code,
      model_code: it.model_code,
      asset_name: it.asset_name,
      cand: c && c.listing_id === it.source_listing_id ? c : null,
      open_price: it.open_price ?? c?.price ?? null,
      rpm_limit: c?.rpm_limit ?? null,
      tpm_limit: c?.tpm_limit ?? null,
      cost_in: microsToUnitInput(it.cost.in_micros_per_m),
      cost_out: microsToUnitInput(it.cost.out_micros_per_m),
      cost_cr: microsToUnitInput(it.cost.cache_read_micros_per_m),
      cost_cw: microsToUnitInput(it.cost.cache_write_micros_per_m),
      sale_in: microsToUnitInput(it.sale?.in_micros_per_m),
      sale_out: microsToUnitInput(it.sale?.out_micros_per_m),
      sale_cr: microsToUnitInput(it.sale?.cache_read_micros_per_m),
      sale_cw: microsToUnitInput(it.sale?.cache_write_micros_per_m),
      floor_override: !!it.sale_floor_override,
      reserved_rpm: it.reserved_rpm,
      reserved_tpm: it.reserved_tpm,
      exclusive: it.exclusive,
      price_mode: it.price_mode ?? 'fixed',
      discount_pct: it.discount_ppm ? it.discount_ppm / 10_000 : undefined,
      ref_snapshot: it.ref_snapshot ?? null,
    }
  })
  rulesFrom(d.quality_rules)
  const dt = d.data_terms ?? {}
  Object.assign(form, {
    supplier_type: d.supplier_type,
    payment_terms: d.payment_terms,
    prepay_total: d.payment_terms === 'postpay_monthly' ? '' : microsToYuanInput(d.prepay_total_micros),
    tranche_amount: microsToYuanInput(d.tranche_amount_micros),
    tranche_trigger_pct: Math.round(d.tranche_trigger_ppm / 10_000),
    low_balance_alert: microsToYuanInput(d.low_balance_alert_micros),
    range: [dayjs(d.valid_from).format('YYYY-MM-DD'), dayjs(d.valid_to).subtract(1, 'millisecond').format('YYYY-MM-DD')],
    unused_policy: d.unused_policy,
    extend_days: d.extend_days,
    overage_allowed: d.overage_allowed,
    quality_terms: d.quality_terms,
    retention: dt.retention ?? 'none',
    retention_days: dt.retention_days ?? undefined,
    training: !!dt.training,
    region: dt.region ?? 'domestic',
    data_note: dt.note ?? '',
    remark: d.remark ?? '',
  })
}

async function loadForm() {
  loading.value = true
  loadFailed.value = false
  try {
    if (editId.value) await loadEdit(editId.value)
    else await loadNew()
  } catch {
    loadFailed.value = true
  } finally {
    loading.value = false
    void nextTick(guard.markClean)
  }
}
onMounted(loadForm)

// ---------------- 添加采购行 ----------------
const addVisible = ref(false)
const addQuery = ref('')
const addList = ref<ProcurementCandidate[]>([])
const addLoading = ref(false)
async function searchAdd() {
  addLoading.value = true
  try {
    const r = await listProcurementCandidates2({ q: addQuery.value.trim() || supplier.value?.display_name || undefined, page_size: 50 }, { silent: true })
    const have = new Set(rows.value.map((x) => x.listing_id))
    addList.value = (r?.items ?? []).filter((c) => (!supplier.value || c.seller.id === supplier.value.id) && !have.has(c.listing_id))
  } catch (e) {
    toastErr(e)
    addList.value = []
  } finally {
    addLoading.value = false
  }
}
function openAdd() {
  addQuery.value = ''
  addList.value = []
  addVisible.value = true
  searchAdd()
}
function addRow(c: ProcurementCandidate) {
  if (c.live_po_id) {
    Message.warning('该挂牌已在生效中的采购单上')
    return
  }
  if (!supplier.value) supplier.value = c.seller
  rows.value = [...rows.value, rowFromCandidate(c)]
  addList.value = addList.value.filter((x) => x.listing_id !== c.listing_id)
}
function removeRow(i: number) {
  rows.value = rows.value.filter((_, j) => j !== i)
}

// ---------------- 解析与估算 ----------------
function parse4(a: string, b: string, cr: string, cw: string): Prices4 | null {
  const i = unitPriceToMicros(a)
  const o = unitPriceToMicros(b)
  const r = cr === '' ? i : unitPriceToMicros(cr)
  const w = cw === '' ? i : unitPriceToMicros(cw)
  if (i === null || o === null || r === null || w === null) return null
  return { in_micros_per_m: i, out_micros_per_m: o, cache_read_micros_per_m: r, cache_write_micros_per_m: w }
}
/** 参考价 × 折扣，四舍五入到 0.0001 元 / 百万 token（与后端 RefDiscountPrice 一致）；缓存两项没有参考价时按采购输入价 */
const STEP = 100
const refMul = (ref: number, ppm: number) => (ref > 0 && ppm > 0 ? Math.round((ref * ppm) / (1_000_000 * STEP)) * STEP : 0)
function refOf(r: Row): Prices4 | null {
  if (r.ref_snapshot) return r.ref_snapshot
  if (r.cand && r.cand.ref_price_in_micros_per_m > 0 && r.cand.ref_price_out_micros_per_m > 0)
    return { in_micros_per_m: r.cand.ref_price_in_micros_per_m, out_micros_per_m: r.cand.ref_price_out_micros_per_m, cache_read_micros_per_m: 0, cache_write_micros_per_m: 0 }
  return null
}
const discountPpm = (r: Row) => pctToPpm(r.discount_pct ?? null)
function refCostOf(r: Row): Prices4 | null {
  const ref = refOf(r)
  const ppm = discountPpm(r)
  if (!ref || !ppm) return null
  const i = refMul(ref.in_micros_per_m, ppm)
  return {
    in_micros_per_m: i,
    out_micros_per_m: refMul(ref.out_micros_per_m, ppm),
    cache_read_micros_per_m: ref.cache_read_micros_per_m > 0 ? refMul(ref.cache_read_micros_per_m, ppm) : i,
    cache_write_micros_per_m: ref.cache_write_micros_per_m > 0 ? refMul(ref.cache_write_micros_per_m, ppm) : i,
  }
}
const costOf = (r: Row) => (r.price_mode === 'ref_discount' ? refCostOf(r) : parse4(r.cost_in, r.cost_out, r.cost_cr, r.cost_cw))
const saleOf = (r: Row) => parse4(r.sale_in, r.sale_out, r.sale_cr, r.sale_cw)
function lower(a: Prices4, b: Prices4) {
  return (
    a.in_micros_per_m < b.in_micros_per_m ||
    a.out_micros_per_m < b.out_micros_per_m ||
    a.cache_read_micros_per_m < b.cache_read_micros_per_m ||
    a.cache_write_micros_per_m < b.cache_write_micros_per_m
  )
}
const share = (r: Row) => {
  if (r.exclusive) return 1
  if (!r.tpm_limit || !r.reserved_tpm) return 0
  return Math.min(1, r.reserved_tpm / r.tpm_limit)
}

interface RowEst {
  dailyGross: number
  dailyCost: number
  dailySale: number
}
function rowEst(r: Row): RowEst | null {
  const c = costOf(r)
  const s = saleOf(r)
  if (!r.cand || !r.open_price || !c || !s || blend(r.open_price) <= 0) return null
  const dailyGross = r.cand.gross_30d_micros / 30
  const units = (dailyGross / blend(r.open_price)) * share(r)
  return { dailyGross, dailyCost: units * blend(c), dailySale: units * blend(s) }
}
const isPrepay = computed(() => form.payment_terms !== 'postpay_monthly')
const prepayMicros = computed(() => (isPrepay.value ? yuanFenToMicros(form.prepay_total) : 0))
const validDays = computed(() => {
  const [a, b] = form.range
  return a && b ? dayjs(b).diff(dayjs(a), 'day') + 1 : 0
})
const est = computed(() => {
  const list = rows.value.map(rowEst)
  const known = list.filter((x): x is RowEst => !!x)
  const dailyCost = known.reduce((s, x) => s + x.dailyCost, 0)
  const dailySale = known.reduce((s, x) => s + x.dailySale, 0)
  const grossAll = rows.value.reduce((s, r) => s + (r.cand?.gross_30d_micros ?? 0), 0)
  const dailyGrossAll = Math.floor(grossAll / 30)
  const cap = dailyGrossAll > 0 ? Math.min(PO_PREPAY_CAP, dailyGrossAll * PO_PREPAY_DAYS) : PO_PREPAY_NEW_CAP
  const days = isPrepay.value && prepayMicros.value && dailyCost > 0 ? prepayMicros.value / dailyCost : null
  const marginRate = dailySale > 0 ? (dailySale - dailyCost) / dailySale : null
  const horizon = days === null ? validDays.value : Math.min(days, validDays.value)
  return {
    complete: known.length === rows.value.length && rows.value.length > 0,
    any: known.length > 0,
    dailyCost,
    dailySale,
    days,
    marginRate,
    marginTotal: (dailySale - dailyCost) * horizon,
    horizon,
    cap,
    hasSales: dailyGrossAll > 0,
  }
})
/** 供应商卖家等级（工作台候选带出；编辑草稿时取详情里的） */
const supplierGrade = computed(() => detail.value?.grade?.supplier_grade ?? rows.value.find((r) => r.cand)?.cand?.seller_grade ?? null)
const gradeFactor = computed(() => detail.value?.grade?.prepay_cap_factor_ppm ?? GRADE_CAP_FACTOR[supplierGrade.value?.grade ?? 'normal'] ?? 1_000_000)
const capWithGrade = computed(() => Math.floor((est.value.cap * gradeFactor.value) / 1_000_000))
const depositEst = computed(() => {
  const pre = prepayMicros.value ?? 0
  if (!isPrepay.value || !pre) return null
  const full = form.payment_terms === 'prepay_full' && pre > PO_DEPOSIT_FULL_THRESHOLD
  const relay = rows.value.some((r) => r.cand?.source_tag === 'relay')
  if (!full && !relay) return null
  return { amount: Math.floor((pre * PO_DEPOSIT_RATIO_PPM) / 1_000_000 / 10_000) * 10_000, reason: full ? '全额预付超过 ¥50,000' : '采购行里有中转类挂牌' }
})
const needsSuper = computed(() => (prepayMicros.value ?? 0) > PO_REVIEW_THRESHOLD || rows.value.some((r) => r.floor_override && !r.exclusive))

/** 分批预付计划预览（与后端供应商签署后生成批次的算法一致） */
const plan = computed(() => {
  const total = prepayMicros.value
  if (!isPrepay.value || !total) return []
  let size = total
  if (form.payment_terms === 'prepay_tranche') {
    const t = yuanFenToMicros(form.tranche_amount)
    if (t && t < total) size = t
  }
  const out: { n: number; amount: number }[] = []
  let left = total
  for (let i = 0; left > 0 && i < 200; i++) {
    const amt = Math.min(size, left)
    left -= amt
    out.push({ n: i + 1, amount: amt })
  }
  return out
})

// ---------------- 校验与提交 ----------------
function validate(): POInput2 | null {
  Object.keys(errors).forEach((k) => delete errors[k])
  if (!supplier.value) {
    Message.error('请先从采购工作台选择供应商的挂牌')
    return null
  }
  if (!rows.value.length) errors.items = '至少一行采购明细'
  const items = rows.value.map((r, i) => {
    const c = costOf(r)
    const s = saleOf(r)
    const dppm = discountPpm(r)
    if (r.price_mode === 'ref_discount') {
      if (!dppm || dppm < 1 || dppm > 1_000_000) errors[`cost_${i}`] = '折扣填 0.0001%～100%（85 折填 85）'
      else if (!refOf(r)) errors[`cost_${i}`] = '查不到这个模型的官方参考价，不能用参考价折扣定价（改用固定采购价）'
    } else if (!c || !c.in_micros_per_m || !c.out_micros_per_m) errors[`cost_${i}`] = '采购输入、输出价必填，最多 4 位小数'
    if (!s || !s.in_micros_per_m || !s.out_micros_per_m) errors[`sale_${i}`] = '售价输入、输出价必填，最多 4 位小数'
    if (c && s && lower(s, c)) errors[`sale_${i}`] = '售价不得低于采购价（四项逐项）'
    else if (c && s && !r.exclusive && !r.floor_override && r.open_price && lower(s, r.open_price))
      errors[`sale_${i}`] = '非独家售价默认不低于供应商开放挂牌价；合同约定可以更低时勾选豁免（提交时须写明理由）'
    const rpm = r.reserved_rpm ?? 0
    const tpm = r.reserved_tpm ?? 0
    if (rpm <= 0 || tpm <= 0) errors[`res_${i}`] = '预留 RPM、TPM 必须是正整数'
    else if (r.rpm_limit && r.tpm_limit) {
      if (r.exclusive && (rpm > r.rpm_limit || tpm > r.tpm_limit)) errors[`res_${i}`] = `不能超过挂牌声明的限速（RPM ${r.rpm_limit}、TPM ${r.tpm_limit}）`
      if (!r.exclusive && (rpm >= r.rpm_limit || tpm >= r.tpm_limit)) errors[`res_${i}`] = `非独家时要小于挂牌声明的限速（RPM ${r.rpm_limit}、TPM ${r.tpm_limit}），给开放挂牌留余量`
    }
    const refMode = r.price_mode === 'ref_discount'
    return {
      source_listing_id: r.listing_id,
      price_mode: r.price_mode,
      discount_ppm: refMode ? dppm : null,
      cost_in_micros_per_m: c?.in_micros_per_m ?? 0,
      cost_out_micros_per_m: c?.out_micros_per_m ?? 0,
      cost_cache_read_micros_per_m: c?.cache_read_micros_per_m ?? null,
      cost_cache_write_micros_per_m: c?.cache_write_micros_per_m ?? null,
      sale_in_micros_per_m: s?.in_micros_per_m ?? 0,
      sale_out_micros_per_m: s?.out_micros_per_m ?? 0,
      sale_cache_read_micros_per_m: s?.cache_read_micros_per_m ?? null,
      sale_cache_write_micros_per_m: s?.cache_write_micros_per_m ?? null,
      sale_floor_override: !r.exclusive && r.floor_override,
      reserved_rpm: rpm,
      reserved_tpm: tpm,
      exclusive: r.exclusive,
    }
  })
  let prepay = 0
  let tranche: number | null = null
  if (isPrepay.value) {
    const v = yuanFenToMicros(form.prepay_total)
    if (!v) errors.prepay_total = '预付总额必填，精确到分'
    else prepay = v
    if (form.payment_terms === 'prepay_tranche') {
      const t = yuanFenToMicros(form.tranche_amount)
      if (!t) errors.tranche_amount = '分批预付要填每批金额，精确到分'
      else if (v && t > v) errors.tranche_amount = '每批金额不能超过预付总额'
      else tranche = t
    }
  }
  const alert = form.low_balance_alert === '' ? 0 : yuanFenToMicros(form.low_balance_alert)
  if (alert === null) errors.low_balance_alert = '金额格式不对，精确到分'
  const [a, b] = form.range
  if (!a || !b) errors.range = '有效期起止必填'
  else if (!dayjs(b).add(1, 'day').isAfter(dayjs())) errors.range = '有效期结束时间已过'
  if (form.retention !== 'none' && (!form.retention_days || form.retention_days <= 0)) errors.retention_days = '留存时请填写留存天数'
  const qrules = rulesBody()
  if (!qrules) errors.rules = '扣款规则不完整：比例取 0～100%，时限须 响应 ≤ 方案 ≤ 修复，三档比例合计不超过 100%'
  if (Object.keys(errors).length) {
    Message.error('请先修正标红的项')
    return null
  }
  const data: PODataTerms = { retention: form.retention, training: form.training, region: form.region }
  if (form.retention !== 'none') data.retention_days = form.retention_days ?? null
  if (form.data_note.trim()) data.note = form.data_note.trim()
  return {
    supplier_id: supplier.value.id,
    supplier_type: form.supplier_type,
    payment_terms: form.payment_terms,
    prepay_total_micros: prepay,
    tranche_amount_micros: tranche,
    tranche_trigger_ppm: form.payment_terms === 'prepay_tranche' ? Math.round(form.tranche_trigger_pct) * 10_000 : null,
    low_balance_alert_micros: alert ?? 0,
    valid_from: dayjs(a).startOf('day').toISOString(),
    valid_to: dayjs(b).add(1, 'day').startOf('day').toISOString(),
    unused_policy: form.unused_policy,
    extend_days: form.unused_policy === 'extend_then_refund' ? form.extend_days : null,
    overage_allowed: isPrepay.value && form.overage_allowed,
    quality_terms: form.quality_terms.trim(),
    data_terms: data,
    remark: form.remark.trim(),
    quality_rules: qrules ?? undefined,
    items,
  }
}

// 「保存并提交」先保存草稿，再到详情页打开提交确认（系统预检、黄项勾选已知悉、命中关联或豁免写说明），后续按审批模式流转
async function save(submit: boolean) {
  if (loading.value || loadFailed.value || saving.value) return
  const body = validate()
  if (!body) return
  saving.value = true
  try {
    const d = editId.value ? await updatePurchaseOrder2(editId.value, body, { silent: true }) : await createPurchaseOrder2(body, { silent: true })
    guard.markClean()
    if (submit) {
      router.push({ path: `/admin/procurement/orders/${d.id}`, query: { submit: '1' } })
      return
    }
    Message.success('草稿已保存')
    detail.value = d
    if (!editId.value) router.replace(`/admin/procurement/orders/${d.id}/edit`)
  } catch (e) {
    toastErr(e)
  } finally {
    saving.value = false
  }
}

function remove() {
  if (!editId.value) return
  Modal.warning({
    title: '删除草稿',
    content: '删除后不可恢复（只能删除从未提交过的草稿；提交过的请在详情页取消）。',
    hideCancel: false,
    okText: '删除',
    onOk: async () => {
      try {
        await deletePurchaseOrder(editId.value, { silent: true })
        Message.success('已删除')
        guard.markClean()
        router.push({ path: '/admin/procurement', query: { tab: 'orders' } })
      } catch (e) {
        toastErr(e)
      }
    },
  })
}

const pct = (v: number | null) => (v === null ? '—' : `${(v * 100).toFixed(1)}%`)
const money = (v: number) => formatMoney(Math.round(v))
const title = computed(() => (editId.value ? `编辑采购单 ${detail.value?.po_no ?? ''}` : '新建采购单'))
</script>

<template>
  <div class="st-page">
    <PageHeader :title="title" :breadcrumb="['平台采购', editId ? '编辑采购单' : '新建采购单']">
      <template #extra>
        <a-button @click="router.back()">返回</a-button>
        <a-button v-if="editId && detail && !detail.submitted_at" status="danger" :disabled="loading || loadFailed || saving" @click="remove">删除草稿</a-button>
        <a-button :disabled="loading || loadFailed" :loading="saving" @click="save(false)">保存草稿</a-button>
        <a-button type="primary" :disabled="loading || loadFailed" :loading="saving" @click="save(true)">保存并提交</a-button>
      </template>
    </PageHeader>
    <a-alert v-if="detail?.return_reason" type="warning">退回草稿：{{ detail.return_reason }}</a-alert>

    <a-alert v-if="loadFailed" type="error">
      采购单加载失败，请重试
      <template #action><a-button size="small" @click="loadForm">重试</a-button></template>
    </a-alert>
    <a-spin v-else :loading="loading" class="pe-spin">
      <div class="pe-grid">
        <div class="pe-main">
          <!-- 供应商 -->
          <div class="st-card">
            <h3 class="st-section-title">供应商</h3>
            <div v-if="supplier" class="pe-supplier">
              <div>
                <div class="pe-name">{{ supplier.display_name }}</div>
                <div class="pe-s">企业实名 · 现有卖家 <CopyText :text="supplier.id" /></div>
                <div v-if="supplierGrade" class="pe-s pe-grade">
                  卖家等级 <SupplierGrade :grade="supplierGrade.grade" :is-new="supplierGrade.is_new" :changed-at="supplierGrade.changed_at" />
                  <span :class="{ 'pe-warn': supplierGrade.grade === 'watch' || supplierGrade.grade === 'suspended' }">{{ GRADE_HINT[supplierGrade.grade] }}</span>
                </div>
              </div>
              <a-form-item label="供应商类型" extra="将展示在买家端挂牌信息中" class="pe-inline">
                <a-radio-group v-model="form.supplier_type" type="button">
                  <a-radio v-for="(l, k) in SUPPLIER_TYPE" :key="k" :value="k">{{ l }}</a-radio>
                </a-radio-group>
              </a-form-item>
            </div>
            <a-empty v-else description="还没有选择供应商：请回到采购工作台，按资产发起采购">
              <a-button type="primary" @click="router.push({ path: '/admin/procurement', query: { tab: 'workbench' } })">去采购工作台</a-button>
            </a-empty>
          </div>

          <!-- 采购行 -->
          <div class="st-card">
            <div class="pe-head">
              <h3 class="st-section-title">采购明细</h3>
              <a-button size="small" :disabled="!supplier" @click="openAdd"><template #icon><icon-plus /></template>添加采购行</a-button>
            </div>
            <div class="pe-s pe-unit">单价单位：元 / 百万 Token，最多 4 位小数；缓存价格不填时按输入价。售价不得低于采购价且不得高于模型限价。</div>
            <div v-if="errors.items" class="pe-err">{{ errors.items }}</div>
            <div v-for="(r, i) in rows" :key="r.listing_id" class="pe-row">
              <div class="pe-row__head">
                <div>
                  <span class="pe-name">{{ r.model_code }}</span>
                  <span class="pe-s st-num"> @{{ r.short_code }} · {{ r.asset_name }}</span>
                </div>
                <a-link status="danger" @click="removeRow(i)">移除</a-link>
              </div>
              <div class="pe-facts">
                <span>开放挂牌价 <UnitPrice :value="r.open_price?.in_micros_per_m" bare /> / <UnitPrice :value="r.open_price?.out_micros_per_m" bare /></span>
                <span v-if="r.cand">参考价 <UnitPrice :value="r.cand.ref_price_in_micros_per_m" bare /> / <UnitPrice :value="r.cand.ref_price_out_micros_per_m" bare /></span>
                <span v-if="r.cand?.market_min_in_micros_per_m">市场最低输入价 <UnitPrice :value="r.cand.market_min_in_micros_per_m" bare /></span>
                <span v-if="r.rpm_limit">声明限速 RPM {{ formatNumber(r.rpm_limit) }} / TPM {{ formatNumber(r.tpm_limit) }}</span>
                <span v-if="r.cand">近 30 天成交 <Money :value="r.cand.gross_30d_micros" /></span>
                <span v-else class="pe-warn">来源挂牌已下架或状态变化，无法估算</span>
              </div>
              <a-row :gutter="12">
                <a-col :span="12">
                  <div class="pe-label pe-mode">
                    采购价
                    <a-radio-group v-model="r.price_mode" size="mini" type="button">
                      <a-radio value="fixed">固定价</a-radio>
                      <a-radio value="ref_discount">参考价 × 折扣</a-radio>
                    </a-radio-group>
                  </div>
                  <template v-if="r.price_mode === 'fixed'">
                    <div class="pe-s">输入 / 输出 / 缓存读 / 缓存写</div>
                    <div class="pe-4">
                      <a-input v-model="r.cost_in" placeholder="输入" />
                      <a-input v-model="r.cost_out" placeholder="输出" />
                      <a-input v-model="r.cost_cr" placeholder="同输入" />
                      <a-input v-model="r.cost_cw" placeholder="同输入" />
                    </div>
                  </template>
                  <template v-else>
                    <a-input-number v-model="r.discount_pct" :min="0.0001" :max="100" :precision="4" placeholder="如 85" style="width: 160px">
                      <template #prefix>参考价 ×</template>
                      <template #suffix>%</template>
                    </a-input-number>
                    <div v-if="refCostOf(r)" class="pe-s">
                      按{{ r.ref_snapshot ? '草稿保存时' : '当前' }}参考价试算：输入 <UnitPrice :value="refCostOf(r)!.in_micros_per_m" bare /> / 输出 <UnitPrice :value="refCostOf(r)!.out_micros_per_m" bare />
                    </div>
                    <div class="pe-s">采购价在提交审批时锁定 <a-tooltip content="采购价在提交审批时按官方参考价锁定，之后参考价变动不影响已提交的采购单。"><icon-question-circle class="pe-help" /></a-tooltip></div>
                  </template>
                  <div v-if="errors[`cost_${i}`]" class="pe-err">{{ errors[`cost_${i}`] }}</div>
                </a-col>
                <a-col :span="12">
                  <div class="pe-label">上线售价（输入 / 输出 / 缓存读 / 缓存写）</div>
                  <div class="pe-4">
                    <a-input v-model="r.sale_in" placeholder="输入" />
                    <a-input v-model="r.sale_out" placeholder="输出" />
                    <a-input v-model="r.sale_cr" placeholder="同输入" />
                    <a-input v-model="r.sale_cw" placeholder="同输入" />
                  </div>
                  <div v-if="errors[`sale_${i}`]" class="pe-err">{{ errors[`sale_${i}`] }}</div>
                </a-col>
              </a-row>
              <div class="pe-row__foot">
                <span class="pe-label">预留 RPM</span>
                <a-input-number v-model="r.reserved_rpm" :min="1" :precision="0" style="width: 120px" />
                <span class="pe-label">预留 TPM</span>
                <a-input-number v-model="r.reserved_tpm" :min="1" :precision="0" style="width: 150px" />
                <a-checkbox v-model="r.exclusive">独家（供应商同资产开放挂牌暂停到采购单结束）</a-checkbox>
                <a-checkbox v-if="!r.exclusive" v-model="r.floor_override">豁免售价下限（提交时须写明理由）</a-checkbox>
              </div>
              <div v-if="errors[`res_${i}`]" class="pe-err">{{ errors[`res_${i}`] }}</div>
              <div v-if="rowEst(r)" class="pe-s">
                估算：平台采购挂牌约分走 {{ (share(r) * 100).toFixed(0) }}% 的量，日均采购成本 {{ money(rowEst(r)!.dailyCost) }}、日均销售额 {{ money(rowEst(r)!.dailySale) }}
              </div>
            </div>
          </div>

          <!-- 付款 -->
          <div class="st-card">
            <h3 class="st-section-title">付款方式</h3>
            <a-form :model="form" layout="vertical">
              <a-form-item>
                <a-radio-group v-model="form.payment_terms" type="button">
                  <a-radio v-for="(l, k) in PAYMENT_TERMS" :key="k" :value="k">{{ l }}</a-radio>
                </a-radio-group>
                <template #extra>{{ PAYMENT_TERMS_HINT[form.payment_terms] }}</template>
              </a-form-item>
              <a-row v-if="isPrepay" :gutter="16">
                <a-col :span="8">
                  <a-form-item label="预付总额（元）" required :validate-status="errors.prepay_total ? 'error' : undefined" :help="errors.prepay_total || undefined">
                    <a-input v-model="form.prepay_total" placeholder="精确到分" />
                  </a-form-item>
                </a-col>
                <a-col v-if="form.payment_terms === 'prepay_tranche'" :span="8">
                  <a-form-item label="每批金额（元）" required :validate-status="errors.tranche_amount ? 'error' : undefined" :help="errors.tranche_amount || undefined">
                    <a-input v-model="form.tranche_amount" placeholder="精确到分" />
                  </a-form-item>
                </a-col>
                <a-col v-if="form.payment_terms === 'prepay_tranche'" :span="8">
                  <a-form-item label="下一批触发线（已付预付的消耗比例）">
                    <a-input-number v-model="form.tranche_trigger_pct" :min="1" :max="100" :precision="0" style="width: 100%">
                      <template #suffix>%</template>
                    </a-input-number>
                  </a-form-item>
                </a-col>
                <a-col :span="8">
                  <a-form-item label="最低剩余提醒线（元）" :validate-status="errors.low_balance_alert ? 'error' : undefined" :help="errors.low_balance_alert || '低于时提醒运营和财务；0 不提醒'">
                    <a-input v-model="form.low_balance_alert" placeholder="0" />
                  </a-form-item>
                </a-col>
                <a-col :span="16">
                  <a-form-item label="预付用完后">
                    <a-radio-group v-model="form.overage_allowed">
                      <a-radio :value="false">自动暂停平台采购挂牌（默认）</a-radio>
                      <a-radio :value="true">允许超额，超出部分记应付、后付月结</a-radio>
                    </a-radio-group>
                  </a-form-item>
                </a-col>
              </a-row>
              <div v-if="plan.length" class="pe-plan">
                <div class="pe-label">付款计划（供应商签署后生成；第 1 批立即待付，其余到触发线生成待办）</div>
                <div class="pe-plan__list">
                  <span v-for="b in plan.slice(0, 12)" :key="b.n" class="pe-plan__item">第 {{ b.n }} 批 <Money :value="b.amount" /></span>
                  <span v-if="plan.length > 12" class="pe-s">… 共 {{ plan.length }} 批</span>
                </div>
              </div>
              <a-alert v-if="!isPrepay">后付月结：不打预付，每笔调用按采购价记「应付供应商」。每月 3 日（北京时间）出上月采购对账单，供应商确认（7 天不回视为确认）后财务登记专票、生成付款。</a-alert>
            </a-form>
          </div>

          <!-- 有效期与条款 -->
          <div class="st-card">
            <h3 class="st-section-title">有效期与条款</h3>
            <a-form :model="form" layout="vertical">
              <a-row :gutter="16">
                <a-col :span="10">
                  <a-form-item label="有效期（含首尾两天）" required :validate-status="errors.range ? 'error' : undefined" :help="errors.range || `共 ${validDays} 天`">
                    <a-range-picker v-model="form.range" value-format="YYYY-MM-DD" style="width: 100%" />
                  </a-form-item>
                </a-col>
                <a-col :span="8">
                  <a-form-item label="到期没用完">
                    <a-select v-model="form.unused_policy">
                      <a-option v-for="(l, k) in UNUSED_POLICY" :key="k" :value="k">{{ l }}</a-option>
                    </a-select>
                  </a-form-item>
                </a-col>
                <a-col v-if="form.unused_policy === 'extend_then_refund'" :span="6">
                  <a-form-item label="顺延天数">
                    <a-input-number v-model="form.extend_days" :min="1" :max="365" :precision="0" style="width: 100%" />
                  </a-form-item>
                </a-col>
              </a-row>
              <a-alert v-if="form.unused_policy === 'forfeit'" type="warning" class="pe-gap">选择「到期作废」时，采购折扣须经财务确认。</a-alert>
              <a-form-item label="质量条款（文字，进合同）">
                <a-textarea v-model="form.quality_terms" :max-length="5000" show-word-limit :auto-size="{ minRows: 3, maxRows: 8 }" />
              </a-form-item>
              <div class="pe-label">扣款规则</div>
              <div class="pe-s">扣款金额 = 认定时段采购成本 × 扣款比例</div>
              <div class="pe-rules">
                <div class="pe-rule">
                  <b>可用性不达标</b>
                  目标可用率 <a-input-number v-model="rulesForm.av_target" :min="0" :max="100" :precision="4" size="small" class="pe-n" /> %，
                  每低 <a-input-number v-model="rulesForm.av_step" :min="0" :max="100" :precision="4" size="small" class="pe-n" /> 个百分点
                  扣 <a-input-number v-model="rulesForm.av_deduct" :min="0" :max="100" :precision="4" size="small" class="pe-n" /> %，
                  最多 <a-input-number v-model="rulesForm.av_cap" :min="0" :max="100" :precision="4" size="small" class="pe-n" /> %
                </div>
                <div class="pe-rule">
                  <b>故障响应超时</b>
                  响应 <a-input-number v-model="rulesForm.rs_respond_h" :min="1" :precision="0" size="small" class="pe-n" /> 小时 / 方案
                  <a-input-number v-model="rulesForm.rs_plan_h" :min="1" :precision="0" size="small" class="pe-n" /> 小时 / 修复
                  <a-input-number v-model="rulesForm.rs_fix_h" :min="1" :max="2160" :precision="0" size="small" class="pe-n" /> 小时；
                  超时分别扣故障前 <a-input-number v-model="rulesForm.rs_window" :min="1" :max="365" :precision="0" size="small" class="pe-n" /> 天采购成本的
                  <a-input-number v-model="rulesForm.rs_respond" :min="0" :max="100" :precision="4" size="small" class="pe-n" /> % /
                  <a-input-number v-model="rulesForm.rs_plan" :min="0" :max="100" :precision="4" size="small" class="pe-n" /> % /
                  <a-input-number v-model="rulesForm.rs_fix" :min="0" :max="100" :precision="4" size="small" class="pe-n" /> %，可叠加
                </div>
                <div class="pe-rule">
                  <b>掉包 / 降级</b>
                  认定时段采购成本全额扣回，另加罚 <a-input-number v-model="rulesForm.sub_penalty" :min="0" :max="100" :precision="4" size="small" class="pe-n" /> %（默认 0）；
                  验真、抽检认定掉包时系统自动生成待复核扣款单
                </div>
                <div class="pe-s">供应商可在 7 日内申辩；扣款依次从预付余额、应付款中抵扣，不足部分转为追偿。<template v-if="!session.singleAdmin">扣款由运营发起、财务复核，超过 5 万元须经超管审批。</template><template v-else>扣款发起即通知供应商。</template></div>
                <div v-if="errors.rules" class="pe-err">{{ errors.rules }}</div>
              </div>
              <div class="pe-label">数据条款（如实声明，进挂牌披露）</div>
              <a-row :gutter="16">
                <a-col :span="6">
                  <a-form-item label="请求内容留存">
                    <a-select v-model="form.retention">
                      <a-option value="none">不留存</a-option>
                      <a-option value="temporary">临时留存</a-option>
                      <a-option value="stored">长期留存</a-option>
                    </a-select>
                  </a-form-item>
                </a-col>
                <a-col v-if="form.retention !== 'none'" :span="5">
                  <a-form-item label="留存天数" :validate-status="errors.retention_days ? 'error' : undefined" :help="errors.retention_days || undefined">
                    <a-input-number v-model="form.retention_days" :min="1" :precision="0" style="width: 100%" />
                  </a-form-item>
                </a-col>
                <a-col :span="6">
                  <a-form-item label="存储地域">
                    <a-select v-model="form.region">
                      <a-option value="domestic">境内</a-option>
                      <a-option value="overseas">境外</a-option>
                    </a-select>
                  </a-form-item>
                </a-col>
                <a-col :span="7">
                  <a-form-item label="用于训练">
                    <a-switch v-model="form.training" /><span class="pe-s pe-sw">{{ form.training ? '会用于训练' : '不用于训练' }}</span>
                  </a-form-item>
                </a-col>
              </a-row>
              <a-form-item label="数据条款补充说明">
                <a-input v-model="form.data_note" :max-length="500" />
              </a-form-item>
              <a-form-item label="内部备注（供应商看不到）">
                <a-textarea v-model="form.remark" :max-length="1000" show-word-limit :auto-size="{ minRows: 2, maxRows: 5 }" />
              </a-form-item>
              <div class="pe-s">协议：供应商在卖家中心确认时签署当前版本的《平台采购协议》，版本号记在采购单上。</div>
            </a-form>
          </div>
        </div>

        <!-- 右侧估算 -->
        <div class="pe-side">
          <div class="st-card">
            <h3 class="st-section-title">实时估算</h3>
            <template v-if="est.any">
              <div class="pe-kv"><span>日均采购成本</span><b class="st-num">{{ money(est.dailyCost) }}</b></div>
              <div class="pe-kv"><span>日均销售额</span><b class="st-num">{{ money(est.dailySale) }}</b></div>
              <div v-if="isPrepay" class="pe-kv">
                <span>预付够用天数</span><b class="st-num">{{ est.days === null ? '—' : `${formatNumber(est.days, 1)} 天` }}</b>
              </div>
              <div class="pe-kv"><span>预计毛利率</span><b class="st-num" :class="{ 'pe-neg': (est.marginRate ?? 0) < 0 }">{{ pct(est.marginRate) }}</b></div>
              <div class="pe-kv">
                <span>预计毛利（{{ formatNumber(est.horizon, 0) }} 天）</span><b class="st-num">{{ money(est.marginTotal) }}</b>
              </div>
              <div v-if="isPrepay && est.days !== null && est.days > validDays" class="pe-warn pe-gap">
                按估算有效期内用不完预付（到期{{ UNUSED_POLICY[form.unused_policy] }}），可降低预付或改分批。
              </div>
              <div v-if="!est.complete" class="pe-s pe-gap">部分采购行价格未填或缺少平台数据，未计入估算。</div>
            </template>
            <div v-else class="pe-s">填好采购价和售价后显示。</div>
            <a-divider />
            <div class="pe-kv">
              <span>预付上限参考</span><b class="st-num">{{ formatMoney(est.cap) }}</b>
            </div>
            <div class="pe-s">
              {{ est.hasSales ? `min(¥200,000，近 30 天日均成交 × ${PO_PREPAY_DAYS} 天)` : '近 30 天没有成交，按新供应商首单 ¥10,000' }}；与该供应商其他生效采购单的未消耗预付合计，以提交结果为准。
            </div>
            <div v-if="gradeFactor !== 1_000_000" class="pe-kv">
              <span>× 等级系数（{{ (gradeFactor / 1e6).toFixed(1) }}）</span><b class="st-num">{{ formatMoney(capWithGrade) }}</b>
            </div>
            <div v-if="isPrepay && prepayMicros && prepayMicros > capWithGrade" class="pe-warn pe-gap">预付总额超过上限参考，提交可能被拒；可降低预付或改后付月结。</div>
            <a-divider />
            <div class="pe-kv">
              <span>履约保证金（估）</span><b class="st-num">{{ depositEst ? formatMoney(depositEst.amount) : '不要求' }}</b>
            </div>
            <div class="pe-s">
              <template v-if="depositEst">{{ depositEst.reason }}，默认为预付额的 20%，到账后方可登记预付。以提交结果为准。</template>
              <template v-else>全额预付超过 ¥50,000 或采购行里有中转类挂牌（且有预付）时要求。</template>
            </div>
            <a-divider />
            <div class="pe-kv"><span>提交后</span><b>{{ session.singleAdmin ? '直接发给供应商签署' : needsSuper ? '财务复核 → 超管审批' : '财务复核' }}</b></div>
            <div v-if="!session.singleAdmin" class="pe-s">预付总额超过 ¥50,000 或有售价下限豁免的须超管审批。</div>
            <div class="pe-s pe-gap">
              估算基于来源挂牌近 30 天成交数据，仅供参考。
            </div>
          </div>
        </div>
      </div>
    </a-spin>

    <a-modal :mask-closable="false" v-model:visible="addVisible" title="添加采购行" :width="820" :footer="false" unmount-on-close>
      <div class="pe-addbar">
        <a-input-search v-model="addQuery" placeholder="资产名、挂牌短码（只显示同一供应商的挂牌）" search-button @search="searchAdd" @press-enter="searchAdd" />
      </div>
      <a-table row-key="listing_id" :data="addList" :loading="addLoading" :pagination="false" size="small" :scroll="{ y: 420 }">
        <template #empty><a-empty description="没有该供应商的其他候选挂牌" /></template>
        <template #columns>
          <a-table-column title="模型 / 挂牌"><template #cell="{ record }">{{ record.model_code }} <span class="pe-s st-num">@{{ record.short_code }} · {{ record.asset_name }}</span></template></a-table-column>
          <a-table-column title="开放挂牌价" align="right">
            <template #cell="{ record }"><UnitPrice :value="record.price.in_micros_per_m" bare /> / <UnitPrice :value="record.price.out_micros_per_m" bare /></template>
          </a-table-column>
          <a-table-column title="近 30 天成交" align="right"><template #cell="{ record }"><Money :value="record.gross_30d_micros" /></template></a-table-column>
          <a-table-column title="" :width="90">
            <template #cell="{ record }">
              <span v-if="record.live_po_id" class="pe-s">已在采购单上</span>
              <a-link v-else @click="addRow(record)">添加</a-link>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </a-modal>
  </div>
</template>

<style scoped>
.pe-spin { display: block; }
.pe-grid { display: grid; grid-template-columns: minmax(0, 1fr) 320px; gap: 16px; align-items: start; }
.pe-main { display: flex; flex-direction: column; gap: 16px; min-width: 0; }
.pe-side { position: sticky; top: calc(var(--st-topbar-h) + 16px); }
@media (max-width: 1279px) { .pe-grid { grid-template-columns: minmax(0, 1fr); } .pe-side { position: static; } }
.pe-head { display: flex; justify-content: space-between; align-items: flex-start; }
.pe-supplier { display: flex; justify-content: space-between; align-items: center; gap: 16px; flex-wrap: wrap; }
.pe-inline { margin-bottom: 0; }
.pe-name { font-weight: 600; }
.pe-s { font-size: 12px; color: var(--st-text-3); }
.pe-unit { margin: -8px 0 12px; }
.pe-label { font-size: 12px; color: var(--st-text-2); margin-bottom: 4px; }
.pe-row { border: 1px solid var(--st-table-line); border-radius: var(--st-radius-input); padding: 12px 14px; margin-bottom: 12px; display: flex; flex-direction: column; gap: 8px; }
.pe-row__head { display: flex; justify-content: space-between; align-items: center; }
.pe-row__foot { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
.pe-facts { display: flex; flex-wrap: wrap; gap: 4px 16px; font-size: 12px; color: var(--st-text-3); }
.pe-4 { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 6px; }
.pe-err { font-size: 12px; color: var(--st-danger); }
.pe-warn { font-size: 12px; color: var(--st-warning); }
.pe-neg { color: var(--st-danger); }
.pe-gap { margin-top: 8px; }
.pe-sw { margin-left: 8px; }
.pe-plan { margin-top: 4px; }
.pe-plan__list { display: flex; flex-wrap: wrap; gap: 6px 16px; font-size: 13px; }
.pe-kv { display: flex; justify-content: space-between; align-items: baseline; font-size: 13px; color: var(--st-text-2); padding: 4px 0; }
.pe-kv b { color: var(--st-text-1); font-weight: 600; }
.pe-addbar { margin-bottom: 12px; }
.pe-grade { display: flex; gap: 6px; align-items: center; flex-wrap: wrap; margin-top: 4px; }
.pe-mode { display: flex; align-items: center; gap: 8px; }
.pe-rules { display: flex; flex-direction: column; gap: 8px; background: var(--st-bg-page); border-radius: var(--st-radius-input); padding: 10px 12px; margin-bottom: 16px; font-size: 13px; color: var(--st-text-2); }
.pe-rule { line-height: 32px; }
.pe-rule b { color: var(--st-text-1); margin-right: 6px; }
.pe-n { width: 96px; margin: 0 2px; }
.pe-help { color: var(--st-text-3); cursor: help; vertical-align: -2px; }
</style>
