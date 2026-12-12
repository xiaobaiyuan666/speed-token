<script setup lang="ts">
/**
 * 卖家中心「平台供应商」（照百度词元所「申报 → 平台审核 → 签约」）。
 * 企业实名、已开通卖出能力的卖家申请成为平台供应商：写可供应资产（引用自己的挂牌）、承诺容量、报价、接受的付款方式、税率、资质、联系人。
 * 草稿随时保存；提交后运营初审 → 财务复核；退回补充时改完重新提交；审核中可撤回；通过后成为平台供应商，平台按报价发起采购单。
 * 已是平台供应商的可「申请变更资料」（按当前档案预填，同样审核，通过前档案不变）。
 * 接口：GET /api/console/sell/supplier、/supplier/listings；POST /supplier-applications、PUT /{id}、POST /{id}/submit | withdraw | discard。
 * 平台自营：分栏不显示「成为平台供应商」；旧地址打开时，还不是供应商的只说明「自营身份不适用」，不显示申请表（已有供应商档案的照常显示）。
 * 新建入驻申请时后端预填：营业执照沿用企业实名材料（复制一份）、联系人取实名经办人、可供应资产取在售挂牌（RPM / TPM 取挂牌限速、采购价取当前挂牌价），都可改。
 */
import { computed, onMounted, reactive, ref } from 'vue'
import { useRouter } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import {
  createSupplierApp,
  discardSupplierApp,
  getSupplierHome,
  listSupplierListings,
  saveSupplierApp,
  submitSupplierApp,
  withdrawSupplierApp,
  type AppForm,
  type QualKind,
  type SupplierApp,
  type SupplierHome,
  type SupplierListing,
} from '@/api/console/sell-supplier'
import type { POPaymentTerms, SupplierType } from '@/api/console/sell-purchase-orders'
import { formatNumber, formatTime, microToUnitPrice } from '@/utils/format'
import {
  APP_ACTION,
  APP_KIND,
  APP_STATUS,
  appStep,
  microsToInput,
  QUAL_KIND,
  SUPPLIER_TYPE_TEXT,
  TAX_OPTIONS,
  TAX_RATE_REVIEW,
  TERMS_OPTIONS,
  TERMS_TEXT,
  unitYuanToMicros,
} from '@/utils/supplier'
import UploadField, { type UploadedItem } from './Account/UploadField.vue'
import { errMsg } from './Statements/helpers'
import { useSessionStore } from '@/stores/session'
import { isSelfOperated, SELF_OP_HINT, SELF_OP_NA } from '@/utils/self-operated'

const router = useRouter()
/** 平台自营且还不是供应商：不适用 */
const selfOp = computed(() => isSelfOperated(useSessionStore().account))
const loading = ref(true)
const loadError = ref('')
const home = ref<SupplierHome | null>(null)
const listings = ref<SupplierListing[]>([])

const cur = computed<SupplierApp | null>(() => home.value?.current ?? null)
const editable = computed(() => !!cur.value && (cur.value.status === 'draft' || cur.value.status === 'returned'))
const pending = computed(() => !!cur.value && (cur.value.status === 'pending_initial' || cur.value.status === 'pending_review'))

interface LineRow {
  listing_id: string
  rpm: number | undefined
  tpm: number | undefined
  daily: number | undefined
  price_mode: 'fixed' | 'ref_discount'
  cin: string
  cout: string
  ccr: string
  ccw: string
  discount: number | undefined // 折扣，百分比（85 = 85 折）
  note: string
}
interface ContactRow {
  name: string
  role: string
  phone: string
  email: string
}
const form = reactive({
  supplier_type: 'service_provider' as SupplierType,
  intro: '',
  lines: [] as LineRow[],
  terms: [] as POPaymentTerms[],
  tax: 60_000 as number | undefined,
  files: { business_license: [] as UploadedItem[], legal_id: [] as UploadedItem[], other: [] as UploadedItem[] } as Record<QualKind, UploadedItem[]>,
  contacts: [] as ContactRow[],
  primary: 0,
})
const errors = ref<string[]>([])
const saving = ref(false)

