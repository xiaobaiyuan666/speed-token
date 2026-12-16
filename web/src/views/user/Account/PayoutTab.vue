<script setup lang="ts">
/**
 * 「收款账户」页签：账户列表（户名、开户行、账号脱敏、验证状态、默认）+「添加账户」。
 * 户名固定为实名主体（企业名称 / 实名姓名）；企业只能对公账户，个人只能本人同名卡。账号输入两次，保存后脱敏。
 * 保存即提交核验（后端同一事务记「提交核验」，不再单独点「申请核验」）；户名与实名主体一致的由系统核验通过，例外由财务在结算管理页人工核验；
 * 户名取户名预检接口（expected-holder：当前有效实名的主体，同一主体换证审核中也照旧），和实名主体对不上的保存不了。
 * 验证失败可修改后重提；可设为默认；停用需二次确认（有进行中的结算申请时后端 409）。账户变更后有冷却期。
 * 接口：/api/console/sell/payout-accounts*（server/internal/settlement/payout.go、http.go）；写接口经卖出闸门。
 * 卖出能力冻结时只读（「收款账户」）：列表照常显示，添加与行内操作隐藏 / 置灰（后端闸门冻结 403）。
 * 银行账号是敏感个人信息，每次提交前弹「敏感个人信息单独同意」（SensitiveConsentModal），同意记录成功后才提交；
 * 服务端也校验（添加、改户名 / 账号 / 开户行，只设默认不校验），返回 403 sensitive_consent_required 时重新弹窗。
 */
import { computed, onMounted, reactive, ref } from 'vue'
import { Message, Modal, type FormInstance } from '@arco-design/web-vue'
import { getKyc, type KycState } from '@/api/console/account'
import {
  createPayoutAccount,
  disablePayoutAccount,
  listPayoutAccounts,
  listPayoutHistory,
  getExpectedHolder,
  updatePayoutAccount,
  type ExpectedHolder,
  type PayoutAccount,
} from '@/api/console/payout'
import EmptyState from '@/components/EmptyState.vue'
import PayoutEvidence from '@/components/PayoutEvidence.vue'
import { payoutSummary } from '@/utils/payout-evidence'
import SensitiveConsentModal from '@/components/SensitiveConsentModal.vue'
import StatusTag from '@/components/StatusTag.vue'
import { formatTime } from '@/utils/format'
import { needsSensitiveConsent } from '@/utils/legal'
import { kycTypeNum } from '@/utils/status'
import { useSessionStore } from '@/stores/session'
import { errMsg, errNext } from '@/views/public/Login/helpers'

const emit = defineEmits<{ goTab: [string] }>()

const session = useSessionStore()
const frozen = computed(() => session.sellFrozen)

const loading = ref(true)
const loadFailed = ref(false)
const rows = ref<PayoutAccount[]>([])
const kyc = ref<KycState | null>(null)

const expected = ref<ExpectedHolder | null>(null)
// 有当前有效的实名就能添加（同一主体换证审核中、最新一条不是「已通过」也照旧）
const kycOk = computed(() => !!expected.value?.holder_name || String(kyc.value?.status ?? '').toLowerCase() === 'approved')
const isEnt = computed(() => (expected.value?.account_kind ? expected.value.account_kind === 'corporate' : kycTypeNum(kyc.value?.kyc_type) === 2))
const subject = computed(() => expected.value?.holder_name ?? (String(kyc.value?.status ?? '').toLowerCase() === 'approved' ? kyc.value?.latest?.real_name ?? '' : ''))
const active = computed(() => rows.value.filter((r) => String(r.status).toLowerCase() !== 'disabled'))

async function load() {
  loading.value = true
  loadFailed.value = false
  try {
    const [k, list, eh] = await Promise.all([
      getKyc({ silent: true }),
      listPayoutAccounts({ silent: true }),
      getExpectedHolder({ silent: true }).catch(() => null),
    ])
    kyc.value = k
    expected.value = eh
    rows.value = list?.items ?? []
  } catch (e) {
    loadFailed.value = true
    Message.error(errMsg(e, '收款账户加载失败'))
  } finally {
    loading.value = false
  }
}
onMounted(load)

// ---- 添加 / 修改 ----
const visible = ref(false)
const editing = ref<PayoutAccount | null>(null)
const formRef = ref<FormInstance>()
const form = reactive({ bank_name: '', account_no: '', confirm: '' })
const formError = ref('')

const ACCOUNT_RE = /^[0-9A-Za-z-]{8,34}$/
const rules = {
  bank_name: [{ required: true, message: '请填写开户行与支行' }],
  account_no: [
    {
      validator: (v: string | undefined, cb: (e?: string) => void) =>
        !v ? cb('请输入账号') : ACCOUNT_RE.test(v.replace(/\s/g, '')) ? cb() : cb('账号为 8–34 位数字或字母'),
    },
  ],
  confirm: [
    {
      validator: (v: string | undefined, cb: (e?: string) => void) =>
        !v ? cb('请再次输入账号') : v.replace(/\s/g, '') !== form.account_no.replace(/\s/g, '') ? cb('两次输入的账号不一致') : cb(),
    },
  ],
}

