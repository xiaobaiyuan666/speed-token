<script setup lang="ts">
/**
 * 「开票信息」：买入方的开票资料（财务人工开票，此处只收集资料）。
 * 接口：GET/PUT /api/console/account/invoice-profile（未填过返回 null；PUT 整体覆盖）。校验与后端 invoiceProfile.normalize 一致。
 * 实名通过后，没填过开票信息时按实名带出抬头、税号（GET …/invoice-profile/kyc-default），可改；改了与实名不一致时提示（不拦）。
 * 嵌在钱包「账单与发票」页签里（BillsTab），保存后发 saved 让账单页刷新抬头。
 */
import { useOperator } from '@/composables/operator'
import { computed, onMounted, reactive, ref } from 'vue'
import { Message, type FormInstance } from '@arco-design/web-vue'
import { getInvoiceKYCDefault, getInvoiceProfile, putInvoiceProfile, type InvoiceKYCDefault, type InvoiceProfile } from '@/api/console/account'
import { formatTime } from '@/utils/format'
import { errMsg } from '@/views/public/Login/helpers'
import { EMAIL_RE } from './validators'

const emit = defineEmits<{ saved: [p: InvoiceProfile] }>()
const loading = ref(true)
const saving = ref(false)
const formRef = ref<FormInstance>()
const formError = ref('')
const updatedAt = ref<string | null>(null)
const form = reactive<InvoiceProfile>({ title: '', tax_no: '', address: '', phone: '', bank_name: '', bank_account: '', email: '' })
const kycDef = ref<InvoiceKYCDefault | null>(null)
const prefilled = ref(false)
/** 保存后后端按哈希比出的不一致（老的企业实名没有代码明文时，税号只能靠它） */
const serverMismatch = ref<string[]>([])

const squash = (s: string) => s.replace(/\s+/g, '')
const titleDiff = computed(() => !!kycDef.value && !!form.title.trim() && squash(form.title) !== squash(kycDef.value.title))
const taxDiff = computed(() => {
  const d = kycDef.value
  const t = squash(form.tax_no).toUpperCase()
  if (!d || d.kind !== 'enterprise' || !t) return false
  if (d.tax_no) return t !== d.tax_no
  if (d.tax_no_tail && !t.endsWith(d.tax_no_tail.toUpperCase())) return true
  return serverMismatch.value.includes('tax_no') && !dirtyTax.value
})
const savedTax = ref('')
const dirtyTax = computed(() => squash(form.tax_no).toUpperCase() !== savedTax.value)

type Cb = (e?: string) => void
const opt = (re: RegExp, msg: string) => ({ validator: (v: string | undefined, cb: Cb) => (!v || re.test(v.trim()) ? cb() : cb(msg)) })
const rules = {
  title: [
    {
      validator: (v: string | undefined, cb: Cb) => {
        const n = [...(v ?? '').trim()].length
        return n === 0 ? cb('请填写发票抬头') : n < 2 || n > 100 ? cb('发票抬头 2–100 字') : cb()
      },
    },
  ],
  tax_no: [opt(/^[0-9A-Za-z]{15,20}$/, '税号为 15–20 位数字或大写字母')],
  phone: [opt(/^[0-9+() -]{5,30}$/, '电话格式不对')],
  bank_account: [opt(/^[0-9][0-9 -]{5,38}[0-9]$/, '银行账号格式不对')],
  email: [opt(EMAIL_RE, '收票邮箱格式不对')],
}

function fill(p: InvoiceProfile | null) {
  const { kyc_mismatch: mm, ...rest } = p ?? ({} as Partial<InvoiceProfile>)
  Object.assign(form, { title: '', tax_no: '', address: '', phone: '', bank_name: '', bank_account: '', email: '' }, rest)
  updatedAt.value = p?.updated_at ?? null
  serverMismatch.value = mm ?? []
  savedTax.value = squash(form.tax_no).toUpperCase()
  prefilled.value = false
  // 从没填过：按实名带出抬头、税号
  if (!p && kycDef.value) {
    form.title = kycDef.value.title
    form.tax_no = kycDef.value.tax_no
    prefilled.value = true
  }
}