function fillForm(a: SupplierApp) {
  form.supplier_type = a.supplier_type ?? 'service_provider'
  form.intro = a.intro
  form.lines = a.lines.map((l) => ({
    listing_id: l.listing_id,
    rpm: l.rpm || undefined,
    tpm: l.tpm || undefined,
    daily: l.daily_m_tokens || undefined,
    price_mode: l.price_mode === 'ref_discount' ? 'ref_discount' : 'fixed',
    cin: l.cost_in_micros_per_m ? microsToInput(l.cost_in_micros_per_m) : '',
    cout: l.cost_out_micros_per_m ? microsToInput(l.cost_out_micros_per_m) : '',
    ccr: microsToInput(l.cost_cache_read_micros_per_m),
    ccw: microsToInput(l.cost_cache_write_micros_per_m),
    discount: l.discount_ppm ? l.discount_ppm / 10_000 : undefined,
    note: l.note,
  }))
  form.terms = [...a.payment_terms]
  form.tax = a.tax_rate_ppm ?? 60_000
  form.files = { business_license: [], legal_id: [], other: [] }
  for (const f of a.qual_files) form.files[f.kind]?.push({ key: f.key, name: f.name, preview_url: f.preview_url || null })
  form.contacts = a.contacts.map((c) => ({ name: c.name, role: c.role, phone: c.phone, email: c.email }))
  form.primary = Math.max(0, a.contacts.findIndex((c) => c.primary))
  if (!form.contacts.length) form.contacts.push({ name: '', role: '', phone: '', email: '' })
}

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const [h, ls] = await Promise.all([getSupplierHome({ silent: true }), listSupplierListings({ silent: true }).catch(() => ({ items: [] }))])
    home.value = h
    listings.value = ls.items ?? []
    if (h.current) fillForm(h.current)
  } catch (e) {
    loadError.value = errMsg(e, '加载失败')
  } finally {
    loading.value = false
  }
}
onMounted(load)

const listingOf = (id: string) => listings.value.find((l) => l.listing_id === id)
const listingOptions = computed(() =>
  listings.value.map((l) => ({
    value: l.listing_id,
    label: `${l.model_code} · ${l.asset_name}（${l.short_code}）${l.status === 'listed' ? '' : l.status === 'paused' ? ' · 已暂停' : ' · 审核中'}`,
  })),
)

function addLine() {
  if (form.lines.length >= 20) return Message.warning('最多 20 行')
  form.lines.push({ listing_id: '', rpm: undefined, tpm: undefined, daily: undefined, price_mode: 'fixed', cin: '', cout: '', ccr: '', ccw: '', discount: undefined, note: '' })
}
function addContact() {
  if (form.contacts.length >= 5) return Message.warning('最多 5 位联系人')
  form.contacts.push({ name: '', role: '', phone: '', email: '' })
}
function removeContact(i: number) {
  form.contacts.splice(i, 1)
  if (form.primary >= form.contacts.length) form.primary = 0
}