function openAdd() {
  editing.value = null
  form.bank_name = form.account_no = form.confirm = ''
  formError.value = ''
  consented.value = false
  visible.value = true
}
function openEdit(r: PayoutAccount) {
  editing.value = r
  form.bank_name = r.bank_name
  form.account_no = form.confirm = ''
  formError.value = ''
  consented.value = false
  visible.value = true
}

/** 本次打开表单后是否已单独同意（每次添加 / 修改都要同意一次） */
const consented = ref(false)
const consentVisible = ref(false)
async function onConsented() {
  consented.value = true
  if (await onSave()) visible.value = false
}

/** 保存请求进行中：同意后的自动保存不经过 on-before-ok，按钮的 loading 与防重复提交都靠它 */
const saving = ref(false)

async function onSave(): Promise<boolean> {
  if (saving.value) return false
  const err = await formRef.value?.validate()
  if (err) return false
  if (!consented.value) {
    consentVisible.value = true
    return false
  }
  saving.value = true
  try {
    return await doSave()
  } finally {
    saving.value = false
  }
}

async function doSave(): Promise<boolean> {
  formError.value = ''
  const body = {
    holder_name: subject.value,
    bank_name: form.bank_name.trim(),
    account_no: form.account_no.replace(/\s/g, ''),
    account_kind: (isEnt.value ? 'corporate' : 'personal') as 'corporate' | 'personal',
  }
  try {
    const saved = editing.value ? await updatePayoutAccount(editing.value.id, body, { silent: true }) : await createPayoutAccount(body, { silent: true })
    Message.success(saved.status === 'verified' ? '已保存，' + payoutSummary(saved) + '。请留意变更冷却期。' : '已保存，等待财务核验')
    load()
    return true
  } catch (e) {
    if (needsSensitiveConsent(e)) {
      // 服务端没认到有效同意（停留超过 30 分钟、同意文本已更新等）：作废本次同意，重新弹窗，同意后自动再保存
      consented.value = false
      formError.value = '请重新阅读并同意敏感个人信息的处理后再保存'
      consentVisible.value = true
      return false
    }
    formError.value = errMsg(e, '保存失败，请稍后再试')
    if (errNext(e) === 'seller_agreement') formError.value += '（可在「实名认证」页签签署）'
    return false
  }
}

async function setDefault(r: PayoutAccount) {
  try {
    await updatePayoutAccount(r.id, { is_default: true }, { silent: true })
    Message.success('已设为默认收款账户')
    load()
  } catch (e) {
    Message.error(errMsg(e, '设置失败'))
  }
}

function disable(r: PayoutAccount) {
  Modal.warning({
    title: '停用收款账户',
    content: `停用后「${r.bank_name} ****${r.account_no_tail}」不能再用于结算申请，停用不可撤销，需要时请重新添加。有进行中的结算申请时不能停用。确定停用？`,
    hideCancel: false,
    okText: '停用',
    onBeforeOk: async () => {
      try {
        await disablePayoutAccount(r.id, { silent: true })
        Message.success('已停用')
        load()
        return true
      } catch (e) {
        Message.error(errMsg(e, '停用失败'))
        return false
      }
    },
  })
}

const kindText = (k: string) => (k === 'corporate' ? '对公账户' : '个人银行卡')
</script>

