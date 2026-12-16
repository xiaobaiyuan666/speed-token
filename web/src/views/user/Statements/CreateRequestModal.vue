<script setup lang="ts">
/**
 * 发起结算申请弹窗（宽 560px）。
 * 只列「已锁定」且未被其他结算申请占用的对账单（can_request）；收款账户只列已验证且不在冷却期内的（usable）。
 * 企业可现在上传发票，也可提交后再传；提交未传发票 → 待开票，传了 → 待审核。
 */
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import EmptyState from '@/components/EmptyState.vue'
import {
  createSettlementRequest,
  listStatements,
  uploadSettlementInvoice,
  type Statement,
} from '@/api/console/sell-statements'
import { listPayoutAccounts, type PayoutAccount } from '@/api/console/payout'
import { isApiError } from '@/api/errors'
import { formatTime, microToYuan } from '@/utils/format'
import InvoiceFields from './InvoiceFields.vue'
import { checkInvoice, createTotalFollower, emptyInvoice, errMsg, type InvoiceValue } from './helpers'

const props = defineProps<{ visible: boolean; personal: boolean; preselect?: string[]; settleMinMicros?: number | null }>()
const emit = defineEmits<{
  (e: 'update:visible', v: boolean): void
  (e: 'done'): void
  (e: 'manage-payout'): void
}>()

/** 最低结算金额：父组件从 GET /sell/eligibility 的 settle_min_micros 传入，读不到按默认 100 元；最终以服务端校验为准 */
const settleMin = computed(() => props.settleMinMicros ?? 100_000_000)

const loading = ref(false)
const loadError = ref('')
const statements = ref<Statement[]>([])
const accounts = ref<PayoutAccount[]>([])
const selected = ref<string[]>([])
const payoutId = ref('')
const invoice = ref<InvoiceValue>(emptyInvoice())
const invoiceTried = ref(false)
const submitting = ref(false)
const tried = ref(false)

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const [st, pa] = await Promise.all([
      listStatements({ status: 'locked', page_size: 100 }, { silent: true }),
      listPayoutAccounts({ silent: true }),
    ])
    statements.value = (st.items ?? []).filter((s) => s.can_request)
    accounts.value = (pa.items ?? []).filter((a) => a.status !== 'disabled')
    const pre = (props.preselect ?? []).filter((id) => statements.value.some((s) => s.id === id))
    selected.value = pre.length ? pre : statements.value.map((s) => s.id)
    const usable = usableAccounts.value
    payoutId.value = (usable.find((a) => a.is_default) ?? usable[0])?.id ?? ''
  } catch (e) {
    loadError.value = errMsg(e, '加载失败')
  } finally {
    loading.value = false
  }
}

watch(
  () => props.visible,
  (v) => {
    if (!v) return
    // 弹窗一直挂着：重开时价税合计按当前所选合计重新带出（审查修正：原来第二次打开不再自动填）
    invoice.value = totalFollower.reset(total.value)
    invoiceTried.value = false
    tried.value = false
    void load()
  },
)

const usableAccounts = computed(() => accounts.value.filter((a) => a.usable))
const blockedAccounts = computed(() => accounts.value.filter((a) => !a.usable))
const total = computed(() => statements.value.filter((s) => selected.value.includes(s.id)).reduce((n, s) => n + s.payable_amount_micros, 0))
// 价税合计跟着所选对账单的合计走（卖家改过就不再覆盖）
const totalFollower = createTotalFollower()
watch(total, (t) => {
  invoice.value = totalFollower.follow(invoice.value, t)
}, { immediate: true })
const belowMin = computed(() => selected.value.length > 0 && total.value < settleMin.value)

function accountReason(a: PayoutAccount): string {
  if (a.status === 'pending') return '待验证'
  if (a.status === 'failed') return '验证失败'
  if (a.in_cooldown) return `冷却期至 ${formatTime(a.cooldown_until, 'MM-DD HH:mm')}`
  return '不可用'
}

const errors = computed(() => ({
  statements: selected.value.length ? '' : '请选择对账单',
  payout: payoutId.value ? '' : '请选择收款账户',
}))

