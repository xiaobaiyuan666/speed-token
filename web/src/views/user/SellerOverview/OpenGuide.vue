<script setup lang="ts">
/**
 * 开通引导（/ 0.7「首次上架（未开通卖出）」）：未开通卖出的用户进 /sell 看到这一页。
 * 内容：卖家能得到什么（流量、统一结算、平台验真背书）→ 两种上架方式（单个接口 / 导入上游平台，只作说明）→ 三步上架 → 费率与结算周期（读 GET /sell/eligibility 的真实参数）
 * → 页首两步向导（原来是一个「开通卖出」主按钮，各情形处理不变）：
 *   - 未实名（含已驳回、已失效）：选实名类型后打开实名抽屉（复用账号页的 KycFormDrawer），默认勾选「同时签署《卖家服务协议》」；
 *   - 已实名或审核中、未签当前协议：只弹签署框（复用登录页的 AgreementModal，POST /sell/agreements/sign）；
 *   - 待补充资料：原地打开补充弹窗（显示上次提交的资料、平台说明并标出要补的项）；被驳回：原地打开实名抽屉，按上次资料预填、标出要重填的项；
 *   - 已签协议、实名审核中：按钮置灰「实名审核中」，可先去填上架草稿（存本浏览器，开通后自动回填）。
 * 开通后由卖家概览显示接入方式选择。
 */