<template>
  <a-spin :loading="loading" style="width: 100%">
    <div class="st-card pt">
      <div class="pt__head">
        <div class="st-section-title" style="margin-bottom: 0">收款账户</div>
        <a-tooltip v-if="kycOk" content="卖出能力已冻结，收款账户只能查看，解冻后可修改" :disabled="!frozen" position="br">
          <a-button type="primary" :disabled="frozen" @click="openAdd">添加账户</a-button>
        </a-tooltip>
      </div>
      <p class="pt__desc">
        发起结算申请时才需要收款账户；只把卖出收入转入余额自用可以不绑。户名固定为实名主体{{ isEnt ? '（企业对公账户，不允许第三方账户）' : '（本人同名银行卡）' }}。
        账户变更后有冷却期，期内不能发起结算申请。
      </p>

      <a-result v-if="loadFailed" status="error" title="加载失败">
        <template #extra><a-button @click="load">重新加载</a-button></template>
      </a-result>
      <EmptyState v-else-if="!loading && !kycOk" title="完成实名认证后才能添加收款账户" description="企业绑定同名对公账户，个人绑定本人同名银行卡">
        <a-button type="primary" @click="emit('goTab', 'kyc')">去实名</a-button>
      </EmptyState>
      <EmptyState v-else-if="!loading && !rows.length" title="还没有收款账户" description="核验通过且冷却期结束后可用于申请结算">
        <a-button type="primary" :disabled="frozen" @click="openAdd">添加账户</a-button>
      </EmptyState>
      <a-table v-else-if="rows.length" :data="rows" row-key="id" :scroll="{ x: 1050 }" :pagination="false" :bordered="false">
        <template #columns>
          <a-table-column title="户名" data-index="holder_name" />
          <a-table-column title="开户行" data-index="bank_name" />
          <a-table-column title="账号">
            <template #cell="{ record }"><span class="st-num">****{{ record.account_no_tail }}</span></template>
          </a-table-column>
          <a-table-column title="类型">
            <template #cell="{ record }">{{ kindText(record.account_kind) }}</template>
          </a-table-column>
          <a-table-column title="验证状态" :width="180">
            <template #cell="{ record }">
              <StatusTag kind="payoutAccount" :value="record.status" />
              <PayoutEvidence :account="record" :history="listPayoutHistory" />
              <div v-if="record.verify_note && String(record.status).toLowerCase() === 'failed'" class="pt__fail">{{ record.verify_note }}</div>
            </template>
          </a-table-column>
          <a-table-column title="默认">
            <template #cell="{ record }">
              <a-tag v-if="record.is_default" size="small" color="arcoblue">默认</a-tag>
              <span v-else class="pt__muted">—</span>
            </template>
          </a-table-column>
          <a-table-column title="冷却期">
            <template #cell="{ record }">
              <span v-if="record.in_cooldown" class="pt__warn">至 {{ formatTime(record.cooldown_until, 'MM-DD HH:mm') }}</span>
              <span v-else class="pt__muted">—</span>
            </template>
          </a-table-column>
          <a-table-column title="操作" :width="220">
            <template #cell="{ record }">
              <span v-if="frozen && String(record.status).toLowerCase() !== 'disabled'" class="pt__muted">冻结时只读</span>
              <a-space v-else-if="String(record.status).toLowerCase() !== 'disabled'" :size="4">
                <a-button v-if="['pending', 'failed'].includes(String(record.status).toLowerCase())" type="text" size="small" @click="openEdit(record)">修改重提</a-button>
                <a-button
                  v-if="!record.is_default && String(record.status).toLowerCase() === 'verified'"
                  type="text"
                  size="small"
                  @click="setDefault(record)"
                >
                  设为默认
                </a-button>
                <a-button type="text" size="small" status="danger" @click="disable(record)">停用</a-button>
              </a-space>
              <span v-else class="pt__muted">已停用</span>
            </template>
          </a-table-column>
        </template>
      </a-table>
      <p v-if="rows.length && !active.length" class="pt__muted" style="margin-top: 12px">全部账户已停用，可重新添加。</p>
    </div>
  </a-spin>

  <a-modal v-model:visible="visible" :title="editing ? '修改收款账户' : '添加收款账户'" :width="520" ok-text="提交" :on-before-ok="onSave" :ok-loading="saving" unmount-on-close>
    <a-alert v-if="formError" type="error" style="margin-bottom: 16px">{{ formError }}</a-alert>
    <a-form ref="formRef" :model="form" :rules="rules" layout="vertical">
      <a-form-item label="户名" :extra="isEnt ? '企业名称，不能修改' : '实名姓名，不能修改'">
        <a-input :model-value="subject" disabled />
      </a-form-item>
      <a-form-item label="账户类型">
        <a-input :model-value="isEnt ? '对公账户' : '个人银行卡'" disabled />
      </a-form-item>
      <a-form-item field="bank_name" label="开户行与支行">
        <a-input v-model="form.bank_name" placeholder="如：招商银行北京分行朝阳支行" :max-length="100" />
      </a-form-item>
      <a-form-item field="account_no" label="账号">
        <a-input v-model="form.account_no" class="st-num" :max-length="40" placeholder="银行账号" />
      </a-form-item>
      <a-form-item field="confirm" label="确认账号">
        <a-input v-model="form.confirm" class="st-num" :max-length="40" placeholder="再次输入账号" @paste.prevent />
      </a-form-item>
      <p class="pt__muted">保存后仅显示账号尾号。{{ editing ? '修改会重新核验，冷却期重新计算。' : '提交后可在「核验记录」查看依据和进度。' }}</p>
    </a-form>
  </a-modal>
  <SensitiveConsentModal v-model:visible="consentVisible" scene="payout" @agreed="onConsented" />
</template>

<style scoped>
.pt { padding: 18px 20px; }
.pt__head { display: flex; align-items: center; justify-content: space-between; margin-bottom: 8px; }
.pt__desc { margin: 0 0 16px; font-size: 12px; color: var(--st-text-3); }
.pt__muted { font-size: 12px; color: var(--st-text-3); }
.pt__warn { font-size: 12px; color: var(--st-warning); }
.pt__fail { font-size: 12px; color: var(--st-danger); margin-top: 2px; }
</style>
