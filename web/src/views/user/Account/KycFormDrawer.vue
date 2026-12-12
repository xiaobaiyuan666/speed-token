<script setup lang="ts">
/**
 * 实名表单抽屉（「个人实名表单」「企业实名表单」，单页不分步）。
 * 提交 POST /api/console/account/kyc（带 Idempotency-Key）；可勾选「同时签署《卖家服务协议》」（sign_seller_agreement_id）。
 * 已实名后提交（个人升级企业、变更主体）：后端会让原实名立即失效、卖出能力关闭，提交前二次确认。
 * 支付宝刷脸：后台打开「支付宝身份验证」时（individualFace）个人实名提交后弹出刷脸（FaceVerifyModal）；未打开时照旧（没接核验渠道即转人工）。
 * 提交前弹「敏感个人信息单独同意」（SensitiveConsentModal，同意记录成功才提交）；服务端也校验，
 *   返回 403 sensitive_consent_required（同意超过 30 分钟、文本已更新等）时重新弹窗，同意后再提交；
 * 「同时签署《卖家服务协议》」不预选（平台规则办法第 16 条），勾选处展示重点条款提示，签署时提交摘要版本。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Modal, type FormInstance } from '@arco-design/web-vue'
import { getKyc, submitKyc, type KycKind, type KycRecord } from '@/api/console/account'
import FaceVerifyModal from './FaceVerifyModal.vue'
import { useKycEta } from '@/composables/kyc-eta'
import { errMsg } from '@/views/public/Login/helpers'
import { PHONE_RE, normPhone } from '@/views/public/Login/helpers'
import UploadField, { type UploadedItem } from './UploadField.vue'
import AgreementSummary from '@/components/AgreementSummary.vue'
import SensitiveConsentModal from '@/components/SensitiveConsentModal.vue'
import { AGREEMENT_SUMMARY_VERSION, needsSensitiveConsent } from '@/utils/legal'
import { EMAIL_RE, orgNameProblem, personNameProblem, residentIdProblem, rule, usccProblem } from './validators'

const props = defineProps<{
  kind: KycKind
  /** 当前已实名（提交即变更主体） */
  replacing: boolean
  /** 当前生效的卖家协议（可一并签署）；已签过当前版本时为 null */
  sellerAgreement: { id: string; version: string } | null
  /** 开通引导「开通卖出」打开时为 true：不再预选勾选框，只用来突出提示 */
  signSellerDefault?: boolean
  /** 被驳回后重新提交时，用上一次提交的资料预填（证件号是脱敏的、材料要重传），并显示平台的驳回说明、标出要重填的项 */
  prefill?: KycRecord | null
}>()
const visible = defineModel<boolean>('visible', { default: false })
const emit = defineEmits<{ submitted: [KycRecord]; viewAgreement: [] }>()

const { individualAuto, individualFace } = useKycEta()
/** 个人实名提交后走支付宝刷脸 */
const faceVisible = ref(false)
const faceUrl = ref('')
const faceRec = ref<KycRecord | null>(null)
async function onFaceFinished() {
  // 刷脸出结果后读一次最新记录交给父页面（父页面按状态提示、刷新）
  try {
    const st = await getKyc({ silent: true })
    if (st.latest) faceRec.value = st.latest
  } catch {
    /* 读不到就用提交时的记录 */
  }
}
function onFaceClosed(v: boolean) {
  faceVisible.value = v
  if (!v && faceRec.value) emit('submitted', faceRec.value)
}
const formRef = ref<FormInstance>()
const empty = () => ({
  real_name: '',
  id_no: '',
  long_term: true,
  valid_until: '',
  legal_person_name: '',
  legal_person_id_no: '',
  operator_name: '',
  operator_phone: '',
  operator_email: '',
  license: [] as UploadedItem[],
  authorization: [] as UploadedItem[],
  authorized: false,
  sign_seller: false,
})
const form = reactive(empty())
const submitting = ref(false)
const formError = ref('')

