<script setup lang="ts">
/**
 * 结算申请审核抽屉（720px）：卖家与收款账户、对账单拆解、发票核验（四个核对项全勾才可通过）、
 * 风险检查（关联交易与集中度为锁定时结论；未结争议、欠款、违约认定为审核时再查）、审核记录、审核意见。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import {
  approveSettlementRequest,
  getAdminStatement,
  rejectSettlementRequest,
  returnSettlementInvoice,
  reverifySettlementInvoice,
  type AdminSettlementRequest,
  type AdminStatement,
} from '@/api/admin/settlements'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import { fourEyesText, INVOICE_STATE, KYC_TYPE, ppmPercent, STATEMENT_STATUS, toastErr, up } from '../admin2/helpers'
import FileLink from '../admin2/FileLink.vue'
import LabelTag from '../admin2/LabelTag.vue'

const props = defineProps<{ visible: boolean; req: AdminSettlementRequest | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; changed: [AdminSettlementRequest] }>()

const session = useAdminSessionStore()
const stmts = ref<AdminStatement[]>([])
const stmtLoading = ref(false)
const checks = reactive({ seller: false, buyer: false, amount: false, tax: false })
const opinion = ref('')
const opinionError = ref('')
const busy = ref<'' | 'approve' | 'reject' | 'return' | 'reverify'>('')

watch(
  () => [props.visible, props.req?.id],
  async () => {
    if (!props.visible || !props.req) return
    // 系统查验一致的发票，四个核对项系统已经比过，预先勾上（财务仍可取消）
    const matched = props.req.invoice?.verify_outcome === 'matched'
    Object.assign(checks, { seller: matched, buyer: matched, amount: matched, tax: matched })
    opinion.value = ''
    opinionError.value = ''
    stmts.value = []
    const ids = (props.req.statements ?? []).map((s) => s.id)
    if (!ids.length) return
    stmtLoading.value = true
    try {
      // 逐张读单条（GET /api/admin/statements/{id}）；一张读失败不影响其他
      const rs = await Promise.allSettled(ids.map((id) => getAdminStatement(id, undefined, { silent: true })))
      stmts.value = rs.flatMap((r) => (r.status === 'fulfilled' ? [r.value] : []))
    } catch {
      stmts.value = []
    } finally {
      stmtLoading.value = false
    }
  },
  { immediate: true },
)

const VOUCHER_TYPE: Record<string, string> = { individual: '个人卖家结算凭证' }
/** 单管理员模式或首审与复核是同一人时，审核记录合并为一条 */
const mergedReview = computed(() => !!props.req?.second_reviewer_id && (session.singleAdmin || props.req.second_reviewer_id === props.req.reviewer_id))
const needsInvoice = computed(() => !props.req?.voucher_type || props.req.voucher_type === 'enterprise_invoice')
const allChecked = computed(() => !needsInvoice.value || (checks.seller && checks.buyer && checks.amount && checks.tax))
const risky = computed(() => {
  const rc = props.req?.risk_checks
  return !!rc && (rc.open_disputes > 0 || rc.debt_micros > 0 || rc.investigation || (rc.po_overdue_micros ?? 0) > 0)
})
const isReviewing = computed(() => props.req?.status === 'reviewing')
/** 我做的首审、且四眼规则生效（单管理员模式下首审人可以自己复核） */
const selfFirst = computed(() => !!props.req?.awaiting_second_review && session.blockedBySelf(props.req.reviewer_id))
/** 系统查过、但不是「查验一致」（服务不可用、需人工核对、卖家申请人工查验）：通过时要勾「已人工查验」并写结果 */
const needManualCheck = computed(() => !!props.req?.invoice?.verify_outcome && props.req.invoice.verify_outcome !== 'matched' && !props.req.reviewer_id)
const VERIFY_COLOR: Record<string, string> = { matched: 'green', mismatched: 'red', void: 'red', red: 'red', not_found: 'red', unavailable: 'orange', unchecked: 'orange' }