async function load() {
  loading.value = true
  try {
    const [p, d] = await Promise.all([getInvoiceProfile({ silent: true }), getInvoiceKYCDefault({ silent: true }).catch(() => null)])
    kycDef.value = d
    fill(p)
  } catch (e) {
    Message.error(errMsg(e, '开票信息加载失败'))
  } finally {
    loading.value = false
  }
}
onMounted(load)

async function save() {
  formError.value = ''
  const err = await formRef.value?.validate()
  if (err) return
  saving.value = true
  try {
    const { updated_at: _skip, kyc_mismatch: _mm, ...body } = form
    void _skip
    void _mm
    const p = await putInvoiceProfile({ ...body, tax_no: body.tax_no.trim().toUpperCase() }, { silent: true })
    fill(p)
    Message.success('开票信息已保存')
    emit('saved', p)
  } catch (e) {
    formError.value = errMsg(e, '保存失败，请稍后再试')
  } finally {
    saving.value = false
  }
}
/** 对账单 / 账单抬头、开票方都是运营主体（系统设置 operator_entity） */
const { operator } = useOperator()
</script>

<template>
  <a-spin :loading="loading" style="width: 100%">
    <div class="st-card inv">
      <div class="st-section-title">开票信息</div>
      <p class="inv__desc">
        用于平台向你开具发票，按月汇总开具。开票方：{{ operator.name }}。
        <span v-if="updatedAt">上次保存 {{ formatTime(updatedAt) }}。</span>
      </p>
      <a-alert v-if="formError" type="error" style="margin-bottom: 16px; max-width: 640px">{{ formError }}</a-alert>
      <a-alert v-if="prefilled" type="info" style="margin-bottom: 16px; max-width: 640px">
        已按{{ kycDef?.kind === 'enterprise' ? '企业' : '个人' }}实名带出发票抬头{{ kycDef?.tax_no ? '和税号' : '' }}，可以修改，保存后生效。
        <template v-if="kycDef?.kind === 'enterprise' && !kycDef?.tax_no">税号请按营业执照填写（实名证件号尾号 {{ kycDef?.tax_no_tail }}）。</template>
      </a-alert>
      <a-form ref="formRef" :model="form" :rules="rules" layout="vertical" class="inv__form" @submit="save">
        <a-form-item field="title" label="发票抬头" required>
          <a-input v-model="form.title" placeholder="企业全称或个人姓名" :max-length="100" />
          <template v-if="titleDiff" #extra><span class="inv__diff">与实名主体「{{ kycDef?.title }}」不一致，平台按这里填的开票，请确认无误</span></template>
        </a-form-item>
        <a-form-item field="tax_no" label="税号">
          <a-input v-model="form.tax_no" class="st-num" :max-length="20" />
          <template #extra>
            <span v-if="taxDiff" class="inv__diff">与企业实名的统一社会信用代码不一致，请确认无误</span>
            <span v-else>企业开专票、普票必填；个人可不填</span>
          </template>
        </a-form-item>
        <a-row :gutter="16">
          <a-col :span="14">
            <a-form-item field="address" label="地址">
              <a-input v-model="form.address" :max-length="200" />
            </a-form-item>
          </a-col>
          <a-col :span="10">
            <a-form-item field="phone" label="电话">
              <a-input v-model="form.phone" :max-length="30" />
            </a-form-item>
          </a-col>
        </a-row>
        <a-row :gutter="16">
          <a-col :span="14">
            <a-form-item field="bank_name" label="开户行">
              <a-input v-model="form.bank_name" :max-length="100" />
            </a-form-item>
          </a-col>
          <a-col :span="10">
            <a-form-item field="bank_account" label="银行账号">
              <a-input v-model="form.bank_account" class="st-num" :max-length="40" />
            </a-form-item>
          </a-col>
        </a-row>
        <a-form-item field="email" label="收票邮箱" extra="电子发票发送到这里">
          <a-input v-model="form.email" :max-length="120" />
        </a-form-item>
        <a-space>
          <a-button type="primary" html-type="submit" :loading="saving">保存</a-button>
          <a-button :disabled="saving" @click="load">撤销修改</a-button>
        </a-space>
      </a-form>
    </div>
  </a-spin>
</template>

<style scoped>
.inv { padding: 18px 20px; }
.inv__desc { margin: 0 0 16px; font-size: 12px; color: var(--st-text-3); }
.inv__form { max-width: 640px; }
.inv__diff { color: var(--st-warning); }
</style>