/** 表单 → 接口；strict 时按提交要求逐项校验（保存草稿只校验格式） */
function toBody(strict: boolean): AppForm | null {
  const errs: string[] = []
  const lines = form.lines.map((l, i) => {
    const n = i + 1
    const cin = l.cin ? unitYuanToMicros(l.cin) : 0
    const cout = l.cout ? unitYuanToMicros(l.cout) : 0
    const ccr = l.ccr ? unitYuanToMicros(l.ccr) : null
    const ccw = l.ccw ? unitYuanToMicros(l.ccw) : null
    if ([cin, cout].includes(null) || (l.ccr && ccr === null) || (l.ccw && ccw === null)) errs.push(`第 ${n} 行：价格最多 4 位小数`)
    if (strict) {
      const lst = listingOf(l.listing_id)
      if (!l.listing_id) errs.push(`第 ${n} 行：请选择挂牌`)
      if (!l.rpm || !l.tpm) errs.push(`第 ${n} 行：请填承诺的 RPM、TPM`)
      else if (lst && (l.rpm > lst.rpm_limit || l.tpm > lst.tpm_limit)) errs.push(`第 ${n} 行：承诺不能超过挂牌限速（RPM ${lst.rpm_limit}、TPM ${lst.tpm_limit}）`)
      if (l.price_mode === 'fixed' && (!cin || !cout)) errs.push(`第 ${n} 行：请填采购输入价、输出价`)
      if (l.price_mode === 'ref_discount' && !(l.discount && l.discount > 0 && l.discount <= 100)) errs.push(`第 ${n} 行：折扣取 0～100%`)
    }
    return {
      listing_id: l.listing_id,
      rpm: l.rpm ?? 0,
      tpm: l.tpm ?? 0,
      daily_m_tokens: l.daily ?? 0,
      price_mode: l.price_mode,
      cost_in_micros_per_m: l.price_mode === 'fixed' ? (cin ?? 0) : 0,
      cost_out_micros_per_m: l.price_mode === 'fixed' ? (cout ?? 0) : 0,
      cost_cache_read_micros_per_m: l.price_mode === 'fixed' ? ccr : null,
      cost_cache_write_micros_per_m: l.price_mode === 'fixed' ? ccw : null,
      discount_ppm: l.price_mode === 'ref_discount' && l.discount ? Math.round(l.discount * 10_000) : null,
      note: l.note.trim(),
    }
  })
  const files = (Object.keys(form.files) as QualKind[]).flatMap((k) => form.files[k].map((f) => ({ key: f.key, kind: k, name: f.name })))
  const contacts = form.contacts.map((c, i) => ({ ...c, name: c.name.trim(), role: c.role.trim(), phone: c.phone.trim(), email: c.email.trim(), primary: i === form.primary }))
  if (strict) {
    if (!lines.length) errs.push('至少填一行可供应资产')
    if (!form.terms.length) errs.push('至少选一种接受的付款方式')
    if (form.tax === undefined) errs.push('请选择开票税率')
    if (!form.files.business_license.length) errs.push('请上传营业执照')
    contacts.forEach((c, i) => {
      if (!c.name || !c.role) errs.push(`第 ${i + 1} 位联系人：姓名、角色必填`)
      if (!/^1[3-9]\d{9}$/.test(c.phone)) errs.push(`第 ${i + 1} 位联系人：手机号格式不对`)
      if (c.email && !/^[^@\s]+@[^@\s]+\.[^@\s]+$/.test(c.email)) errs.push(`第 ${i + 1} 位联系人：邮箱格式不对`)
    })
  }
  errors.value = errs
  if (errs.length) return null
  return { supplier_type: form.supplier_type, intro: form.intro.trim(), lines, payment_terms: form.terms, tax_rate_ppm: form.tax ?? null, qual_files: files, contacts }
}

async function startNew(prefill: boolean) {
  saving.value = true
  try {
    const a = await createSupplierApp(prefill ? { prefill: true } : {}, { silent: true })
    if (home.value) home.value.current = a
    fillForm(a)
    // 首次入驻：后端按企业实名（营业执照、经办人）和在售挂牌（限速、挂牌价）预填
    const filled = !prefill && (a.lines.length > 0 || a.qual_files.length > 0 || a.contacts.length > 0)
    Message.success(
      prefill ? '已按当前档案预填，修改后提交' : filled ? '已新建草稿：营业执照、联系人、可供应资产已按企业实名和在售挂牌预填，请核对后补全其余项' : '已新建草稿',
    )
    void load()
  } catch (e) {
    Message.error(errMsg(e))
  } finally {
    saving.value = false
  }
}
async function save(silent = false): Promise<boolean> {
  if (!cur.value) return false
  const body = toBody(false)
  if (!body) return false
  saving.value = true
  try {
    const a = await saveSupplierApp(cur.value.id, body, { silent: true })
    if (home.value) home.value.current = a
    if (!silent) Message.success('草稿已保存')
    return true
  } catch (e) {
    Message.error(errMsg(e))
    return false
  } finally {
    saving.value = false
  }
}
async function submit() {
  if (!cur.value || !toBody(true)) return
  if (!(await save(true))) return
  saving.value = true
  try {
    await submitSupplierApp(cur.value.id, { silent: true })
    Message.success('已提交，平台运营会在 3 个工作日内初审')
    await load()
  } catch (e) {
    Message.error(errMsg(e))
  } finally {
    saving.value = false
  }
}
function act(kind: 'withdraw' | 'discard') {
  const x = cur.value
  if (!x) return
  Modal.confirm({
    title: kind === 'withdraw' ? '撤回申请？' : '放弃这张申请？',
    content: kind === 'withdraw' ? '撤回后回到草稿，可以修改再提交。' : '放弃后这张申请结束，之后可以重新发起。',
    onBeforeOk: async () => {
      try {
        await (kind === 'withdraw' ? withdrawSupplierApp(x.id, { silent: true }) : discardSupplierApp(x.id, { silent: true }))
        Message.success(kind === 'withdraw' ? '已撤回到草稿' : '已放弃')
        await load()
        return true
      } catch (e) {
        Message.error(errMsg(e))
        return false
      }
    },
  })
}