/** 风险项逐条列出，并给审核意见模板（点一下填进审核意见） */
const riskTemplates = computed(() => {
  const rc = props.req?.risk_checks
  const out: { label: string; text: string }[] = []
  if (!rc) return out
  if (rc.open_disputes > 0) {
    out.push({ label: '未结争议：同意先付', text: `卖家有 ${rc.open_disputes} 笔未结争议，涉及金额小、与本期结算明细无关，争议结果另行冲正，同意本期结算。` })
    out.push({ label: '未结争议：先驳回', text: `卖家有 ${rc.open_disputes} 笔未结争议，等争议结案后再申请结算。` })
  }
  if (rc.debt_micros > 0) out.push({ label: '欠款：先抵扣', text: '卖家有欠款未抵扣，请先补足欠款或等下期对账单自动抵扣后再申请。' })
  if (rc.investigation) out.push({ label: '违约认定：暂缓', text: '卖家有进行中的违约认定，认定结束前暂不结算。' })
  if ((rc.po_overdue_micros ?? 0) > 0) out.push({ label: '采购逾期：同意并跟进', text: '申请在平台采购款逾期前发起，同意本期结算；逾期款已通知卖家按期结清，财务跟进。' })
  return out
})
function useTemplate(t: string) {
  opinion.value = opinion.value.trim() ? `${opinion.value.trim()}\n${t}` : t
  opinionError.value = ''
}

async function reverify() {
  if (!props.req) return
  busy.value = 'reverify'
  try {
    const r = await reverifySettlementInvoice(props.req.id, { silent: true })
    Message.success(r.status === 'invoice_pending' ? '重新查验不一致，已退回发票' : `重新查验完成：${r.invoice?.verify_outcome_text ?? '已更新'}`)
    emit('changed', r)
  } catch (e) {
    toastErr(e)
  } finally {
    busy.value = ''
  }
}

const invoiceAmountMismatch = computed(() => !!props.req?.invoice && props.req.invoice.amount_micros !== props.req.amount_micros)

function lockRisk(s: AdminStatement) {
  const lc = s.lock_check
  const related = lc?.related_party?.hit_entries ?? 0
  const conc = lc?.concentration
  return {
    related,
    concText: conc ? `最大单一买家 ${ppmPercent(conc.max_buyer_ppm)}，阈值 ${ppmPercent(conc.threshold_ppm)}；前三名 ${ppmPercent(conc.top3_ppm)}，阈值 ${ppmPercent(conc.top3_threshold_ppm)}` : '无记录',
    reviewed: !!conc?.reviewed || s.concentration_reviewed,
  }
}

async function act(kind: 'approve' | 'reject' | 'return') {
  if (!props.req) return
  const text = opinion.value.trim()
  if ((kind === 'reject' || kind === 'return') && !text) {
    opinionError.value = kind === 'reject' ? '驳回必须填写审核意见' : '退回发票必须填写原因'
    return
  }
  if (kind === 'approve' && risky.value && !text) {
    opinionError.value = '带风险项通过时必须填写审核意见'
    return
  }
  if (kind === 'approve' && needManualCheck.value && !text) {
    opinionError.value = '系统没有查验一致这张发票：请到国税平台人工查验，把查验结果写在审核意见里'
    return
  }
  busy.value = kind
  try {
    let r: AdminSettlementRequest
    // 发票没查验一致时「已查验并通过」一次提交（已人工查验 + 查验结果 + 通过）
    if (kind === 'approve') r = await approveSettlementRequest(props.req.id, { note: text || undefined, manual_checked: needManualCheck.value ? true : undefined }, { silent: true })
    else if (kind === 'reject') r = await rejectSettlementRequest(props.req.id, { reason: text }, { silent: true })
    else r = await returnSettlementInvoice(props.req.id, { reason: text }, { silent: true })
    Message.success(
      kind === 'approve'
        ? r.status === 'approved'
          ? '审核通过，进入待付款'
          : fourEyesText('首审通过：金额超过大额阈值，等待第二名财务或超管复核', '首审通过：金额超过大额阈值，请再核对一次')
        : kind === 'reject'
          ? '已驳回，金额退回卖家可用'
          : '已退回发票，申请回到「待开票」',
    )
    emit('changed', r)
  } catch (e) {
    opinionError.value = ''
    toastErr(e)
  } finally {
    busy.value = ''
  }
}
</script>

