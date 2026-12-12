<script setup lang="ts">
/**
 * 系统设置 › 基本信息（/admin/settings?tab=basic；仅超管）。不再手写 JSON，四张表单：
 * - 运营主体 → operator_entity（统一社会信用代码即时校验，算法与提示同后端 kyc.ValidUSCC）；
 * - 对公收款账户 → offline_payee（户名默认带出运营主体全称）；
 * - 平台开票信息 → platform_invoice_info + invoice_buyer_name + invoice_buyer_tax_id，一次保存写齐；
 * - 备案与公示 → 渠道 site（PUT A/channels/site）。
 * 修改原因选填（不填按「更新基本信息」记审计）。运营主体属于复核类设置：单管理员模式下保存即生效，多人模式下生成待复核单，这里显示待复核状态。
 * 地址栏 ?section=operator|payee|invoice|filing 时滚动到对应表单（上线准备「去填写」直达）。
 */
import { computed, nextTick, onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import EmptyState from '@/components/EmptyState.vue'
import { getSettings, putSettings, type SystemSetting } from '@/api/admin/users'
import { getChannels, putChannel, type Channel } from '@/api/admin/channels'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import { usccProblem } from '@/utils/uscc'
import { supersedeNote } from '@/utils/settings-format'
import {
  emailProblem, filingFrom, filingValues, invoiceChanges, invoiceFrom, operatorFrom, operatorSyncChanges, operatorValue, overseasCode, payeeFrom, payeeValue,
  reasonOrDefault, sameEntityProblem, urlProblem, type FilingForm, type InvoiceForm, type OperatorForm, type PayeeForm,
} from '@/utils/basic-info'
import { toastErr } from '../admin2/helpers'
import { useUnsavedGuard } from '@/composables/unsaved'

const props = defineProps<{ focus?: string }>()
const emit = defineEmits<{ saved: [] }>()
const session = useAdminSessionStore()

const settings = ref<Record<string, SystemSetting>>({})
const site = ref<Channel | null>(null)
const loading = ref(false)
const error = ref(false)
const saving = ref('')

const op = reactive<OperatorForm>({ name: '', uscc: '', address: '', phone: '', email: '' })
const payee = reactive<PayeeForm>({ name: '', bank: '', account: '' })
const inv = reactive<InvoiceForm>({ name: '', tax_no: '', address_phone: '', bank_account: '' })
const filing = reactive<FilingForm>({ icp_no: '', psb_no: '', vats_no: '', license_url: '', complaint_contact: '', rules_url: '' })
const reasons = reactive({ operator: '', payee: '', invoice: '', filing: '' })
/** 任一表单改过未保存时，切换设置分区、离开页面先确认（每次从接口填好表单后记基准） */
const guard = useUnsavedGuard(() => [op, payee, inv, filing, reasons])

const val = (k: string) => settings.value[k]?.value
function fill() {
  Object.assign(op, operatorFrom(val('operator_entity')))
  Object.assign(payee, payeeFrom(val('offline_payee'), op.name))
  Object.assign(inv, invoiceFrom(val('platform_invoice_info'), val('invoice_buyer_name'), val('invoice_buyer_tax_id'), op))
  Object.assign(filing, filingFrom(site.value?.values))
  guard.markClean()
}

async function load() {
  loading.value = true
  error.value = false
  try {
    const [s, ch] = await Promise.all([getSettings(), getChannels()])
    settings.value = Object.fromEntries((s.items ?? []).map((x) => [x.key, x]))
    site.value = (ch.items ?? []).find((c) => c.code === 'site') ?? null
    fill()
    if (props.focus) {
      await nextTick()
      document.getElementById(`bi-${props.focus}`)?.scrollIntoView({ behavior: 'smooth', block: 'start' })
    }
  } catch {
    error.value = true
  } finally {
    loading.value = false
  }
}
onMounted(load)

/* ---------- 即时校验 ---------- */
const usccErr = computed(() => (op.uscc.trim() ? usccProblem(op.uscc.replace(/\s+/g, '')) ?? overseasCode(op.uscc) : null))
const opEmailErr = computed(() => emailProblem(op.email))
const payeeNameErr = computed(() => sameEntityProblem('户名', payee.name, op.name))
const invNameErr = computed(() => sameEntityProblem('名称', inv.name, op.name))
const invTaxErr = computed(() => {
  const t = inv.tax_no.replace(/\s+/g, '').toUpperCase()
  if (!t) return null
  const u = op.uscc.replace(/\s+/g, '').toUpperCase()
  return u && t !== u ? '纳税人识别号须与运营主体统一社会信用代码一致' : null
})
const licenseErr = computed(() => urlProblem(filing.license_url))
const rulesErr = computed(() => urlProblem(filing.rules_url, true))

const pendingOf = (k: string) => settings.value[k]?.pending_change ?? null
const INV_KEYS = ['platform_invoice_info', 'invoice_buyer_name', 'invoice_buyer_tax_id']
const opPending = computed(() => pendingOf('operator_entity'))
const invPending = computed(() => INV_KEYS.map(pendingOf).find(Boolean) ?? null)
const payeePending = computed(() => pendingOf('offline_payee'))
/** 单管理员模式的提示：点明哪一项有未处理的修改（后端只取代本次取值有变化的项） */
const supersedeOf = (keys: string[]) => supersedeNote(keys.filter((k) => !!pendingOf(k)))
/** 多人模式下有待复核的修改时不能再次保存；单管理员模式下可以保存，本次修改取代未处理的修改（后端记为被取代） */
const locked = (p: unknown) => !!p && !session.singleAdmin
const updatedText = (k: string) => {
  const s = settings.value[k]
  return s?.updated_by ? `最近修改 ${formatTime(s.updated_at)}` : ''
}

/* ---------- 保存 ---------- */
async function saveSettings(section: 'operator' | 'payee' | 'invoice', changes: { key: string; value: unknown }[]) {
  saving.value = section
  try {
    const r = await putSettings({ changes, reason: reasonOrDefault(reasons[section]) }, { silent: true })
    settings.value = Object.fromEntries((r.items ?? []).map((x) => [x.key, x]))
    reasons[section] = ''
    fill()
    Message.success(r.pending_changes?.length ? '已提交，复核通过后生效' : '已保存并生效')
    emit('saved')
  } catch (e) {
    toastErr(e)
  } finally {
    saving.value = ''
  }
}
function saveOperator() {
  if (!op.name.trim()) return Message.warning('请填写运营主体全称')
  if (usccErr.value || opEmailErr.value) return Message.warning(usccErr.value || opEmailErr.value || '')
  // 已填的开票信息、收款户名随运营主体同步（同一次保存，后端逐项核对一致）
  const sync = operatorSyncChanges(op, {
    invoice: val('platform_invoice_info'), buyerName: val('invoice_buyer_name'), buyerTax: val('invoice_buyer_tax_id'), payee: val('offline_payee'),
  })
  void saveSettings('operator', [{ key: 'operator_entity', value: operatorValue(op) }, ...sync])
}
function savePayee() {
  if (payeeNameErr.value) return Message.warning(payeeNameErr.value)
  if (!payee.bank.trim() || !payee.account.trim()) return Message.warning('请填写开户行与账号')
  void saveSettings('payee', [{ key: 'offline_payee', value: payeeValue(payee) }])
}
function saveInvoice() {
  if (invNameErr.value || invTaxErr.value) return Message.warning(invNameErr.value || invTaxErr.value || '')
  void saveSettings('invoice', invoiceChanges(inv))
}
async function saveFiling() {
  if (licenseErr.value || rulesErr.value) return Message.warning(licenseErr.value || rulesErr.value || '')
  saving.value = 'filing'
  try {
    site.value = await putChannel('site', { values: filingValues(filing), reason: reasonOrDefault(reasons.filing) }, { silent: true })
    reasons.filing = ''
    fill()
    Message.success('已保存，刷新页面后页脚即显示')
    emit('saved')
  } catch (e) {
    toastErr(e)
  } finally {
    saving.value = ''
  }
}
const reviewNote = computed(() =>
  session.singleAdmin ? '' : '保存后需复核方可生效。',
)
</script>

<template>
  <div>
    <div v-if="loading && !site" class="bi-loading"><a-spin /></div>
    <EmptyState v-else-if="error" title="加载失败"><a-button @click="load">重试</a-button></EmptyState>
    <template v-else>
      <!-- 运营主体 -->
      <a-card id="bi-operator" class="bi-card" :class="{ 'is-focus': focus === 'operator' }" title="运营主体">
        <template #extra><span class="bi-sub">{{ updatedText('operator_entity') }}</span></template>
        <div class="bi-hint">签约、收款、开票的主体，显示在协议正文、页脚与发票上，须为境内登记主体。{{ reviewNote }}</div>
        <a-alert v-if="opPending" type="warning" class="bi-alert">{{ session.singleAdmin ? supersedeOf(['operator_entity']) : `有一项修改待复核（${formatTime(opPending.requested_at)} 提交）：复核通过后生效，期间不能再次修改。` }}</a-alert>
        <a-form :model="op" layout="vertical">
          <div class="bi-grid">
            <a-form-item label="全称" required><a-input v-model="op.name" :max-length="100" allow-clear /></a-form-item>
            <a-form-item label="统一社会信用代码" :validate-status="usccErr ? 'error' : undefined" :help="usccErr || '18 位，保存前按国家标准核对校验位'">
              <a-input v-model="op.uscc" :max-length="20" allow-clear class="st-num" />
            </a-form-item>
            <a-form-item label="住所" class="bi-wide"><a-input v-model="op.address" :max-length="200" allow-clear /></a-form-item>
            <a-form-item label="联系电话"><a-input v-model="op.phone" :max-length="40" allow-clear /><template #extra>同时作为投诉电话公示</template></a-form-item>
            <a-form-item label="电子邮箱" :validate-status="opEmailErr ? 'error' : undefined" :help="opEmailErr || undefined"><a-input v-model="op.email" allow-clear /></a-form-item>
          </div>
        </a-form>
        <div class="bi-actions">
          <a-input v-model="reasons.operator" placeholder="修改原因（选填）" :max-length="500" class="bi-reason" />
          <a-button type="primary" :loading="saving === 'operator'" :disabled="locked(opPending)" @click="saveOperator">保存</a-button>
        </div>
      </a-card>

      <!-- 对公收款账户 -->
      <a-card id="bi-payee" class="bi-card" :class="{ 'is-focus': focus === 'payee' }" title="对公收款账户">
        <template #extra><span class="bi-sub">{{ updatedText('offline_payee') }}</span></template>
        <div class="bi-hint">买家对公转账时显示的收款账户，户名须与运营主体全称一致。</div>
        <a-alert v-if="payeePending" type="warning" class="bi-alert">{{ session.singleAdmin ? supersedeOf(['offline_payee']) : '有一项修改待复核，复核通过后生效。' }}</a-alert>
        <a-form :model="payee" layout="vertical">
          <div class="bi-grid">
            <a-form-item label="户名" :validate-status="payeeNameErr ? 'error' : undefined" :help="payeeNameErr || '默认为运营主体全称'">
              <a-input v-model="payee.name" allow-clear />
            </a-form-item>
            <a-form-item label="开户行"><a-input v-model="payee.bank" allow-clear placeholder="如 中国工商银行南京分行营业部" /></a-form-item>
            <a-form-item label="账号"><a-input v-model="payee.account" allow-clear class="st-num" /></a-form-item>
          </div>
        </a-form>
        <div class="bi-actions">
          <a-input v-model="reasons.payee" placeholder="修改原因（选填）" :max-length="500" class="bi-reason" />
          <a-button type="primary" :loading="saving === 'payee'" :disabled="locked(payeePending)" @click="savePayee">保存</a-button>
        </div>
      </a-card>

      <!-- 平台开票信息 -->
      <a-card id="bi-invoice" class="bi-card" :class="{ 'is-focus': focus === 'invoice' }" title="平台开票信息">
        <template #extra><span class="bi-sub">{{ updatedText('platform_invoice_info') }}</span></template>
        <div class="bi-hint">卖家结算开票与采购发票查验使用的购买方信息，名称、税号须与运营主体一致。</div>
        <a-alert v-if="invPending" type="warning" class="bi-alert">{{ session.singleAdmin ? supersedeOf(INV_KEYS) : '有一项修改待复核，复核通过后生效。' }}</a-alert>
        <a-form :model="inv" layout="vertical">
          <div class="bi-grid">
            <a-form-item label="名称" :validate-status="invNameErr ? 'error' : undefined" :help="invNameErr || undefined"><a-input v-model="inv.name" allow-clear /></a-form-item>
            <a-form-item label="纳税人识别号" :validate-status="invTaxErr ? 'error' : undefined" :help="invTaxErr || undefined">
              <a-input v-model="inv.tax_no" allow-clear class="st-num" />
            </a-form-item>
            <a-form-item label="地址、电话" class="bi-wide"><a-input v-model="inv.address_phone" allow-clear /></a-form-item>
            <a-form-item label="开户行及账号" class="bi-wide"><a-input v-model="inv.bank_account" allow-clear /></a-form-item>
          </div>
        </a-form>
        <div class="bi-actions">
          <a-input v-model="reasons.invoice" placeholder="修改原因（选填）" :max-length="500" class="bi-reason" />
          <a-button type="primary" :loading="saving === 'invoice'" :disabled="locked(invPending)" @click="saveInvoice">保存</a-button>
        </div>
      </a-card>

      <!-- 备案与公示 -->
      <a-card id="bi-filing" class="bi-card" :class="{ 'is-focus': focus === 'filing' }" title="备案与公示">
        <template #extra><span v-if="site?.updated_at" class="bi-sub">最近修改 {{ formatTime(site.updated_at) }}</span></template>
        <div class="bi-hint">显示在登录页与公开页页脚，保存后刷新生效。</div>
        <a-form :model="filing" layout="vertical">
          <div class="bi-grid">
            <a-form-item label="ICP 备案号"><a-input v-model="filing.icp_no" allow-clear placeholder="如 苏ICP备2026000000号-1" /></a-form-item>
            <a-form-item label="公安联网备案号"><a-input v-model="filing.psb_no" allow-clear placeholder="如 苏公网安备32000000000000号" /><template #extra>网站开通之日起 30 日内办理</template></a-form-item>
            <a-form-item label="增值电信业务经营许可证号"><a-input v-model="filing.vats_no" allow-clear placeholder="如 苏B2-20260000" /></a-form-item>
            <a-form-item label="营业执照亮照链接" :validate-status="licenseErr ? 'error' : undefined" :help="licenseErr || undefined"><a-input v-model="filing.license_url" allow-clear placeholder="https://" /></a-form-item>
            <a-form-item label="投诉联系方式"><a-input v-model="filing.complaint_contact" allow-clear /><template #extra>运营主体的电话、邮箱均未填写时使用</template></a-form-item>
            <a-form-item label="规则中心链接" :validate-status="rulesErr ? 'error' : undefined" :help="rulesErr || undefined"><a-input v-model="filing.rules_url" allow-clear placeholder="如 /rules" /></a-form-item>
          </div>
        </a-form>
        <div class="bi-actions">
          <a-input v-model="reasons.filing" placeholder="修改原因（选填）" :max-length="500" class="bi-reason" />
          <a-button type="primary" :loading="saving === 'filing'" @click="saveFiling">保存</a-button>
        </div>
      </a-card>
    </template>
  </div>
</template>

<style scoped>
.bi-loading { padding: 40px; text-align: center; }
.bi-card { margin-bottom: 16px; scroll-margin-top: 72px; }
.bi-card.is-focus { border-color: var(--st-primary); }
.bi-hint { font-size: 13px; color: var(--st-text-2); margin-bottom: 12px; }
.bi-alert { margin-bottom: 12px; }
.bi-grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(280px, 1fr)); column-gap: 16px; }
.bi-wide { grid-column: 1 / -1; }
.bi-actions { display: flex; justify-content: flex-end; gap: 8px; flex-wrap: wrap; }
.bi-reason { width: 280px; max-width: 100%; }
.bi-sub { font-size: 12px; color: var(--st-text-3); }
</style>