const step = computed(() => (home.value?.profile && !pending.value ? 4 : appStep(cur.value?.status)))
// 最近一张申请被驳回、且之后没有新申请时，在页面上直接显示驳回理由（站内信之外，供应商在页面也能看到）
const rejected = computed(() => {
  const h = home.value?.history[0]
  return !cur.value && h?.status === 'rejected' ? h : null
})
const termsText = (xs: POPaymentTerms[]) => xs.map((x) => TERMS_TEXT[x]).join('、')
const priceText = (p: { in_micros_per_m: number; out_micros_per_m: number } | null | undefined) =>
  p ? `输入 ${microToUnitPrice(p.in_micros_per_m)} / 输出 ${microToUnitPrice(p.out_micros_per_m)} 元 / 百万 token` : '—'
</script>

<template>
  <div class="st-page">
    <PageHeader description="以协议价向平台供应模型容量。申请审核通过后，平台按报价发起采购单，签署后生效。">
      <template #extra>
        <a-button @click="router.push('/sell/purchase-orders')">平台采购单</a-button>
      </template>
    </PageHeader>

    <div v-if="loading && !home" class="st-card"><a-skeleton animation><a-skeleton-line :rows="6" /></a-skeleton></div>
    <a-alert v-else-if="loadError" type="error">{{ loadError }} <a-link @click="load">重试</a-link></a-alert>
    <a-result v-else-if="home && selfOp && !home.profile && !home.current" status="info" :title="SELF_OP_NA" :subtitle="SELF_OP_HINT.supplier" class="st-card" />
    <template v-else-if="home">
      <a-alert v-if="!home.eligible" type="warning">{{ home.reason }}</a-alert>

      <div class="st-card">
        <a-steps :current="step" small label-placement="vertical">
          <a-step description="资产、报价、资质">填写申请</a-step>
          <a-step description="核对资质、资产、报价">运营初审</a-step>
          <a-step description="核对付款方式、税率">财务复核</a-step>
          <a-step description="平台按报价发起采购单">成为平台供应商</a-step>
          <a-step description="在「平台采购单」签署">签署采购单</a-step>
        </a-steps>
        <div class="sp-note">
          每一步审核时限为 3 个工作日。{{ home.agreement_note }}，签署采购单时展示协议正文。
        </div>
      </div>

      <!-- 已入驻 -->
      <div v-if="home.profile" class="st-card">
        <div class="sp-head">
          <div class="st-section-title">你已是平台供应商</div>
          <a-tag color="green">档案第 {{ home.profile.version }} 版</a-tag>
          <span class="sp-muted">{{ formatTime(home.profile.approved_at) }} 通过</span>
          <a-button v-if="!cur" size="small" :loading="saving" :disabled="!home.eligible" @click="startNew(true)">申请变更资料</a-button>
        </div>
        <a-descriptions :column="{ xs: 1, md: 2 }" size="medium" :label-style="{ width: '110px' }">
          <a-descriptions-item label="企业">{{ home.profile.company_name || home.company_name || '以企业实名为准' }}</a-descriptions-item>
          <a-descriptions-item label="类型">{{ SUPPLIER_TYPE_TEXT[home.profile.supplier_type] }}</a-descriptions-item>
          <a-descriptions-item label="可供应模型">{{ home.profile.models.join('、') || '—' }}</a-descriptions-item>
          <a-descriptions-item label="付款方式">{{ termsText(home.profile.payment_terms) }}</a-descriptions-item>
          <a-descriptions-item label="开票税率">{{ home.profile.tax_rate_ppm / 10_000 }}%</a-descriptions-item>
          <a-descriptions-item label="进行中的采购单">{{ home.profile.open_purchase_orders }} 张</a-descriptions-item>
        </a-descriptions>
        <div class="sp-note">要改资产、容量、报价、付款方式、税率、资质或联系人，点「申请变更资料」，审核通过前档案不变；已签的采购单不受影响，价格要变就由平台重新发起采购单。</div>
      </div>

      <a-alert v-if="rejected" type="error">
        {{ APP_KIND[rejected.kind] }} {{ rejected.app_no }} 未通过<template v-if="rejected.reject_reason">：{{ rejected.reject_reason }}</template>。<template v-if="home.profile">档案保持不变，</template>可以修改后重新申请。
      </a-alert>

      <!-- 没有进行中的申请 -->
      <div v-if="!cur && !home.profile" class="st-card">
        <EmptyState :title="rejected ? '可以重新申请' : '还没有申请'" :description="rejected ? '按上面的驳回理由修改后，可以重新申请。' : '企业实名、已开通卖出能力的卖家可以申请成为平台供应商。'">
          <a-button type="primary" :loading="saving" :disabled="!home.eligible" @click="startNew(false)">申请成为平台供应商</a-button>
        </EmptyState>
      </div>

      <!-- 进行中的申请 -->
      <template v-if="cur">
        <a-alert v-if="cur.status === 'returned'" type="error">
          平台退回补充（第 {{ cur.return_count }} 次）：{{ cur.return_reason }}。请修改后重新提交。
        </a-alert>
        <a-alert v-else-if="pending" type="info">
          {{ APP_KIND[cur.kind] }} {{ cur.app_no }} {{ APP_STATUS[cur.status].label }}，{{ formatTime(cur.submitted_at) }} 提交<template v-if="cur.due_at">，目标 {{ formatTime(cur.due_at) }} 前处理完</template>。审核中不能修改，要改先撤回。
        </a-alert>

        <div class="st-card">
          <div class="sp-head">
            <div class="st-section-title">{{ APP_KIND[cur.kind] }} {{ cur.app_no }}</div>
            <a-tag :class="['st-tag', `st-tag--${APP_STATUS[cur.status].color}`]">{{ APP_STATUS[cur.status].label }}</a-tag>
            <span class="sp-grow" />
            <template v-if="editable">
              <a-button :loading="saving" @click="act('discard')">放弃</a-button>
              <a-button :loading="saving" @click="save()">保存草稿</a-button>
              <a-button type="primary" :loading="saving" :disabled="!home.eligible" @click="submit">提交申请</a-button>
            </template>
            <a-button v-else-if="pending" :loading="saving" @click="act('withdraw')">撤回</a-button>
          </div>
          <a-alert v-if="errors.length" type="error" class="sp-gap">
            <div v-for="e in errors" :key="e">{{ e }}</div>
          </a-alert>

          <a-form :model="form" layout="vertical" :disabled="!editable">
            <div class="sp-sec">1. 企业信息</div>
            <a-row :gutter="16">
              <a-col :xs="24" :md="12">
                <a-form-item label="企业名称（取企业实名，不用填）">
                  <a-input :model-value="cur.company_name || home.company_name || '以企业实名为准'" disabled />
                </a-form-item>
              </a-col>
              <a-col :xs="24" :md="12">
                <a-form-item label="供应商类型" required>
                  <a-radio-group v-model="form.supplier_type">
                    <a-radio value="vendor">原厂</a-radio>
                    <a-radio value="cloud">云厂商</a-radio>
                    <a-radio value="service_provider">服务商</a-radio>
                  </a-radio-group>
                </a-form-item>
              </a-col>
            </a-row>
            <a-form-item label="简介（选填）">
              <a-textarea v-model="form.intro" :max-length="1000" show-word-limit :auto-size="{ minRows: 2, maxRows: 5 }" placeholder="主营业务、货源、服务区域" />
            </a-form-item>

            <div class="sp-sec">2. 可供应资产（引用你自己的挂牌，已上架或审核中都可以；生成采购单时须已上架且验真通过）</div>
            <EmptyState v-if="!form.lines.length" title="还没有添加资产" description="每行一个你的挂牌（资产 × 模型）。">
              <a-button v-if="editable" @click="addLine">添加资产</a-button>
            </EmptyState>
            <div v-for="(l, i) in form.lines" :key="i" class="sp-line">
              <div class="sp-line__head">
                <b>第 {{ i + 1 }} 行</b>
                <span v-if="cur.lines[i]?.problem" class="sp-warn">{{ cur.lines[i].problem }}</span>
                <span class="sp-grow" />
                <a-button v-if="editable" type="text" status="danger" size="mini" @click="form.lines.splice(i, 1)">删除</a-button>
              </div>
              <a-row :gutter="12">
                <a-col :xs="24" :md="12">
                  <a-form-item label="挂牌" required>
                    <a-select v-model="l.listing_id" :options="listingOptions" allow-search placeholder="选你的挂牌" />
                  </a-form-item>
                </a-col>
                <a-col :xs="8" :md="4"><a-form-item label="承诺每分钟请求数（RPM）" required><a-input-number v-model="l.rpm" :min="1" :precision="0" /></a-form-item></a-col>
                <a-col :xs="8" :md="4"><a-form-item label="承诺每分钟 token 数（TPM）" required><a-input-number v-model="l.tpm" :min="1" :precision="0" /></a-form-item></a-col>
                <a-col :xs="8" :md="4"><a-form-item label="日量（百万 token）"><a-input-number v-model="l.daily" :min="0" :precision="0" placeholder="选填" /></a-form-item></a-col>
              </a-row>
              <div v-if="listingOf(l.listing_id)" class="sp-hint">
                挂牌限速 RPM {{ formatNumber(listingOf(l.listing_id)!.rpm_limit) }}、TPM {{ formatNumber(listingOf(l.listing_id)!.tpm_limit) }}（承诺不能超过）；
                开放挂牌价 {{ priceText(listingOf(l.listing_id)!.price) }}；官方参考价 {{ priceText(listingOf(l.listing_id)!.ref_price) }}
                <span v-if="listingOf(l.listing_id)!.live_po" class="sp-warn">· 已有生效中的平台采购单</span>
              </div>
              <a-form-item label="报价">
                <a-radio-group v-model="l.price_mode">
                  <a-radio value="fixed">固定采购价</a-radio>
                  <a-radio value="ref_discount">官方参考价折扣</a-radio>
                </a-radio-group>
              </a-form-item>
              <a-row v-if="l.price_mode === 'fixed'" :gutter="12">
                <a-col :xs="12" :md="6"><a-form-item label="输入（元 / 百万 token）" required><a-input v-model="l.cin" placeholder="如 1.5" /></a-form-item></a-col>
                <a-col :xs="12" :md="6"><a-form-item label="输出（元 / 百万 token）" required><a-input v-model="l.cout" placeholder="如 6" /></a-form-item></a-col>
                <a-col :xs="12" :md="6"><a-form-item label="缓存读取（选填）"><a-input v-model="l.ccr" placeholder="不填 = 输入价" /></a-form-item></a-col>
                <a-col :xs="12" :md="6"><a-form-item label="缓存写入（选填）"><a-input v-model="l.ccw" placeholder="不填 = 输入价" /></a-form-item></a-col>
              </a-row>
              <a-row v-else :gutter="12">
                <a-col :xs="24" :md="8">
                  <a-form-item label="折扣（%）" required>
                    <a-input-number v-model="l.discount" :min="0.01" :max="100" :precision="2" placeholder="85 = 85 折"><template #suffix>%</template></a-input-number>
                  </a-form-item>
                </a-col>
                <a-col :xs="24" :md="16">
                  <div class="sp-hint sp-hint--pad">
                    采购价 = 官方参考价 × 折扣，平台提交采购单审批时按当时参考价锁定。
                    <template v-if="cur.lines[i]?.cost_preview">按当前参考价约为 {{ priceText(cur.lines[i].cost_preview) }}。</template>
                  </div>
                </a-col>
              </a-row>
              <a-form-item label="说明（选填）"><a-input v-model="l.note" :max-length="500" placeholder="例如可用时段、地域" /></a-form-item>
            </div>
            <a-button v-if="editable && form.lines.length" class="sp-gap" @click="addLine">再添加一行</a-button>

            <div class="sp-sec">3. 付款与开票</div>
            <a-form-item label="接受的付款方式（可多选）" required>
              <a-checkbox-group v-model="form.terms" direction="vertical">
                <a-checkbox v-for="t in TERMS_OPTIONS" :key="t.value" :value="t.value">{{ t.label }}<span class="sp-muted"> · {{ t.hint }}</span></a-checkbox>
              </a-checkbox-group>
            </a-form-item>
            <a-form-item label="开票税率（增值税专用发票）" required>
              <a-select v-model="form.tax" :options="TAX_OPTIONS" style="max-width: 320px" />
              <template v-if="form.tax !== undefined && TAX_RATE_REVIEW.has(form.tax)" #extra>该税率需人工复核</template>
            </a-form-item>
            <div class="sp-hint">收款账户用你在「卖家资料」里已验证的对公账户，户名须与企业名称一致，不用另填。</div>

            <div class="sp-sec">4. 资质材料（PDF / JPG / PNG，单个 ≤ 10MB）</div>
            <a-form-item v-for="k in (['business_license', 'legal_id', 'other'] as QualKind[])" :key="k" :label="QUAL_KIND[k] + (k === 'business_license' ? '' : '（选填）')" :required="k === 'business_license'">
              <UploadField v-model="form.files[k]" purpose="supplier_qual" :max="k === 'other' ? 5 : k === 'legal_id' ? 2 : 3" :disabled="!editable" />
            </a-form-item>

            <div class="sp-sec">5. 联系人（1～5 位，选一位主联系人）</div>
            <div v-for="(c, i) in form.contacts" :key="i" class="sp-contact">
              <a-radio :model-value="form.primary === i" @change="form.primary = i">主联系人</a-radio>
              <a-input v-model="c.name" placeholder="姓名" :max-length="50" />
              <a-input v-model="c.role" placeholder="角色（如商务、技术）" :max-length="50" />
              <a-input v-model="c.phone" placeholder="手机号" :max-length="11" />
              <a-input v-model="c.email" placeholder="邮箱（选填）" :max-length="100" />
              <a-button v-if="editable && form.contacts.length > 1" type="text" status="danger" size="mini" @click="removeContact(i)">删除</a-button>
            </div>
            <a-button v-if="editable && form.contacts.length < 5" class="sp-gap" @click="addContact">添加联系人</a-button>
          </a-form>
        </div>

        <div v-if="cur.events.length" class="st-card">
          <div class="st-section-title">进度记录</div>
          <a-timeline>
            <a-timeline-item v-for="(e, i) in cur.events" :key="i" :label="formatTime(e.created_at)">
              {{ APP_ACTION[e.action] ?? e.action }}<span v-if="e.note" class="sp-muted">：{{ e.note }}</span>
            </a-timeline-item>
          </a-timeline>
        </div>
      </template>

      <div v-if="home.history.length" class="st-card">
        <div class="st-section-title">申请记录</div>
        <a-table :data="home.history" row-key="id" :pagination="false" size="small" :scroll="{ x: 960 }">
          <template #columns>
            <a-table-column title="编号" data-index="app_no" :width="200" />
            <a-table-column title="类型" :width="100"><template #cell="{ record }">{{ APP_KIND[record.kind as 'onboard'] }}</template></a-table-column>
            <a-table-column title="模型"><template #cell="{ record }">{{ record.models.join('、') || '—' }}</template></a-table-column>
            <a-table-column title="状态" :width="120">
              <template #cell="{ record }"><a-tag :class="['st-tag', `st-tag--${APP_STATUS[record.status as 'draft'].color}`]">{{ APP_STATUS[record.status as 'draft'].label }}</a-tag></template>
            </a-table-column>
            <a-table-column title="提交时间" :width="170"><template #cell="{ record }">{{ formatTime(record.submitted_at) }}</template></a-table-column>
            <a-table-column title="说明" :width="240">
              <template #cell="{ record }">
                <span v-if="record.reject_reason" class="sp-warn">驳回理由：{{ record.reject_reason }}</span>
                <span v-else-if="record.return_reason" class="sp-warn">退回原因：{{ record.return_reason }}</span>
                <span v-else class="sp-muted">—</span>
              </template>
            </a-table-column>
          </template>
        </a-table>
      </div>
    </template>
  </div>
</template>

<style scoped>
.sp-note { margin-top: 12px; font-size: 12px; color: var(--st-text-3); }
.sp-head { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; margin-bottom: 12px; }
.sp-head .st-section-title { margin: 0; }
.sp-grow { flex: 1; }
.sp-muted { color: var(--st-text-3); font-size: 12px; }
.sp-warn { color: rgb(var(--danger-6)); font-size: 12px; }
.sp-gap { margin: 8px 0; }
.sp-sec { margin: 20px 0 10px; font-weight: 600; font-size: 14px; color: var(--st-text-1); }
.sp-line { border: 1px solid var(--st-table-line); border-radius: 6px; padding: 12px 14px 0; margin-bottom: 12px; }
.sp-line__head { display: flex; align-items: center; gap: 8px; margin-bottom: 8px; }
.sp-hint { font-size: 12px; color: var(--st-text-3); margin: -4px 0 12px; line-height: 20px; }
.sp-hint--pad { margin-top: 30px; }
.sp-contact { display: grid; grid-template-columns: 100px 1fr 1fr 1fr 1fr auto; gap: 8px; align-items: center; margin-bottom: 8px; }
@media (max-width: 768px) { .sp-contact { grid-template-columns: 1fr 1fr; } }
</style>