import { computed, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import { IconCheckCircleFill } from '@arco-design/web-vue/es/icon'
import { getCurrentAgreements, type AgreementVersion } from '@/api/auth'
import type { KycKind, KycRecord } from '@/api/console/account'
import { signSellerAgreement, type SellEligibility } from '@/api/console/sell-onboarding'
import PageHeader from '@/components/PageHeader.vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import EntryChooser from '../SellEntry/EntryChooser.vue'
import { useMarketTrial } from '../SellEntry/useMarketTrial'
import { formatPpm } from '@/utils/format'
import { AGREEMENT_SUMMARY_VERSION } from '@/utils/legal'
import AgreementModal from '@/views/public/Login/AgreementModal.vue'
import { errMsg, errNext } from '@/views/public/Login/helpers'
import KycFormDrawer from '../Account/KycFormDrawer.vue'
import SupplementModal from '../Account/SupplementModal.vue'
import { getKyc } from '@/api/console/account'
import { useKycEta } from '@/composables/kyc-eta'
import { openContact } from '@/composables/contact'

const props = defineProps<{ elig: SellEligibility | null; loading: boolean }>()
/** 实名提交、签署协议后通知父页面重读 eligibility 与会话 */
const emit = defineEmits<{ changed: [] }>()
const router = useRouter()
const route = useRoute()
const trial = useMarketTrial()
const pendingModel = computed(() => route.query.entry === 'single' && typeof route.query.model === 'string' ? route.query.model : undefined)

const kycSt = computed(() => String(props.elig?.kyc_status ?? 'none').toLowerCase())
const kycOk = computed(() => kycSt.value === 'approved')
const signed = computed(() => !!(props.elig?.current_agreement_signed ?? props.elig?.agreement_signed))
const needKycForm = computed(() => ['none', 'rejected', 'expired'].includes(kycSt.value))

/*
 * 页首改成两步向导，每一步自己的状态和按钮；大段说明收进下方折叠面板。
 * 第 1 步实名：没提交 / 驳回 / 待补充 / 审核中 / 已通过；第 2 步签协议：已签 / 可签 / 实名时一并签。
 */
const kycStep = computed<{ label: string; disabled: boolean; run?: () => void } | null>(() => {
  if (!props.elig || kycOk.value) return null
  if (kycSt.value === 'rejected') return { label: '修改后重新提交', disabled: false, run: () => void startRedo() }
  if (needKycForm.value) return { label: '开始实名', disabled: false, run: () => (typeVisible.value = true) }
  if (kycSt.value === 'need_more') return { label: '补充资料', disabled: false, run: () => void startSupplement() }
  return { label: '审核中', disabled: true }
})
const signStep = computed<{ label: string; disabled: boolean; tip?: string; run?: () => void } | null>(() => {
  if (!props.elig || signed.value) return null
  if (needKycForm.value) return { label: '实名时一并签署', disabled: true, tip: '提交实名资料时勾选「同时签署《卖家服务协议》」即可，不用单独签' }
  if (props.elig.can_sign_agreement && props.elig.agreement_id) return { label: '签署协议', disabled: false, run: () => (signVisible.value = true) }
  return { label: '暂不可签', disabled: true, tip: '当前没有生效的《卖家服务协议》，请联系平台运营' }
})
/** 两步都完成、等系统开通（极少出现） */
const bothDone = computed(() => kycOk.value && signed.value)
const moreOpen = ref<string[]>([])

/* ---------------- 卖家协议 ---------------- */

const sellerAgr = ref<AgreementVersion | null>(null)
onMounted(async () => {
  try {
    sellerAgr.value = (await getCurrentAgreements({ silent: true }))?.find((a) => a.kind === 'seller') ?? null
  } catch {
    sellerAgr.value = null
  }
})
const agreementForModal = computed<AgreementVersion | null>(
  () =>
    sellerAgr.value ??
    (props.elig?.agreement_id
      ? { id: props.elig.agreement_id, kind: 'seller', version: props.elig.agreement_version ?? '', effective_from: '', content_url: '' }
      : null),
)
const signVisible = ref(false)
const viewVisible = ref(false)
const signing = ref(false)

async function doSign() {
  const id = props.elig?.agreement_id
  if (!id) return
  signing.value = true
  try {
    const e = await signSellerAgreement({ agreement_id: id, summary_version: AGREEMENT_SUMMARY_VERSION }, { silent: true })
    if (e.can_sell) {
      Message.success('卖出能力已开通')
      emit('changed')
    } else {
      Message.success('已签署《卖家服务协议》，实名审核通过后自动开通卖出')
      emit('changed')
    }
  } catch (err) {
    Message.error(errMsg(err, '签署失败，请稍后再试'))
    if (errNext(err) === 'kyc') emit('changed')
  } finally {
    signing.value = false
  }
}

/* ---------------- 实名 ---------------- */

const { individualEta } = useKycEta()
const typeVisible = ref(false)
const formVisible = ref(false)
const formKind = ref<KycKind>('individual')
const sellerAgreementForForm = computed(() =>
  !signed.value && props.elig?.agreement_id ? { id: props.elig.agreement_id, version: props.elig.agreement_version ?? '' } : null,
)
function startKyc(kind: KycKind) {
  formKind.value = kind
  prefill.value = null
  typeVisible.value = false
  formVisible.value = true
}
/* 补充资料、驳回后重交都在本页原地处理，不跳到账号页 */
const latest = ref<KycRecord | null>(null)
const supVisible = ref(false)
const prefill = ref<KycRecord | null>(null)
async function loadLatest(): Promise<KycRecord | null> {
  try {
    latest.value = (await getKyc({ silent: true })).latest
  } catch {
    latest.value = null
  }
  return latest.value
}
async function startSupplement() {
  if (!(await loadLatest())) {
    void router.push({ path: '/account', query: { tab: 'kyc', redirect: route.fullPath } })
    return
  }
  supVisible.value = true
}
async function startRedo() {
  const rec = await loadLatest()
  prefill.value = rec
  formKind.value = rec?.kind ?? 'individual'
  formVisible.value = true
}
function onSupplemented() {
  Message.success('已提交补充资料，审核结果会通过站内信通知你')
  emit('changed')
}
const pending = computed(() => kycSt.value === 'pending' || kycSt.value === 'need_more')

function onSubmitted(rec: KycRecord) {
  const st = String(rec.status).toLowerCase()
  Message.success(st === 'approved' ? '实名认证已通过' : '实名资料已提交，审核通过后自动开通卖出，结果会通过站内信通知你')
  emit('changed')
}

/* ---------------- 费率与结算参数（GET /sell/eligibility） ---------------- */

const feeText = computed(() => {
  const e = props.elig
  if (!e || e.service_fee_ppm === null || e.service_fee_ppm === undefined) return '以平台公布为准'
  return formatPpm(e.service_fee_ppm)
})
const holdDays = computed(() => props.elig?.hold_days ?? null)
const statementDay = computed(() => props.elig?.statement_day ?? null)
const personalSettlement = computed(() => props.elig?.individual_settlement_enabled
  ? '可转入余额，也可按对账单申请银行结算'
  : '收入可转入平台余额消费，暂不支持银行结算')
</script>

<template>
  <div class="st-page og">
    <PageHeader title="开通卖出" :breadcrumb="['卖家中心', '开通引导']" description="完成实名认证并签署《卖家服务协议》后即可上架。" />

    <a-spin :loading="loading && !elig" class="og__spin">
      <!-- 开通卡片：两步向导 -->
      <div class="st-card og-hero">
        <h2 class="og-hero__title">两步开通卖出</h2>
        <ol class="og-wiz">
          <li class="og-wiz__step" :class="{ 'is-done': kycOk }">
            <span class="og-wiz__no"><IconCheckCircleFill v-if="kycOk" /><template v-else>1</template></span>
            <div class="og-wiz__body">
              <div class="og-wiz__title">实名认证 <StatusTag kind="kyc" :value="elig?.kyc_status ?? 'none'" :kyc-type="elig?.kyc_type" /></div>
              <div class="og-muted">个人实名{{ individualEta }}；企业实名人工审核约 1 个工作日</div>
            </div>
            <a-button v-if="kycStep" :type="kycStep.disabled ? 'secondary' : 'primary'" :disabled="kycStep.disabled" @click="kycStep.run?.()">{{ kycStep.label }}</a-button>
          </li>
          <li class="og-wiz__step" :class="{ 'is-done': signed }">
            <span class="og-wiz__no"><IconCheckCircleFill v-if="signed" /><template v-else>2</template></span>
            <div class="og-wiz__body">
              <div class="og-wiz__title">签署<a class="og-link" @click="viewVisible = true">《卖家服务协议》</a></div>
              <div class="og-muted">{{ signed ? `已签署${elig?.agreement_signed_version ? `（${elig.agreement_signed_version}）` : ''}` : '未签署' }}</div>
            </div>
            <a-tooltip v-if="signStep" :content="signStep.tip" :disabled="!signStep.tip">
              <span><a-button :type="signStep.disabled ? 'secondary' : 'primary'" :disabled="signStep.disabled" :loading="signing" @click="signStep.run?.()">{{ signStep.label }}</a-button></span>
            </a-tooltip>
          </li>
        </ol>
        <div class="og-hero__foot">
          <span v-if="bothDone" class="og-muted">卖出能力正在开通，请稍后刷新；如长时间未开通请<a-link @click="openContact({ topic: 'listing_limit' })">联系平台</a-link></span>
          <span v-else class="og-muted">开通后可上架单个接口或导入上游平台。平台服务费 {{ feeText }}，在售挂牌上限 {{ elig?.listing_limit ?? '—' }} 个。</span>
          <span v-if="pendingModel" class="og-muted">开通后继续上架 {{ pendingModel }}<template v-if="trial">，已保留市场试算量</template></span>
          <span v-else-if="route.query.entry === 'platform'" class="og-muted">开通后继续导入上游平台</span>
          <a-button v-if="pending && route.query.entry !== 'platform'" type="text" size="small" @click="router.push({ path: '/sell/new', query: { model: pendingModel, trial: trial?.id } })">审核期间先填上架草稿</a-button>
        </div>
      </div>

      <a-collapse v-model:active-key="moreOpen" :bordered="false" class="og-more">
        <a-collapse-item key="rules" header="开通前须知（抽检期、收入怎么用）">
          <p class="og-hero__desc">上架不需要先绑定收款账户，发起结算申请时才需要（企业卖家建议开通后先加，核验和冷却期能提前走完）。</p>
          <p class="og-hero__desc">验真通过且无异常时自动上架。开通后前 14 天上架的挂牌会加密抽检，抽查期内的收入暂不结算。个人卖家{{ personalSettlement }}。</p>
        </a-collapse-item>
        <a-collapse-item key="more" header="卖家权益、上架方式与费率">
      <!-- 卖家能得到什么 -->
      <h3 class="st-section-title og__title">卖家权益</h3>
      <div class="og-cards">
        <div class="st-card og-card">
          <icon-fire class="og-card__icon" />
          <div class="og-card__title">平台流量</div>
          <p>挂牌展示在模型列表与报价页，智能路由按价格与质量分配请求。</p>
        </div>
        <div class="st-card og-card">
          <icon-safe class="og-card__icon" />
          <div class="og-card__title">统一计费与结算</div>
          <p>平台逐笔计费入账，按月出对账单。卖出收入过了观察期即为可用，可以随时转入余额买入，企业卖家可按对账单线下结算。</p>
        </div>
        <div class="st-card og-card">
          <icon-check-circle class="og-card__icon" />
          <div class="og-card__title">平台验真背书</div>
          <p>上架前自动验真 7 组检测（地址安全、连通性、流式输出、功能声明、长上下文、模型身份、计量与计费），在售期间持续抽检，挂牌显示「已验真」徽章。验真与抽检的上游费用由卖家承担，不向买家收费。</p>
        </div>
      </div>

      <!-- 两种上架方式：开通后在卖家概览、我的挂牌页头「上架 ▾」里选 -->
      <h3 class="st-section-title og__title">两种上架方式</h3>
      <EntryChooser :actions="false" full />

      <!-- 三步上架 -->
      <h3 class="st-section-title og__title">三步上架（单个接口）</h3>
      <div class="st-card og-steps">
        <div class="og-step">
          <span class="og-step__no">1</span>
          <div>
            <div class="og-step__title">填接口地址和 Key</div>
            <p>OpenAI 或 Anthropic 兼容的 https 地址，点「检测并下一步」。</p>
          </div>
        </div>
        <icon-arrow-right class="og-step__arrow" />
        <div class="og-step">
          <span class="og-step__no">2</span>
          <div>
            <div class="og-step__title">选模型并定价</div>
            <p>勾选要卖的模型，可一键按平台指导价填入，限价范围内自由定价。</p>
          </div>
        </div>
        <icon-arrow-right class="og-step__arrow" />
        <div class="og-step">
          <span class="og-step__no">3</span>
          <div>
            <div class="og-step__title">自动验真，通过即上架</div>
            <p>提交后自动验真，通过即上架，结果通过站内信通知你。首次上架等情形需平台人工确认，约 1 个工作日。</p>
          </div>
        </div>
      </div>

      <!-- 费率与结算周期 -->
      <h3 class="st-section-title og__title">费率与结算周期</h3>
      <div class="st-card og-terms">
        <a-descriptions :column="2" bordered size="medium" :label-style="{ width: '150px', color: 'var(--st-text-3)' }">
          <a-descriptions-item label="平台服务费率">
            <b class="st-num">{{ feeText }}</b>
            <span class="og-muted">（成交额 × 费率，逐笔计算；验真与抽检调用不收服务费）</span>
          </a-descriptions-item>
          <a-descriptions-item label="观察期">
            <template v-if="holdDays !== null">成交后 <b class="st-num">{{ holdDays }}</b> 天内为「待结算」，届满转为「可用」</template>
            <template v-else>—</template>
          </a-descriptions-item>
          <a-descriptions-item label="转入余额">可用收入随时转入余额，即时到账，只能用于本平台消费</a-descriptions-item>
          <a-descriptions-item label="对账单">
            <template v-if="statementDay !== null">每月 <b class="st-num">{{ statementDay }}</b> 日出上月对账单，确认后锁定</template>
            <template v-else>每月出上月对账单</template>
          </a-descriptions-item>
          <a-descriptions-item label="结算申请">
            企业卖家对已锁定的对账单发起结算申请并开票，平台对公付款；单笔最低
            <Money :value="elig?.settle_min_micros ?? null" />
          </a-descriptions-item>
          <a-descriptions-item label="个人卖家">
            {{ personalSettlement }}
          </a-descriptions-item>
          <a-descriptions-item label="在售挂牌上限">
            <span class="st-num">{{ elig?.listing_limit ?? '—' }}</span> 个（需要更多可
            <a-link @click="openContact({ topic: 'listing_limit' })">联系平台</a-link>调整）
          </a-descriptions-item>
          <a-descriptions-item label="收款账户">发起结算申请前添加并核验，户名须与实名主体一致</a-descriptions-item>
        </a-descriptions>
      </div>
        </a-collapse-item>
      </a-collapse>
    </a-spin>

    <!-- 选择实名类型 -->
    <a-modal v-model:visible="typeVisible" title="选择实名类型" :footer="false" :width="600" unmount-on-close>
      <p class="og-muted og-modal__tip">提交实名资料时可一并签署《卖家服务协议》，实名通过后即开通卖出。</p>
      <div class="og-types">
        <div class="og-type">
          <h4>个人实名</h4>
          <ul>
            <li>{{ individualEta }}</li>
            <li>需要：姓名、身份证号</li>
            <li>{{ personalSettlement }}</li>
          </ul>
          <a-button type="primary" long @click="startKyc('individual')">开始个人实名</a-button>
        </div>
        <div class="og-type">
          <h4>企业实名</h4>
          <ul>
            <li>人工审核，约 1 个工作日</li>
            <li>需要：营业执照、法人信息</li>
            <li>结算到同名对公账户</li>
            <li>审核期间可先填上架草稿，通过后自动回填</li>
          </ul>
          <a-button type="primary" long @click="startKyc('enterprise')">开始企业实名</a-button>
        </div>
      </div>
    </a-modal>

    <KycFormDrawer
      v-model:visible="formVisible"
      :kind="formKind"
      :replacing="false"
      :seller-agreement="sellerAgreementForForm"
      :prefill="prefill"
      sign-seller-default
      @submitted="onSubmitted"
      @view-agreement="viewVisible = true"
    />
    <SupplementModal v-model:visible="supVisible" :record="latest" @done="onSupplemented" />
    <AgreementModal v-model:visible="signVisible" :agreement="agreementForModal" ok-text="同意并签署" summary="seller" @ok="doSign" />
    <AgreementModal v-model:visible="viewVisible" :agreement="agreementForModal" />
  </div>
</template>

<style scoped>
.og__spin { display: flex; flex-direction: column; gap: 16px; }
.og__title { margin: 8px 0 -4px; }
.og-muted { font-size: 12px; color: var(--st-text-3); }
.og-link { color: var(--st-primary-active); cursor: pointer; }

.og-hero { padding: 24px 28px; display: flex; flex-direction: column; gap: 14px; }
.og-wiz { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 10px; }
.og-wiz__step { display: flex; align-items: center; gap: 14px; padding: 14px 16px; border: 1px solid var(--st-table-line); border-radius: 10px; }
.og-wiz__step.is-done { background: var(--st-bg-2, var(--st-table-line)); }
.og-wiz__no {
  flex: none; width: 28px; height: 28px; border-radius: 50%; display: flex; align-items: center; justify-content: center;
  background: var(--st-primary-light); color: var(--st-primary-active); font-weight: 600; font-family: var(--st-mono);
}
.og-wiz__step.is-done .og-wiz__no { background: transparent; color: var(--st-success); font-size: 22px; }
.og-wiz__body { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 4px; }
.og-wiz__title { display: flex; align-items: center; gap: 8px; font-size: 14px; font-weight: 600; color: var(--st-text-1); }
.og-hero__foot { display: flex; align-items: center; flex-wrap: wrap; gap: 8px 12px; }
.og-more { background: transparent; }
.og-more :deep(.arco-collapse-item-content) { background: transparent; padding-left: 0; padding-right: 0; }
.og-more :deep(.arco-collapse-item-content-box) { display: flex; flex-direction: column; gap: 16px; }
.og-hero__title { margin: 0; font-size: 18px; font-weight: 600; color: var(--st-text-1); }
.og-hero__desc { margin: 0 0 16px; font-size: 13px; color: var(--st-text-2); }

.og-cards { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 16px; }
.og-card { padding: 20px; }
.og-card__icon { font-size: 22px; color: var(--st-primary-fill); }
.og-card__title { margin: 10px 0 6px; font-size: 15px; font-weight: 600; color: var(--st-text-1); }
.og-card p { margin: 0; font-size: 13px; line-height: 20px; color: var(--st-text-2); }

.og-steps { display: flex; align-items: flex-start; gap: 16px; padding: 20px 24px; }
.og-step { flex: 1; display: flex; gap: 12px; }
.og-step__no {
  flex: none; width: 28px; height: 28px; border-radius: 50%; display: flex; align-items: center; justify-content: center;
  background: var(--st-primary-light); color: var(--st-primary-active); font-weight: 600; font-family: var(--st-mono);
}
.og-step__title { font-size: 14px; font-weight: 600; color: var(--st-text-1); margin-bottom: 4px; }
.og-step p { margin: 0; font-size: 12px; line-height: 18px; color: var(--st-text-3); }
.og-step__arrow { flex: none; margin-top: 6px; color: var(--st-text-4); }

.og-terms { padding: 18px 20px; }
/* 两列等宽，避免长文案挤窄另一列（如「观察期」在「成交后」处折行） */
.og-terms :deep(.arco-descriptions-table) { table-layout: fixed; }

.og-modal__tip { margin: 0 0 12px; }
.og-types { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 16px; }
.og-type { border: 1px solid var(--st-table-line); border-radius: 10px; padding: 18px 20px; display: flex; flex-direction: column; }
.og-type h4 { margin: 0 0 10px; font-size: 15px; font-weight: 600; }
.og-type ul { margin: 0 0 16px; padding-left: 18px; display: grid; gap: 6px; font-size: 13px; color: var(--st-text-2); flex: 1; }

@media (max-width: 1100px) {
  .og-cards { grid-template-columns: 1fr; }
  .og-steps { flex-direction: column; }
  .og-step__arrow { display: none; }
  .og-wiz__step { flex-wrap: wrap; }
}
</style>