<template>
  <a-drawer :mask-closable="false" :visible="visible" width="min(760px, 100vw)" unmount-on-close @cancel="emit('update:visible', false)">
    <template #title>
      <div class="rv-title">
        <span>结算申请 <span v-if="req" class="st-num">{{ req.request_no }}</span></span>
        <StatusTag v-if="req" kind="settlement" :value="up(req.status)" :second-review="req.awaiting_second_review" />
        <a-tag v-if="req?.auto_rule" color="arcoblue" size="small">系统初审</a-tag>
      </div>
    </template>
    <template v-if="req">
      <a-alert v-if="req.auto_review_note && req.status === 'reviewing'" type="warning" class="rv-auto">
        转人工审核原因：{{ req.auto_review_note }}
      </a-alert>
      <a-alert v-else-if="req.auto_rule && req.status === 'approved'" type="info" class="rv-auto">
        系统初审已通过。
        <a-tooltip :content="`金额低于${fourEyesText('两人复核线', '复核线')}、发票查验一致、无风险项、非首次结算`"><icon-question-circle /></a-tooltip>
      </a-alert>
      <div class="st-section-title">卖家与收款账户</div>
      <div class="rv-line">
        <strong>{{ req.seller_name || req.seller_id }}</strong> · {{ KYC_TYPE[req.seller_kyc_type ?? 'none'] }}实名
        <span class="rv-sub">{{ req.seller_id }}</span>
      </div>
      <div class="rv-line">
        收款账户：{{ req.payout_account.bank_name || '—' }} ****{{ req.payout_account.account_no_tail || '' }}
        （{{ req.payout_account.account_kind === 'personal' ? '个人同名卡' : '对公' }}，户名 {{ req.payout_account.holder_name || '—' }}
        <template v-if="req.seller_name && req.payout_account.holder_name">
          <span v-if="req.seller_name.replace(/\s+/g, '') === req.payout_account.holder_name.replace(/\s+/g, '')" class="rv-ok">与主体一致 ✓</span>
          <span v-else class="rv-bad">与主体不一致</span>
        </template>）
      </div>

      <div class="st-section-title">对账单</div>
      <a-spin :loading="stmtLoading" class="rv-block">
        <div v-for="s in req.statements ?? []" :key="s.id" class="rv-stmt">
          <template v-for="full in [stmts.find((x) => x.id === s.id)]" :key="s.id + 'f'">
            <div class="rv-stmt__head">
              <span class="st-num">{{ s.statement_no }}</span>
              <span>· 成交期 {{ full ? `${full.period_start} ~ ${full.period_end}` : s.period }}</span>
              <LabelTag v-if="full" :map="STATEMENT_STATUS" :value="full.status" />
              <span class="rv-right">本期应结 <Money :value="s.payable_micros" /></span>
            </div>
            <div v-if="full" class="rv-stmt__grid">
              <span>成交额 <Money :value="full.gross_total_micros" trim /></span>
              <span>平台服务费 <Money :value="-full.platform_fee_total_micros" trim /></span>
              <span>验真调用收入 <Money :value="full.probe_total_micros" trim /></span>
              <span>冲正扣减 <Money :value="full.reversal_total_micros + full.reversal_external_total_micros" trim /></span>
              <span>调整 <Money :value="full.adjustment_total_micros" trim /></span>
              <span>已转入余额 <Money :value="-full.transferred_amount_micros" trim /></span>
              <span>欠款抵扣 <Money :value="-full.debt_offset_micros" trim /></span>
              <span>上期尾差 <Money :value="full.carry_in_micros" trim /></span>
              <span>尾差滚入下期 <Money :value="full.rounding_carry_micros" trim /></span>
            </div>
          </template>
        </div>
        <div class="rv-total">申请金额 <Money :value="req.amount_micros" /></div>
      </a-spin>

      <template v-if="needsInvoice">
        <div class="st-section-title">发票核验 <LabelTag :map="INVOICE_STATE" :value="req.invoice_state" /></div>
        <div v-if="req.invoice" class="rv-block">
          <div class="rv-verify">
            <span>系统查验：</span>
            <a-tag v-if="req.invoice.verify_outcome" :color="VERIFY_COLOR[req.invoice.verify_outcome]" size="small">{{ req.invoice.verify_outcome_text }}</a-tag>
            <span v-else class="rv-sub">没有查验（开关关着或没接查验渠道），请人工查验</span>
            <span v-if="req.invoice.verify_note" class="rv-sub">{{ req.invoice.verify_note }}</span>
            <span v-if="req.invoice.checked_at" class="rv-sub">{{ formatTime(req.invoice.checked_at) }} · {{ req.invoice.verify_provider }}</span>
            <a-button v-if="isReviewing" size="mini" :loading="busy === 'reverify'" @click="reverify">重新查验</a-button>
          </div>
          <a-alert v-if="req.invoice.recheck_requested_at" type="warning" class="rv-auto">
            卖家对系统退回申请了人工查验：{{ req.invoice.recheck_reason }}（{{ formatTime(req.invoice.recheck_requested_at) }}）
          </a-alert>
          <a-collapse v-if="(req.invoice.checks ?? []).length > 1" :bordered="false" class="rv-checklog">
            <a-collapse-item header="查验记录" key="c">
              <div v-for="c in req.invoice.checks" :key="c.id" class="rv-sub">
                {{ formatTime(c.created_at) }} · {{ c.outcome_text }}{{ c.reasons.length ? `：${c.reasons.join('；')}` : '' }}{{ c.actor ? '（财务重新查验）' : '' }}
              </div>
            </a-collapse-item>
          </a-collapse>
          <a-descriptions :column="3" size="small" bordered>
            <a-descriptions-item label="发票"><FileLink :file-key="req.invoice.file_key" :file-keys="req.invoice.file_keys" text="发票预览" /></a-descriptions-item>
            <a-descriptions-item label="发票号码"><span class="st-num">{{ req.invoice.invoice_no || '—' }}</span></a-descriptions-item>
            <a-descriptions-item label="开票日期">{{ req.invoice.invoice_date || '—' }}</a-descriptions-item>
            <a-descriptions-item label="价税合计" :span="2">
              <Money :value="req.invoice.amount_micros" />
              <span v-if="invoiceAmountMismatch" class="rv-bad">与申请金额不一致</span>
            </a-descriptions-item>
            <a-descriptions-item label="税额">
              <Money v-if="req.invoice.tax_micros !== null && req.invoice.tax_micros !== undefined" :value="req.invoice.tax_micros" />
              <span v-else>—</span>
            </a-descriptions-item>
          </a-descriptions>
          <div v-if="isReviewing" class="rv-checks">
            <span class="rv-sub">核对项：</span>
            <a-checkbox v-model="checks.seller">销售方名称与卖家主体一致</a-checkbox>
            <a-checkbox v-model="checks.buyer">购买方为平台主体</a-checkbox>
            <a-checkbox v-model="checks.amount">金额等于申请金额</a-checkbox>
            <a-checkbox v-model="checks.tax">{{ needManualCheck ? '已人工查验（查验结果写在审核意见里）' : '已在税务平台查验' }}</a-checkbox>
          </div>
        </div>
        <div v-else class="rv-sub">{{ req.invoice_return_reason ? `发票已退回：${req.invoice_return_reason}` : '卖家尚未上传发票' }}</div>
      </template>
      <template v-else>
        <div class="st-section-title">结算凭证</div>
        <div v-if="VOUCHER_TYPE[req.voucher_type ?? '']" class="rv-sub">{{ VOUCHER_TYPE[req.voucher_type ?? ''] }}</div>
      </template>

      <div class="st-section-title">风险检查</div>
      <ul class="rv-risk">
        <template v-for="s in stmts" :key="'r' + s.id">
          <li :class="lockRisk(s).related > 0 ? 'bad' : 'ok'">
            {{ lockRisk(s).related > 0 ? '✗' : '✓' }} 关联交易：{{ lockRisk(s).related > 0 ? `命中 ${lockRisk(s).related} 笔` : '本期无命中' }}（{{ s.statement_no }} 锁定时结论）
          </li>
          <li class="ok">✓ 单一买家占比：{{ lockRisk(s).concText }}{{ lockRisk(s).reviewed ? '（已复核放行）' : '' }}（锁定时结论）</li>
        </template>
        <li v-if="!stmts.length && !stmtLoading" class="muted">对账单锁定时结论未取到</li>
        <template v-if="req.risk_checks">
          <li :class="req.risk_checks.open_disputes > 0 ? 'bad' : 'ok'">{{ req.risk_checks.open_disputes > 0 ? '✗' : '✓' }} 未结争议：{{ req.risk_checks.open_disputes }} 笔</li>
          <li :class="req.risk_checks.debt_micros > 0 ? 'bad' : 'ok'">
            {{ req.risk_checks.debt_micros > 0 ? '✗' : '✓' }} 卖家欠款：<template v-if="req.risk_checks.debt_micros > 0"><Money :value="req.risk_checks.debt_micros" /></template><template v-else>无</template>
          </li>
          <li :class="req.risk_checks.investigation ? 'bad' : 'ok'">{{ req.risk_checks.investigation ? '✗ 违约认定：有进行中的违约认定' : '✓ 违约认定：无' }}</li>
          <li :class="(req.risk_checks.po_overdue_micros ?? 0) > 0 ? 'bad' : 'ok'">
            {{ (req.risk_checks.po_overdue_micros ?? 0) > 0 ? '✗' : '✓' }} 平台采购逾期未付：<template v-if="(req.risk_checks.po_overdue_micros ?? 0) > 0"><Money :value="req.risk_checks.po_overdue_micros!" />（申请是逾期前发起的，通过要写审核意见）</template><template v-else>无</template>
          </li>
        </template>
      </ul>

      <div v-if="riskTemplates.length && isReviewing" class="rv-tpl">
        <span class="rv-sub">意见模板：</span>
        <a-button v-for="t in riskTemplates" :key="t.label" size="mini" @click="useTemplate(t.text)">{{ t.label }}</a-button>
      </div>

      <div class="st-section-title">审核记录</div>
      <a-timeline class="rv-block">
        <a-timeline-item :label="formatTime(req.created_at)">卖家提交申请</a-timeline-item>
        <a-timeline-item v-if="req.invoice" :label="formatTime(req.invoice.created_at)">上传发票 {{ req.invoice.invoice_no }}</a-timeline-item>
        <a-timeline-item v-if="req.invoice_return_reason" dot-color="red">发票被退回：{{ req.invoice_return_reason }}</a-timeline-item>
        <a-timeline-item v-if="req.auto_rule && req.reviewed_at" :label="formatTime(req.reviewed_at)" dot-color="arcoblue">系统初审通过</a-timeline-item>
        <a-timeline-item v-if="req.reviewer_id && mergedReview" :label="formatTime(req.reviewed_at)">
          审核通过 · {{ req.reviewer_name || '平台' }}{{ req.review_note ? `：${req.review_note}` : '' }}
        </a-timeline-item>
        <a-timeline-item v-else-if="req.reviewer_id" :label="formatTime(req.reviewed_at)">
          首审 {{ req.reviewer_name || '平台' }}{{ req.review_note ? `：${req.review_note}` : '' }}
        </a-timeline-item>
        <a-timeline-item v-if="req.awaiting_second_review" dot-color="orange">{{ fourEyesText('大额申请，待第二名财务或超管复核', '大额申请，待再次核对') }}</a-timeline-item>
        <a-timeline-item v-if="req.second_reviewer_id && !mergedReview">复核 {{ req.second_reviewer_name || '平台' }}</a-timeline-item>
        <a-timeline-item v-if="req.reject_reason" dot-color="red">驳回：{{ req.reject_reason }}</a-timeline-item>
        <a-timeline-item v-if="req.fail_reason" dot-color="red">付款失败：{{ req.fail_reason }}</a-timeline-item>
        <a-timeline-item v-if="req.paid_at" dot-color="green" :label="formatTime(req.paid_at)">
          已付款 · 流水 {{ req.bank_serial }} · {{ req.paid_on }} · 回单 <FileLink :file-key="req.voucher_key" />
        </a-timeline-item>
      </a-timeline>
    </template>

    <template #footer>
      <div v-if="req && isReviewing" class="rv-footer">
        <a-textarea
          v-model="opinion"
          :max-length="500"
          :auto-size="{ minRows: 2, maxRows: 4 }"
          :placeholder="risky ? '审核意见（带风险项通过、驳回、退回发票时必填）' : '审核意见（驳回、退回发票时必填）'"
          :class="{ 'rv-err': opinionError }"
          @input="opinionError = ''"
        />
        <div v-if="opinionError" class="rv-errtext">{{ opinionError }}</div>
        <div class="rv-btns">
          <span v-if="selfFirst" class="rv-sub">首审人不能复核自己审核的单</span>
          <a-button v-if="needsInvoice && req.invoice && !req.awaiting_second_review" :loading="busy === 'return'" @click="act('return')">退回发票</a-button>
          <a-popconfirm content="确认驳回？金额退回卖家可用，对账单可再次申请。" type="warning" @ok="act('reject')">
            <a-button status="danger" :loading="busy === 'reject'">驳回</a-button>
          </a-popconfirm>
          <a-button type="primary" :disabled="!allChecked || selfFirst || (needsInvoice && !req.invoice)" :loading="busy === 'approve'" @click="act('approve')">
            {{ req.awaiting_second_review ? '复核通过' : needManualCheck ? '已查验并通过' : '审核通过' }}
          </a-button>
        </div>
      </div>
      <div v-else class="rv-btns"><a-button @click="emit('update:visible', false)">关闭</a-button></div>
    </template>
  </a-drawer>