async function submit() {
  tried.value = true
  if (errors.value.statements || errors.value.payout) return
  submitting.value = true
  try {
    // 现在就传发票时先当场校验，不对就不提交，免得申请建好了发票却传不上
    const withInvoice = !props.personal && !!invoice.value.fileKey
    const c = checkInvoice(invoice.value, total.value)
    if (withInvoice && c.problems.length) {
      invoiceTried.value = true
      return
    }
    const req = await createSettlementRequest({ statement_ids: selected.value, payout_account_id: payoutId.value }, { silent: true })
    // 大额不再走「第二人复核」那一步，发起时提示一次：这笔会由财务逐笔人工审核后再在网银付款
    const big = req.needs_second_review
    const bigNote = big ? '；金额较大，财务会逐笔人工审核后再在网银付款' : ''
    if (req.status === 'reviewing') {
      Message.success({ content: `结算申请 ${req.request_no} 已提交，等待审核${bigNote}`, duration: big ? 6000 : 3000 })
    } else if (withInvoice) {
      try {
        await uploadSettlementInvoice(
          req.id,
          {
            file_key: invoice.value.fileKey,
            file_keys: invoice.value.files.map((f) => f.key),
            invoice_no: invoice.value.invoiceNo.replace(/\s/g, '').toUpperCase(),
            invoice_date: invoice.value.invoiceDate,
            amount_micros: req.amount_micros,
            tax_micros: c.taxMicros,
          },
          { silent: true },
        )
        Message.success({ content: `结算申请 ${req.request_no} 已提交，发票已上传，等待财务审核${bigNote}`, duration: big ? 6000 : 3000 })
      } catch (e) {
        Message.warning({ content: `结算申请已提交，但发票上传失败：${errMsg(e)}。可在结算申请列表里重新上传`, duration: 6000 })
      }
    } else {
      Message.success({ content: `结算申请 ${req.request_no} 已提交（待开票），请尽快上传发票${bigNote}`, duration: big ? 6000 : 3000 })
    }
    emit('update:visible', false)
    emit('done')
  } catch (e) {
    if (isApiError(e) && e.code === 'individual_settlement_disabled') {
      Message.warning({ content: e.serverMessage || e.message, duration: 6000 })
    } else {
      Message.error({ content: errMsg(e), duration: 5000 })
    }
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <a-modal
    :visible="visible"
    title="发起结算申请"
    :width="560"
    :mask-closable="false"
    unmount-on-close
    @cancel="emit('update:visible', false)"
  >
    <a-spin :loading="loading" class="cr-body">
      <a-alert v-if="loadError" type="error">{{ loadError }} <a-link @click="load">重试</a-link></a-alert>
      <a-form v-else :model="{}" layout="vertical">
        <a-form-item label="选择对账单" required :validate-status="tried && errors.statements ? 'error' : undefined" :help="tried && errors.statements ? errors.statements : undefined">
          <EmptyState
            v-if="!loading && !statements.length"
            compact
            title="没有可申请的对账单"
            description="只有已确认并由财务锁定、且未发起结算申请的对账单可以申请"
          />
          <a-checkbox-group v-else v-model="selected" direction="vertical" class="cr-list">
            <a-checkbox v-for="s in statements" :key="s.id" :value="s.id" class="cr-item">
              <span class="cr-item__no st-num">{{ s.statement_no }}</span>
              <span class="cr-item__period">{{ s.period }}</span>
              <Money class="cr-item__amt" :value="s.payable_amount_micros" />
            </a-checkbox>
          </a-checkbox-group>
        </a-form-item>
        <a-form-item label="申请金额" extra="等于所选对账单「本期应结」合计，不能修改">
          <Money class="cr-total" :value="total" />
          <span v-if="belowMin" class="cr-warn">低于最低结算金额 ¥{{ microToYuan(settleMin, 2) }} 时不能提交，可累积到下期</span>
        </a-form-item>
        <a-form-item label="收款账户" required :validate-status="tried && errors.payout ? 'error' : undefined" :help="tried && errors.payout ? errors.payout : undefined">
          <div class="cr-payout">
            <a-select v-if="usableAccounts.length" v-model="payoutId" placeholder="请选择收款账户">
              <a-option v-for="a in usableAccounts" :key="a.id" :value="a.id">
                {{ a.bank_name }} ****{{ a.account_no_tail }} · {{ a.holder_name }}{{ a.is_default ? '（默认）' : '' }}
              </a-option>
            </a-select>
            <div v-else class="cr-nopayout">没有可用的收款账户（需已验证且不在冷却期内）</div>
            <a-link @click="emit('manage-payout')">{{ usableAccounts.length ? '管理收款账户' : '去添加收款账户' }}</a-link>
          </div>
          <div v-if="blockedAccounts.length" class="cr-blocked">
            暂不可用：
            <span v-for="a in blockedAccounts" :key="a.id">{{ a.bank_name }} ****{{ a.account_no_tail }}（{{ accountReason(a) }}）</span>
          </div>
        </a-form-item>
        <a-alert v-if="personal" type="info">个人结算无需开票，提交后直接进入审核。</a-alert>
        <a-form-item v-else label="发票" extra="可以现在上传，也可以提交后在结算申请列表里上传。票种和开票内容以平台说明为准。">
          <InvoiceFields v-model="invoice" :amount-text="`¥${microToYuan(total)}`" :amount-micros="total" :show-errors="invoiceTried" />
        </a-form-item>
      </a-form>
    </a-spin>
    <template #footer>
      <div class="cr-footer">
        <span class="cr-foot-note">财务审核约 3 个工作日，审核通过后 2 个工作日内付款</span>
        <a-button @click="emit('update:visible', false)">取消</a-button>
        <a-button type="primary" :loading="submitting" :disabled="loading || !statements.length || !usableAccounts.length" @click="submit">提交</a-button>
      </div>
    </template>
  </a-modal>
</template>

<style scoped>
.cr-body { display: block; min-height: 160px; }
.cr-list { width: 100%; border: 1px solid var(--st-table-line); border-radius: var(--st-radius-input); padding: 4px 12px; max-height: 220px; overflow: auto; }
.cr-item { width: 100%; padding: 6px 0; }
.cr-item :deep(.arco-checkbox-label) { display: flex; width: 100%; gap: 12px; align-items: center; }
.cr-item__no { min-width: 0; flex: 1; overflow: hidden; text-overflow: ellipsis; }
.cr-item__period { color: var(--st-text-3); }
.cr-item__amt { margin-left: auto; }
.cr-total { font-size: 18px; font-weight: 600; }
.cr-warn { margin-left: 12px; font-size: 12px; color: var(--st-warning); }
.cr-payout { display: flex; align-items: center; gap: 12px; width: 100%; }
.cr-payout .arco-select-view-single { flex: 1; }
.cr-nopayout { color: var(--st-text-3); }
.cr-blocked { margin-top: 6px; font-size: 12px; color: var(--st-text-3); display: flex; flex-wrap: wrap; gap: 8px; }
.cr-footer { display: flex; align-items: center; gap: 8px; justify-content: flex-end; }
.cr-foot-note { margin-right: auto; font-size: 12px; color: var(--st-text-3); text-align: left; }
</style>