watch(visible, (v) => {
  if (v) {
    Object.assign(form, empty()) // 协议勾选一律不预选
    const pf = props.prefill
    if (pf && pf.kind === props.kind) {
      Object.assign(form, {
        real_name: pf.real_name ?? '',
        legal_person_name: pf.legal_person_name ?? '',
        operator_name: pf.operator_name ?? '',
        operator_phone: pf.operator_phone ?? '',
        operator_email: pf.operator_email ?? '',
      })
      if (pf.valid_until) Object.assign(form, { long_term: false, valid_until: pf.valid_until })
    }
    formError.value = ''
    formRef.value?.clearValidate()
  }
})

const isEnt = computed(() => props.kind === 'enterprise')
/** 平台说明里提到的项（如「营业执照不清晰」）标红提示重填；证件号脱敏、材料要重传，预填时总是要重填 */
const opinion = computed(() => (props.prefill && props.prefill.kind === props.kind ? props.prefill.opinion ?? '' : ''))
const mentioned = (...words: string[]) => !!opinion.value && words.some((w) => opinion.value.includes(w))
const needRedo = computed(() => ({
  real_name: mentioned('姓名', '名称', '企业名'),
  license: !!props.prefill || mentioned('执照', '营业'),
  legal: mentioned('法定代表人', '法人'),
  operator: mentioned('经办人', '手机', '邮箱'),
  authorization: mentioned('授权'),
}))
const title = computed(() => (isEnt.value ? '企业实名认证' : '个人实名认证'))

const rules = computed(() => ({
  real_name: [isEnt.value ? rule(orgNameProblem, '请输入企业名称') : rule((v) => personNameProblem(v), '请输入姓名')],
  id_no: [isEnt.value ? rule(usccProblem, '请输入统一社会信用代码') : rule(residentIdProblem, '请输入身份证号')],
  valid_until: [
    {
      validator: (v: string | undefined, cb: (e?: string) => void) =>
        form.long_term || isEnt.value ? cb() : !v ? cb('请选择证件有效期，或勾选长期有效') : cb(),
    },
  ],
  legal_person_name: [rule((v) => personNameProblem(v, '法定代表人姓名'), '请输入法定代表人')],
  legal_person_id_no: [
    { validator: (v: string | undefined, cb: (e?: string) => void) => (!v ? cb() : cb(residentIdProblem(v) ?? undefined)) },
  ],
  operator_name: [rule((v) => personNameProblem(v, '经办人姓名'), '请输入经办人姓名')],
  operator_phone: [rule((v) => (PHONE_RE.test(normPhone(v)) ? null : '手机号格式不对'), '请输入经办人手机号')],
  operator_email: [rule((v) => (EMAIL_RE.test(v.trim()) ? null : '邮箱格式不对'), '请输入经办人邮箱')],
}))

function disabledDate(d?: Date) {
  if (!d) return false
  const t = new Date()
  t.setHours(0, 0, 0, 0)
  return d < t
}

async function doSubmit() {
  submitting.value = true
  formError.value = ''
  try {
    const rec = await submitKyc(
      {
        kind: props.kind,
        real_name: form.real_name.trim(),
        id_no: form.id_no.trim().toUpperCase(),
        valid_until: !isEnt.value && !form.long_term && form.valid_until ? form.valid_until : null,
        ...(isEnt.value
          ? {
              legal_person_name: form.legal_person_name.trim(),
              legal_person_id_no: form.legal_person_id_no.trim().toUpperCase() || undefined,
              operator_name: form.operator_name.trim(),
              operator_phone: normPhone(form.operator_phone),
              operator_email: form.operator_email.trim(),
            }
          : {}),
        materials: [...form.license, ...form.authorization].map((f) => f.key),
        authorized: form.authorized,
        sign_seller_agreement_id: form.sign_seller && props.sellerAgreement ? props.sellerAgreement.id : undefined,
        summary_version: form.sign_seller && props.sellerAgreement ? AGREEMENT_SUMMARY_VERSION : undefined,
      },
      { silent: true },
    )
    visible.value = false
    if (rec.face?.state === 'pending') {
      // 先刷脸，刷完（或关掉弹窗）再把结果交给父页面
      faceRec.value = rec
      faceUrl.value = rec.face_url ?? ''
      faceVisible.value = true
      return
    }
    emit('submitted', rec)
  } catch (e) {
    if (needsSensitiveConsent(e)) {
      // 服务端没认到有效同意（停留超过 30 分钟、同意文本已更新等）：重新弹出同意弹窗，同意后再提交
      formError.value = '请重新阅读并同意敏感个人信息的处理后再提交'
      consentVisible.value = true
      return
    }
    formError.value = errMsg(e, '提交失败，请稍后再试')
  } finally {
    submitting.value = false
  }
}

