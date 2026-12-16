<script setup lang="ts">
/**
 * 卖家资料（/sell/profile）：原账号页的「开通卖出」「收款账户」移到这里。
 * 页签（?tab=status / store / payout / invoice）：
 * - 我的店铺：已开通的卖家可设置公开店铺推荐的挂牌，冻结时只读。
 * - 开通状态与协议：复用 Account/KycTab（mode="seller"）——实名状态、开通卖出两步（实名、签《卖家服务协议》）、服务费率；
 *   ?action=sign-seller-agreement 打开签署框（旧链接 /account?action=sign-seller-agreement 由路由重定向过来）。
 * - 收款账户：复用 Account/PayoutTab（GET/POST /sell/payout-accounts…）。
 * - 卖家开票信息：企业卖家向平台开票用。开票要求 + 平台开票信息（GET /sell/platform-invoice-info，名称、税号、地址电话、开户行及账号，
 *   可逐项复制或一键复制全部；运营未在系统设置里填写时接口返回 null，提示联系平台财务）。
 * 未开通卖出也能进本页（守卫不拦），用于完成开通。
 * 平台自营：不显示「收款账户」页签与「去结算申请」；旧地址 ?tab=payout 照常打开，说明「自营身份不适用」。
 */
import { computed, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import StatusTag from '@/components/StatusTag.vue'
import CopyText from '@/components/CopyText.vue'
import { getEligibility } from '@/api/console/sell-onboarding'
import { getPlatformInvoiceInfo, type PlatformInvoiceInfo } from '@/api/console/sell-statements'
import { useSessionStore } from '@/stores/session'
import { copyToClipboard } from '@/utils/clipboard'
import KycTab from './Account/KycTab.vue'
import PayoutTab from './Account/PayoutTab.vue'
import SellerStore from './SellerStore.vue'
import { isSelfOperated, SELF_OP_HINT, SELF_OP_NA } from '@/utils/self-operated'

const TABS = [
  { key: 'status', title: '开通状态与协议' },
  { key: 'store', title: '我的店铺' },
  { key: 'payout', title: '收款账户' },
  { key: 'invoice', title: '卖家开票信息' },
] as const
type TabKey = (typeof TABS)[number]['key']

const route = useRoute()
const router = useRouter()
const session = useSessionStore()

const tab = computed<TabKey>(() => {
  if (route.query.tab === 'store' && !session.sellAccess) return 'status'
  return TABS.find((t) => t.key === route.query.tab)?.key ?? 'status'
})
const tabTitle = computed(() => TABS.find((t) => t.key === tab.value)?.title ?? '')
/** 平台自营：收款账户页签不显示（当前就在该页签时仍显示，免得高亮落空） */
const selfOp = computed(() => isSelfOperated(session.account))
const shownTabs = computed(() => TABS.filter(t => (t.key !== 'store' || session.sellAccess) &&
  !(selfOp.value && t.key === 'payout' && tab.value !== 'payout')))

function goTab(k: string | number) {
  // PayoutTab 的「去实名」发的是 'kyc'：本页对应「开通状态与协议」
  const key = k === 'kyc' ? 'status' : String(k)
  if (key === tab.value) return
  const { action: _a, ...rest } = route.query
  void _a
  router.replace({ query: { ...rest, tab: key === 'status' ? undefined : key } })
}

/* ---------------- 平台开票信息 ---------------- */

const INVOICE_FIELDS: { key: keyof PlatformInvoiceInfo; label: string }[] = [
  { key: 'name', label: '名称（抬头）' },
  { key: 'tax_no', label: '纳税人识别号' },
  { key: 'address_phone', label: '地址、电话' },
  { key: 'bank_account', label: '开户行及账号' },
]
const invoiceInfo = ref<PlatformInvoiceInfo | null>(null)
const invoiceLoading = ref(false)
const invoiceError = ref('')
let invoiceLoaded = false
const personalInvoice = computed(() => session.kycLevel === 1 && !selfOp.value)
const personalSettlement = ref<boolean>()

async function loadInvoiceInfo() {
  invoiceLoading.value = true
  try {
    invoiceInfo.value = (await getPlatformInvoiceInfo({ silent: true })).info
    invoiceError.value = ''
    invoiceLoaded = true
  } catch {
    invoiceError.value = '平台开票信息读取失败'
  } finally {
    invoiceLoading.value = false
  }
}
watch([tab, personalInvoice], async ([current, personal], _, onCleanup) => {
  if (current !== 'invoice') return
  if (!personal) {
    if (!invoiceLoaded) await loadInvoiceInfo()
    return
  }

  // 开放状态与结算页共用同一接口，读取失败时不推断平台是否已开放。
  let active = true
  onCleanup(() => { active = false })
  personalSettlement.value = undefined
  const eligibility = await getEligibility({ silent: true }).catch(() => null)
  if (active) personalSettlement.value = eligibility?.individual_settlement_enabled
}, { immediate: true })

async function copyAllInvoice() {
  const v = invoiceInfo.value
  if (!v) return
  const text = INVOICE_FIELDS.map((f) => `${f.label}：${v[f.key]}`).join('\n')
  if (await copyToClipboard(text)) Message.success('已复制平台开票信息')
  else Message.error('复制失败，请手动选择复制')
}

/** 实名提交、签署协议后刷新会话（顶栏实名标记、卖家中心菜单置灰与守卫） */
function onChanged() {
  void session.refreshAccount()
}
</script>

<template>
  <div class="st-page">
    <PageHeader :breadcrumb="['卖家中心', '卖家资料', tabTitle]" :description="tab === 'store' ? '' : '卖出能力与《卖家服务协议》、结算用的收款账户、向平台开票的要求。'">
      <template #title-extra>
        <StatusTag
          v-if="session.account"
          kind="sellAbility"
          :value="session.account.sell_status ?? (session.account.can_sell ? 'approved' : 'none')"
        />
      </template>
    </PageHeader>

    <a-tabs :active-key="tab" class="sp-tabs" @change="goTab">
      <a-tab-pane v-for="t in shownTabs" :key="t.key" :title="t.title" />
    </a-tabs>

    <KycTab v-if="tab === 'status'" mode="seller" @changed="onChanged" />
    <SellerStore v-else-if="tab === 'store'" />
    <a-result v-else-if="tab === 'payout' && selfOp" status="info" :title="SELF_OP_NA" :subtitle="SELF_OP_HINT.payout" class="st-card" />
    <PayoutTab v-else-if="tab === 'payout'" @go-tab="goTab" />
    <div v-else-if="personalInvoice" class="st-card sp-invoice">
      <div class="st-section-title">个人卖家无需开票</div>
      <p v-if="personalSettlement === true" class="sp-line">已开放个人结算，申请时使用个人收款确认作为凭证。</p>
      <p v-else-if="personalSettlement === false" class="sp-line">平台暂未开放个人结算。</p>
      <p v-else class="sp-line">可在「收入与结算」查看个人结算是否开放。</p>
      <a-button v-if="session.sellAccess" @click="router.push('/sell/statements')">查看收入与结算</a-button>
    </div>
    <div v-else class="st-card sp-invoice">
      <div class="st-section-title">向平台开票</div>
      <p class="sp-line">
        企业卖家对已锁定的对账单发起结算申请后，按结算金额向平台开具发票，并在「收入与结算 › 结算申请」里上传。
      </p>
      <a-descriptions :column="1" bordered size="medium" :label-style="{ width: '150px', color: 'var(--st-text-3)' }">
        <a-descriptions-item label="开票主体">与实名主体一致（企业实名的企业名称）</a-descriptions-item>
        <a-descriptions-item label="发票金额">等于结算申请金额</a-descriptions-item>
        <a-descriptions-item label="发票文件">PDF、JPG 或 PNG，单个不超过 10MB；同时填写发票号码和开票日期</a-descriptions-item>
      </a-descriptions>

      <div class="sp-section-row">
        <div class="st-section-title">平台开票信息</div>
        <a-button v-if="invoiceInfo" size="small" @click="copyAllInvoice"><template #icon><icon-copy /></template>复制全部</a-button>
      </div>
      <p class="sp-line">开票时「购买方」按下面填写（以平台财务最新通知为准）。</p>
      <a-spin :loading="invoiceLoading" class="sp-block">
        <a-alert v-if="invoiceError" type="error">{{ invoiceError }} <a-link @click="loadInvoiceInfo">重试</a-link></a-alert>
        <a-descriptions
          v-else-if="invoiceInfo"
          :column="1"
          bordered
          size="medium"
          :label-style="{ width: '150px', color: 'var(--st-text-3)' }"
        >
          <a-descriptions-item v-for="f in INVOICE_FIELDS" :key="f.key" :label="f.label">
            <CopyText :text="invoiceInfo[f.key]" :mono="false" :success-text="`已复制${f.label}`" />
          </a-descriptions-item>
        </a-descriptions>
        <a-alert v-else-if="!invoiceLoading" type="warning">平台开票信息暂未在线提供，发起结算申请前请联系平台财务获取名称、税号、地址电话和开户行账号。</a-alert>
      </a-spin>
      <div class="sp-actions">
        <a-button v-if="session.kycLevel === 2 && session.sellAccess && !selfOp" type="primary" @click="router.push({ path: '/sell/statements', query: { tab: 'requests' } })">
          去结算申请
        </a-button>
        <span class="sp-muted">买入用的开票资料在「钱包 › 账单与发票」维护。</span>
      </div>
    </div>
  </div>
</template>

<style scoped>
.sp-tabs { margin: 8px 0 16px; }
.sp-tabs :deep(.arco-tabs-content) { display: none; }
.sp-invoice { padding: 18px 20px; }
.sp-line { margin: 0 0 14px; font-size: 13px; color: var(--st-text-2); }
.sp-muted { font-size: 12px; color: var(--st-text-3); }
.sp-section-row { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-top: 20px; }
.sp-section-row .st-section-title { margin: 0; }
.sp-block { display: block; }
.sp-actions { display: flex; align-items: center; gap: 12px; margin-top: 16px; }
</style>