</template>

<style scoped>
.rv-title { display: flex; align-items: center; gap: 12px; }
.rv-line { margin: 4px 0; color: var(--st-text-1); }
.rv-sub { font-size: 12px; color: var(--st-text-3); margin-left: 6px; }
.rv-ok { color: var(--st-success); margin-left: 4px; }
.rv-bad { color: var(--st-danger); margin-left: 6px; }
.rv-block { display: block; margin-bottom: 4px; }
.rv-stmt { border: 1px solid var(--st-table-line); border-radius: 6px; padding: 10px 12px; margin-bottom: 8px; }
.rv-stmt__head { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.rv-right { margin-left: auto; }
.rv-stmt__grid { display: grid; grid-template-columns: repeat(3, 1fr); gap: 4px 12px; margin-top: 8px; font-size: 12px; color: var(--st-text-2); }
.rv-total { text-align: right; font-weight: 600; }
.rv-checks { display: flex; flex-wrap: wrap; gap: 8px 16px; margin-top: 10px; align-items: center; }
.rv-risk { list-style: none; padding: 0; margin: 0; line-height: 1.9; }
.rv-risk .ok { color: var(--st-success); }
.rv-risk .bad { color: var(--st-danger); }
.rv-risk .muted { color: var(--st-text-3); }
.rv-footer { display: flex; flex-direction: column; gap: 8px; }
.rv-btns { display: flex; justify-content: flex-end; align-items: center; gap: 8px; }
.rv-errtext { color: var(--st-danger); font-size: 12px; }
:deep(.rv-err.arco-textarea-wrapper) { border-color: var(--st-danger); }
.st-section-title { margin-top: 16px; display: flex; align-items: center; gap: 8px; }
.rv-auto { margin-bottom: 8px; }
.rv-verify { display: flex; flex-wrap: wrap; align-items: center; gap: 6px; margin-bottom: 8px; }
.rv-checklog { margin-bottom: 8px; }
.rv-tpl { display: flex; flex-wrap: wrap; gap: 6px; align-items: center; margin-top: 8px; }
</style>