async function onSubmit() {
  const err = await formRef.value?.validate()
  if (err) return
  if (isEnt.value && !form.license.length) {
    formError.value = '请上传营业执照'
    return
  }
  if (!form.authorized) {
    formError.value = '请阅读并勾选《个人信息处理授权书》'
    return
  }
  if (props.replacing) {
    Modal.warning({
      title: '确认变更实名主体',
      content: isEnt.value
        ? '提交企业实名后，当前的个人实名立即失效，卖出能力关闭、在售挂牌按规则暂停，企业实名审核通过后再开通。原有挂牌保留，收款账户需要重新添加，变更前的卖出收入按原主体结算。确定提交？'
        : '提交后当前实名立即失效，卖出能力关闭，新资料审核通过后再开通。确定提交？',
      hideCancel: false,
      okText: '确认提交',
      onOk: () => {
        consentVisible.value = true
      },
    })
    return
  }
  consentVisible.value = true
}

/** 敏感个人信息单独同意弹窗；同意并记录成功后才真正提交 */
const consentVisible = ref(false)
</script>

<template>
  <a-drawer v-model:visible="visible" :title="title" :width="560" :footer="true" unmount-on-close :mask-closable="false">
    <a-alert v-if="formError" type="error" style="margin-bottom: 16px">{{ formError }}</a-alert>
    <a-alert v-if="prefill && prefill.kind === kind" type="warning" style="margin-bottom: 16px" title="已按上次提交的资料预填">
      <div v-if="opinion">平台说明：{{ opinion }}</div>
      <div>标<span class="kf__redo">「需重填」</span>的项请按说明修改；证件号码保存后是脱敏的，需要重新输入{{ isEnt ? '，营业执照等材料需要重新上传' : '' }}。</div>
    </a-alert>
    <a-alert v-if="!isEnt" type="info" style="margin-bottom: 16px">
      {{
        individualFace
          ? '填写姓名和身份证号后，用支付宝扫码刷脸，由支付宝确认是你本人，约 1 分钟完成；支付宝服务繁忙时转人工审核。'
          : individualAuto
            ? '个人实名约 1 分钟自动核验；核验不一致或服务繁忙时转人工审核，约 1 个工作日。'
            : '个人实名由平台人工审核，约 1 个工作日；审核期间可以先填上架草稿。'
      }}
    </a-alert>
    <a-alert v-else type="info" style="margin-bottom: 16px">企业实名由平台人工审核，约 1 个工作日；审核通过后可结算到同名对公账户。</a-alert>

    <a-form ref="formRef" :model="form" :rules="rules" layout="vertical">
      <template v-if="!isEnt">
        <a-form-item field="real_name" label="姓名" required :extra="needRedo.real_name ? '需重填' : undefined">
          <a-input v-model="form.real_name" placeholder="与身份证一致" :max-length="30" />
        </a-form-item>
        <a-form-item field="id_no" label="身份证号" required :extra="prefill ? `需重填（上次 ${prefill.id_no_masked}）` : '18 位；保存后脱敏显示'">
          <a-input v-model="form.id_no" placeholder="18 位身份证号" :max-length="18" class="st-num" />
        </a-form-item>
        <a-form-item field="valid_until" label="证件有效期至">
          <div class="kf__inline">
            <a-checkbox v-model="form.long_term">长期有效</a-checkbox>
            <a-date-picker v-if="!form.long_term" v-model="form.valid_until" value-format="YYYY-MM-DD" :disabled-date="disabledDate" style="width: 200px" />
          </div>
        </a-form-item>
        <a-form-item v-if="individualFace" label="支付宝刷脸" required>
          <span class="kf__note">提交后用支付宝扫码刷脸（手机上直接跳到支付宝），每天最多 3 次</span>
        </a-form-item>
      </template>

      <template v-else>
        <a-form-item field="real_name" label="企业名称" required :extra="needRedo.real_name ? '需重填：与营业执照一致' : '与营业执照一致'">
          <a-input v-model="form.real_name" :max-length="100" />
        </a-form-item>
        <a-form-item field="id_no" label="统一社会信用代码" required :extra="prefill ? `需重填（上次 ${prefill.id_no_masked}）` : undefined">
          <a-input v-model="form.id_no" placeholder="18 位" :max-length="18" class="st-num" />
        </a-form-item>
        <a-form-item label="营业执照" required :extra="needRedo.license ? '需重新上传' : undefined">
          <UploadField v-model="form.license" purpose="kyc" :max="3" />
        </a-form-item>
        <a-form-item field="legal_person_name" label="法定代表人" required :extra="needRedo.legal ? '需重填' : undefined">
          <a-input v-model="form.legal_person_name" :max-length="30" />
        </a-form-item>
        <a-form-item field="legal_person_id_no" label="法定代表人身份证号" extra="选填，用于关联检查">
          <a-input v-model="form.legal_person_id_no" :max-length="18" class="st-num" />
        </a-form-item>
        <a-row :gutter="12">
          <a-col :span="12">
            <a-form-item field="operator_name" label="经办人姓名" required :extra="needRedo.operator ? '需重填' : undefined">
              <a-input v-model="form.operator_name" :max-length="30" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item field="operator_phone" label="经办人手机号" required>
              <a-input v-model="form.operator_phone" :max-length="14" />
            </a-form-item>
          </a-col>
        </a-row>
        <a-form-item field="operator_email" label="经办人邮箱" required extra="用于接收对账单和审核通知">
          <a-input v-model="form.operator_email" :max-length="120" />
        </a-form-item>
        <a-form-item label="经办人授权书" :extra="needRedo.authorization ? '需重新上传（经办人不是法定代表人时需要）' : '经办人不是法定代表人时需要'">
          <UploadField v-model="form.authorization" purpose="kyc" :max="2" />
        </a-form-item>
      </template>

      <a-form-item hide-label>
        <div class="kf__checks">
          <a-checkbox v-model="form.authorized">
            我已阅读并同意《个人信息处理授权书》：平台为完成实名核验收集上述信息，按法律法规要求保存，不用于其他目的<template v-if="individualFace && !isEnt">；并向支付宝提供姓名与身份证号，由我在支付宝内刷脸确认本人</template>
          </a-checkbox>
          <a-checkbox v-if="sellerAgreement" v-model="form.sign_seller">
            同时签署<a class="kf__link" @click.prevent.stop="emit('viewAgreement')">《卖家服务协议》</a>（{{ sellerAgreement.version }}），实名通过后即开通卖出
          </a-checkbox>
          <AgreementSummary v-if="sellerAgreement && (form.sign_seller || signSellerDefault)" kind="seller" />
        </div>
      </a-form-item>
    </a-form>

    <template #footer>
      <a-button @click="visible = false">取消</a-button>
      <a-button type="primary" :loading="submitting" @click="onSubmit">提交{{ isEnt ? '审核' : '认证' }}</a-button>
    </template>
    <SensitiveConsentModal v-model:visible="consentVisible" scene="kyc" @agreed="doSubmit" />
  </a-drawer>
  <FaceVerifyModal :visible="faceVisible" :initial-url="faceUrl" @update:visible="onFaceClosed" @finished="onFaceFinished" />
</template>

<style scoped>
.kf__redo { color: var(--st-danger, #f53f3f); font-weight: 600; }
.kf__inline { display: flex; align-items: center; gap: 12px; flex-wrap: wrap; }
.kf__note { font-size: 12px; color: var(--st-text-3); }
.kf__checks { display: grid; gap: 10px; font-size: 13px; }
.kf__link { color: var(--st-primary-active); cursor: pointer; }
</style>
