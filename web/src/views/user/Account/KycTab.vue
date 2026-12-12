<script setup lang="ts">
/**
 * 「实名认证」页签（「按实名状态显示不同内容」「卖出能力的开通条件」）。
 * 接口：GET /api/console/account/kyc、POST …/kyc、POST …/kyc/{id}/supplement、
 *       GET /api/console/sell/eligibility、POST /api/console/sell/agreements/sign、GET /api/agreements/current。
 * 状态码为小写英文码：none / pending / need_more / approved / rejected / expired。
 * 从上架向导跳转（?redirect=/sell/new）且实名通过时，自动回到来源页。
 *
 * 两处复用：
 * - mode="account"（买家端账号「实名认证」页签，默认）：只讲实名本身和买入相关的用途，不显示卖出能力、卖家协议、「我要卖」，
 *   实名抽屉不带「同时签署卖家协议」。
 * - mode="seller"（卖家中心卖家资料「开通状态与协议」页签）：实名状态 + 开通卖出两步（实名、签卖家协议）+ 服务费率；
 *   需要实名时显示类型卡片（抽屉里可一并签协议）；不展开实名资料摘要（在账号页看）。?action=sign-seller-agreement 打开签署框。
 */
import { computed, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import { IconCheckCircleFill, IconClockCircle, IconExclamationCircleFill } from '@arco-design/web-vue/es/icon'
import { getCurrentAgreements, type AgreementVersion } from '@/api/auth'
import { getKyc, type KycKind, type KycRecord, type KycState } from '@/api/console/account'
import { setKycAuto, useKycEta } from '@/composables/kyc-eta'
import { getEligibility, signSellerAgreement, type SellEligibility } from '@/api/console/sell-onboarding'
import StatusTag from '@/components/StatusTag.vue'
import { safeRedirect } from '@/router'
import { formatPpm, formatTime } from '@/utils/format'
import { kycTypeNum } from '@/utils/status'
import { AGREEMENT_SUMMARY_VERSION } from '@/utils/legal'
import AgreementModal from '@/views/public/Login/AgreementModal.vue'
import { errMsg, errNext } from '@/views/public/Login/helpers'
import KycFormDrawer from './KycFormDrawer.vue'
import FaceVerifyModal from './FaceVerifyModal.vue'
import SupplementModal from './SupplementModal.vue'

const props = withDefaults(defineProps<{ mode?: 'account' | 'seller' }>(), { mode: 'account' })
const emit = defineEmits<{ changed: [] }>()
const sellerMode = computed(() => props.mode === 'seller')
const route = useRoute()
const router = useRouter()

const loading = ref(true)
const loadFailed = ref(false)
const state = ref<KycState | null>(null)
const { individualEta, individualAuto } = useKycEta()
const elig = ref<SellEligibility | null>(null)
const sellerAgr = ref<AgreementVersion | null>(null)

const st = computed(() => String(state.value?.status ?? 'none').toLowerCase())
const latest = computed(() => state.value?.latest ?? null)
const level = computed(() => kycTypeNum(state.value?.kyc_type))
const sellStatus = computed(() => String(state.value?.sell_status ?? elig.value?.sell_status ?? 'none').toLowerCase())
const frozen = computed(() => sellStatus.value === 'frozen' || !!elig.value?.frozen)
const kycOk = computed(() => st.value === 'approved')
const signedCurrent = computed(() => !!(elig.value?.current_agreement_signed ?? elig.value?.agreement_signed))
const canSign = computed(() => !!elig.value?.can_sign_agreement && !signedCurrent.value && !!elig.value?.agreement_id)
const showTypeCards = computed(() => ['none', 'rejected', 'expired'].includes(st.value) && state.value?.can_submit !== false)

async function load(silentRefresh = false) {
  if (!silentRefresh) loading.value = true
  loadFailed.value = false
  try {
    const [k, e] = await Promise.all([getKyc({ silent: true }), getEligibility({ silent: true }).catch(() => null)])
    state.value = k
    setKycAuto(k.individual_auto, k.individual_face)
    elig.value = e
  } catch (e) {
    loadFailed.value = true
    if (!silentRefresh) Message.error(errMsg(e, '实名信息加载失败'))
  } finally {
    loading.value = false
  }
}

async function loadAgreement() {
  try {
    const list = await getCurrentAgreements({ silent: true })
    sellerAgr.value = list?.find((a) => a.kind === 'seller') ?? null
  } catch {
    sellerAgr.value = null
  }
}

onMounted(async () => {
  await Promise.all([load(), loadAgreement()])
  if (sellerMode.value && route.query.action === 'sign-seller-agreement') {
    if (canSign.value) openSign()
    else if (!signedCurrent.value) Message.info('请先提交实名认证，再签署《卖家服务协议》')
  }
})

// ---- 实名表单 ----
const formVisible = ref(false)
/** 继续支付宝刷脸 */
const faceVisible = ref(false)
async function onFaceFinished() {
  await load(true)
  emit('changed')
}
const formKind = ref<KycKind>('individual')
function startKyc(kind: KycKind) {
  formKind.value = kind
  formVisible.value = true
}
const backTo = computed(() => (typeof route.query.redirect === 'string' && route.query.redirect ? safeRedirect(route.query.redirect) : ''))
async function onSubmitted(rec: KycRecord) {
  const status = String(rec.status).toLowerCase()
  Message.success(status === 'approved' ? '实名认证已通过' : '已提交，平台审核后会通过站内信通知你')
  await load(true)
  emit('changed')
  const back = route.query.redirect
  if (status === 'approved' && typeof back === 'string') router.push(safeRedirect(back))
}

// ---- 补充资料 ----
const supVisible = ref(false)
async function onSupplemented() {
  Message.success('补充资料已提交，回到审核中')
  await load(true)
  emit('changed')
}

// ---- 签卖家协议 ----
const signVisible = ref(false)
const viewOnlyVisible = ref(false)
const signing = ref(false)
const agreementForModal = computed<AgreementVersion | null>(
  () =>
    sellerAgr.value ??
    (elig.value?.agreement_id
      ? { id: elig.value.agreement_id, kind: 'seller', version: elig.value.agreement_version ?? '', effective_from: '', content_url: '' }
      : null),
)
function openSign() {
  signVisible.value = true
}
async function doSign() {
  const id = elig.value?.agreement_id
  if (!id) return
  signing.value = true
  try {
    const e = await signSellerAgreement({ agreement_id: id, summary_version: AGREEMENT_SUMMARY_VERSION }, { silent: true })
    elig.value = e
    Message.success(e.can_sell ? '已签署，卖出能力已开通' : '已签署《卖家服务协议》，实名通过后自动开通卖出')
    await load(true)
    emit('changed')
  } catch (err) {
    Message.error(errMsg(err, '签署失败，请稍后再试'))
    if (errNext(err) === 'kyc') load(true)
  } finally {
    signing.value = false
  }
}

const sellerAgreementForForm = computed(() =>
  sellerMode.value && !signedCurrent.value && elig.value?.agreement_id
    ? { id: elig.value.agreement_id, version: elig.value.agreement_version ?? '' }
    : null,
)

function goSell() {
  router.push('/sell/new')
}

const kindLabel = (k?: string) => (k === 'enterprise' ? '企业' : '个人')
</script>

<template>
  <a-spin :loading="loading" style="width: 100%">
    <a-alert v-if="backTo" type="info" style="margin-bottom: 12px">
      实名通过后将自动返回上一页。
      <template #action><a-button size="mini" @click="router.push(backTo)">返回上一页</a-button></template>
    </a-alert>
    <div v-if="loadFailed && !state" class="st-card kyc-pad">
      <a-result status="error" title="实名信息加载失败" subtitle="请检查网络后重试">
        <template #extra><a-button type="primary" @click="load()">重新加载</a-button></template>
      </a-result>
    </div>

    <template v-else-if="state">
      <!-- 卖出已冻结：卖家中心布局顶部统一显示红色横幅，这里不重复 -->
      <!-- 待补充 -->
      <a-alert v-if="st === 'need_more'" type="warning" class="kyc-banner" title="平台需要你补充实名资料">
        {{ latest?.opinion || '请按要求补充材料。' }}
        <template #action><a-button size="small" type="primary" @click="supVisible = true">补充资料</a-button></template>
      </a-alert>
      <!-- 已驳回 -->
      <a-alert v-if="st === 'rejected'" type="error" class="kyc-banner" title="实名认证未通过">
        驳回意见：{{ latest?.opinion || '—' }}。修改后可重新提交。
        <template #action>
          <a-button size="small" type="primary" @click="startKyc(latest?.kind ?? 'individual')">重新提交</a-button>
        </template>
      </a-alert>
      <!-- 证件快到期：提醒换证；同一主体换证在到期前审核通过的不中断 -->
      <a-alert v-if="state.expiring_on && !['pending', 'need_more'].includes(st)" type="warning" class="kyc-banner" title="实名证件即将到期">
        证件有效期到 {{ state.expiring_on }}，次日起实名失效<template v-if="sellerMode">、卖出能力暂停、在售挂牌全部暂停</template>。
        请在到期前提交新证件：同一{{ state.kyc_type === 'enterprise' ? '营业执照（统一社会信用代码不变）' : '身份证号' }}换证，新证件审核通过前原实名照常有效，通过后无缝衔接。
        <template #action>
          <a-button size="small" type="primary" @click="startKyc((state.active ?? latest)?.kind ?? 'individual')">提交新证件</a-button>
        </template>
      </a-alert>
      <a-alert v-if="state.active && ['pending', 'need_more'].includes(st)" type="info" class="kyc-banner" title="换证审核中">
        新证件审核通过前，原实名（证件有效期到 {{ state.active.valid_until ?? '—' }}）照常有效，卖出不受影响。
      </a-alert>
      <!-- 已失效 -->
      <a-alert v-if="st === 'expired'" type="normal" class="kyc-banner" title="实名已失效">
        {{ latest?.expire_reason || '实名信息变更或证件过期。' }}<template v-if="sellerMode">卖出能力已关闭，在售挂牌按规则暂停；</template>重新认证通过后恢复。
        <template #action>
          <a-button size="small" type="primary" @click="startKyc(latest?.kind ?? 'individual')">重新认证</a-button>
        </template>
      </a-alert>

      <!-- 状态卡片 -->
      <div class="st-card kyc-pad kyc-status">
        <div class="kyc-status__head">
          <span class="kyc-status__label">实名状态：</span>
          <StatusTag kind="kyc" :value="state.status" :kyc-type="state.kyc_type" />
          <span v-if="kycOk && state.verified_at" class="kyc-muted">{{ formatTime(state.verified_at, 'YYYY-MM-DD') }} 通过</span>
        </div>
        <p v-if="sellerMode" class="kyc-status__line">
          实名后可以：卖出（上架自己的接口）· 收入转入余额 · 结算申请（企业）
        </p>
        <p v-else class="kyc-status__line">实名后可以：累计充值不受未实名上限限制 · 对公转账充值（企业）</p>
        <p v-if="!sellerMode" class="kyc-muted">调用模型不需要实名；累计充值超过限额后需实名才能继续充值。</p>
        <p v-else-if="latest && ['pending', 'need_more', 'approved'].includes(st)" class="kyc-muted">
          实名资料可在「账号 › 实名认证」中查看。<a class="kyc-link" @click="router.push({ path: '/account', query: { tab: 'kyc' } })">查看</a>
        </p>

        <div v-if="sellerMode" class="kyc-sell">
          <div class="kyc-sell__title">
            开通卖出
            <StatusTag kind="sellAbility" :value="sellStatus" />
          </div>
          <ul class="kyc-sell__steps">
            <li>
              <IconCheckCircleFill v-if="kycOk" class="is-done" />
              <IconExclamationCircleFill v-else class="is-todo" />
              <span>实名认证通过（个人或企业）</span>
              <span class="kyc-muted">{{ kycOk ? '已完成' : st === 'pending' || st === 'need_more' ? '审核中' : '未完成' }}</span>
            </li>
            <li>
              <IconCheckCircleFill v-if="signedCurrent" class="is-done" />
              <IconExclamationCircleFill v-else class="is-todo" />
              <span>签署<a class="kyc-link" @click="viewOnlyVisible = true">《卖家服务协议》</a></span>
              <span v-if="signedCurrent" class="kyc-muted">
                已签署{{ elig?.agreement_version ? `（${elig.agreement_version}）` : '' }}{{ elig?.agreement_signed_at ? ` · ${formatTime(elig.agreement_signed_at, 'YYYY-MM-DD HH:mm')}` : '' }}
              </span>
              <template v-else>
                <a-tooltip v-if="!canSign" content="先提交实名认证，再签署协议">
                  <a-button size="mini" disabled>签署协议</a-button>
                </a-tooltip>
                <a-button v-else size="mini" type="primary" :loading="signing" @click="openSign">签署协议</a-button>
              </template>
            </li>
          </ul>
          <p v-if="elig?.can_sell && elig.service_fee_ppm != null" class="kyc-status__line">
            当前平台服务费率：<b class="st-num">{{ formatPpm(elig.service_fee_ppm) }}</b>
            <span class="kyc-muted">{{ elig.self_operated ? '（自营）' : elig.service_fee_special ? '（特殊费率）' : '（平台默认）' }}</span>
          </p>
          <p class="kyc-muted">上架不需要先绑定收款账户，发起结算申请时才需要。关闭卖出能力请联系平台运营。</p>
          <div v-if="elig?.can_sell && !frozen" class="kyc-actions">
            <a-button type="primary" @click="goSell">上架资产</a-button>
          </div>
        </div>
      </div>

      <!-- 选择实名类型：未实名、已驳回、已失效 -->
      <div v-if="showTypeCards" class="st-card kyc-pad">
        <div class="st-section-title">选择实名类型</div>
        <div class="kyc-types">
          <div class="kyc-type">
            <h4>个人实名</h4>
            <ul>
              <li>{{ individualEta }}</li>
              <li>需要：姓名、身份证号<template v-if="individualAuto">、人脸核验</template></li>
              <li v-if="sellerMode">卖出收入可转入余额</li>
              <li v-else>累计充值不受未实名上限限制</li>
            </ul>
            <a-button type="primary" long @click="startKyc('individual')">开始个人实名</a-button>
          </div>
          <div class="kyc-type">
            <h4>企业实名</h4>
            <ul>
              <li>人工审核，约 1 个工作日</li>
              <li>需要：营业执照、法人信息</li>
              <li v-if="sellerMode">结算到同名对公账户，可对公充值</li>
              <li v-else>可对公转账充值</li>
            </ul>
            <a-button type="primary" long @click="startKyc('enterprise')">开始企业实名</a-button>
          </div>
        </div>
      </div>

      <!-- 审核中 / 待补充 / 已实名：资料摘要 -->
      <div v-if="!sellerMode && latest && ['pending', 'need_more', 'approved'].includes(st)" class="st-card kyc-pad">
        <!-- 支付宝刷脸中（关了弹窗、回到这里）：继续刷脸 -->
        <div v-if="st === 'pending' && latest.face?.state === 'pending'" class="kyc-result">
          <IconClockCircle class="kyc-result__icon" />
          <div>
            <div class="kyc-result__title">等待支付宝刷脸</div>
            <div class="kyc-muted">提交后 30 分钟内用支付宝完成刷脸即可实名；超时这次申请作废，可重新提交。</div>
            <a-button type="primary" size="small" class="kyc-face-btn" @click="faceVisible = true">继续刷脸</a-button>
          </div>
        </div>
        <div v-else-if="st === 'pending'" class="kyc-result">
          <IconClockCircle class="kyc-result__icon" />
          <div>
            <div class="kyc-result__title">实名资料审核中</div>
            <div class="kyc-muted">
              {{ formatTime(latest.supplemented_at || latest.submitted_at) }} 提交 ·
              {{ latest.kind === 'enterprise' ? '企业实名人工审核约 1 个工作日' : '审核完成后通过站内信通知你' }}
            </div>
          </div>
        </div>
        <div v-else class="st-section-title">{{ st === 'approved' ? '实名资料' : '已提交的资料' }}</div>

        <a-descriptions :column="2" size="medium" :label-style="{ color: 'var(--st-text-3)', width: '120px' }" bordered>
          <a-descriptions-item label="实名类型">{{ kindLabel(latest.kind) }}实名</a-descriptions-item>
          <a-descriptions-item :label="latest.kind === 'enterprise' ? '企业名称' : '姓名'">{{ latest.real_name }}</a-descriptions-item>
          <a-descriptions-item :label="latest.kind === 'enterprise' ? '统一社会信用代码' : '身份证号'">
            <span class="st-num">{{ latest.id_no_masked }}</span>
          </a-descriptions-item>
          <a-descriptions-item v-if="latest.kind !== 'enterprise'" label="证件有效期">{{ latest.valid_until || '长期' }}</a-descriptions-item>
          <template v-if="latest.kind === 'enterprise'">
            <a-descriptions-item label="法定代表人">{{ latest.legal_person_name || '—' }}</a-descriptions-item>
            <a-descriptions-item label="经办人">{{ latest.operator_name || '—' }} {{ latest.operator_phone || '' }}</a-descriptions-item>
            <a-descriptions-item label="经办人邮箱">{{ latest.operator_email || '—' }}</a-descriptions-item>
          </template>
          <a-descriptions-item label="提交时间">{{ formatTime(latest.submitted_at) }}</a-descriptions-item>
          <a-descriptions-item v-if="latest.decided_at" label="通过时间">{{ formatTime(latest.decided_at) }}</a-descriptions-item>
          <a-descriptions-item v-if="latest.materials.length" label="材料" :span="2">
            <span class="kyc-files">
              <template v-for="m in latest.materials" :key="m.key">
                <a v-if="m.preview_url" :href="m.preview_url" target="_blank" rel="noopener">{{ m.name || '材料' }}</a>
                <span v-else>{{ m.name || m.key }}</span>
              </template>
            </span>
          </a-descriptions-item>
          <a-descriptions-item v-if="latest.supplement_note" label="补充说明" :span="2">{{ latest.supplement_note }}</a-descriptions-item>
        </a-descriptions>

        <div v-if="st === 'approved'" class="kyc-actions">
          <a-button v-if="level === 1 && state.can_submit && !frozen" @click="startKyc('enterprise')">升级为企业实名</a-button>
          <span class="kyc-muted">已实名后修改主体信息需重新审核。</span>
        </div>
        <div v-if="st === 'need_more'" class="kyc-actions">
          <a-button type="primary" @click="supVisible = true">补充资料</a-button>
        </div>
      </div>
    </template>
  </a-spin>

  <FaceVerifyModal v-model:visible="faceVisible" @finished="onFaceFinished" />
  <KycFormDrawer
    v-model:visible="formVisible"
    :kind="formKind"
    :replacing="kycOk"
    :seller-agreement="sellerAgreementForForm"
    @submitted="onSubmitted"
    @view-agreement="viewOnlyVisible = true"
  />
  <SupplementModal v-model:visible="supVisible" :record="latest" @done="onSupplemented" />
  <AgreementModal v-model:visible="signVisible" :agreement="agreementForModal" ok-text="同意并签署" summary="seller" @ok="doSign" />
  <AgreementModal v-model:visible="viewOnlyVisible" :agreement="agreementForModal" />
</template>

<style scoped>
.kyc-pad { padding: 18px 20px; margin-bottom: 16px; }
.kyc-banner { margin-bottom: 16px; }
.kyc-muted { font-size: 12px; color: var(--st-text-3); margin: 0; }
.kyc-link { color: var(--st-primary-active); cursor: pointer; }
.kyc-status__head { display: flex; align-items: center; gap: 8px; margin-bottom: 10px; }
.kyc-status__label { font-size: 14px; font-weight: 600; }
.kyc-status__line { margin: 0 0 4px; font-size: 13px; color: var(--st-text-2); }
.kyc-sell { margin-top: 16px; padding-top: 14px; border-top: 1px dashed var(--st-table-line); }
.kyc-sell__title { display: flex; align-items: center; gap: 8px; font-size: 14px; font-weight: 600; margin-bottom: 10px; }
.kyc-sell__steps { list-style: none; margin: 0 0 8px; padding: 0; display: grid; gap: 8px; font-size: 13px; }
.kyc-sell__steps li { display: flex; align-items: center; gap: 8px; }
.is-done { color: var(--st-success); }
.is-todo { color: var(--st-warning); }
.kyc-types { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 16px; }
.kyc-type { border: 1px solid var(--st-table-line); border-radius: 10px; padding: 18px 20px; display: flex; flex-direction: column; }
.kyc-type h4 { margin: 0 0 10px; font-size: 15px; font-weight: 600; }
.kyc-type ul { margin: 0 0 16px; padding-left: 18px; display: grid; gap: 6px; font-size: 13px; color: var(--st-text-2); flex: 1; }
.kyc-result { display: flex; align-items: center; gap: 14px; margin-bottom: 18px; }
.kyc-result__icon { font-size: 36px; color: var(--st-warning); }
.kyc-result__title { font-size: 16px; font-weight: 600; margin-bottom: 4px; }
.kyc-files { display: flex; flex-wrap: wrap; gap: 12px; }
.kyc-files a { color: var(--st-primary-active); }
.kyc-actions { display: flex; align-items: center; gap: 12px; margin-top: 16px; }
@media (max-width: 900px) {
  .kyc-types { grid-template-columns: 1fr; }
}
.kyc-face-btn { margin-top: 8px; }
</style>
