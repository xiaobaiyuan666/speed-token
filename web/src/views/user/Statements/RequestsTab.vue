<script setup lang="ts">
/**
 * 页签「结算申请」：申请记录、上传发票、取消、查看打款信息、查看驳回 / 失败 / 退票原因。
 * 状态流转：待开票 →（上传发票）待审核 →（财务通过）待付款 →（登记付款）已付款；驳回 / 取消后金额回到「可用」。
 */
import { h, reactive, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import { openContact } from '@/composables/contact'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import EmptyState from '@/components/EmptyState.vue'
import {
  cancelSettlementRequest,
  listSettlementRequests,
  recheckSettlementInvoice,
  uploadSettlementInvoice,
  type SettlementRequest,
  type SettlementStatusCode,
} from '@/api/console/sell-statements'
import { formatTime, microToYuan } from '@/utils/format'
import InvoiceFields from './InvoiceFields.vue'
import { checkInvoice, emptyInvoice, errMsg, INVOICE_STATE, upper, type InvoiceValue } from './helpers'

const emit = defineEmits<{ (e: 'changed'): void; (e: 'open-statement', id: string): void }>()
/** 待办直达：/sell/statements?tab=requests&invoice=sr_… 打开这张申请的上传发票弹窗 */
const props = defineProps<{ openInvoiceId?: string | null }>()

const STATUS_OPTIONS: { label: string; value: SettlementStatusCode }[] = [
  { label: '待开票', value: 'invoice_pending' },
  { label: '待审核', value: 'reviewing' },
  { label: '待付款', value: 'approved' },
  { label: '已付款', value: 'done' },
  { label: '已驳回', value: 'rejected' },
  { label: '付款失败', value: 'failed' },
  { label: '已取消', value: 'canceled' },
]

const filter = reactive<{ status: SettlementStatusCode | '' }>({ status: '' })
const page = reactive({ page: 1, pageSize: 20 })
const loading = ref(false)
const loadError = ref('')
const items = ref<SettlementRequest[]>([])
const total = ref(0)

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const r = await listSettlementRequests({ page: page.page, page_size: page.pageSize, status: filter.status || undefined }, { silent: true })
    items.value = r.items ?? []
    total.value = r.total
  } catch (e) {
    loadError.value = errMsg(e, '结算申请加载失败')
  } finally {
    loading.value = false
  }
}
function search() {
  page.page = 1
  void load()
}
function reset() {
  filter.status = ''
  search()
}

const canCancel = (r: SettlementRequest) => r.status === 'invoice_pending' || r.status === 'reviewing'

function doCancel(r: SettlementRequest) {
  Modal.warning({
    title: '取消结算申请',
    content: `取消 ${r.request_no}（¥${microToYuan(r.amount_micros)}）后，金额回到「可用」，对账单回到「已锁定」，可以重新发起。确认取消？`,
    hideCancel: false,
    okText: '确认取消',
    cancelText: '再想想',
    onBeforeOk: async () => {
      try {
        await cancelSettlementRequest(r.id, { silent: true })
        Message.success('已取消，金额已回到「可用」')
        await load()
        emit('changed')
        return true
      } catch (e) {
        Message.error(errMsg(e))
        return false
      }
    },
  })
}

// ---- 上传发票 ----
const inv = reactive({ visible: false, target: null as SettlementRequest | null, value: emptyInvoice() as InvoiceValue, tried: false, saving: false })
function openInvoice(r: SettlementRequest) {
  inv.target = r
  inv.value = emptyInvoice(r.amount_micros)
  inv.tried = false
  inv.visible = true
}
async function submitInvoice() {
  inv.tried = true
  if (!inv.target) return
  const c = checkInvoice(inv.value, inv.target.amount_micros)
  if (c.problems.length) return
  inv.saving = true
  try {
    const r = await uploadSettlementInvoice(
      inv.target.id,
      {
        file_key: inv.value.fileKey,
        file_keys: inv.value.files.map((f) => f.key),
        invoice_no: inv.value.invoiceNo.replace(/\s/g, '').toUpperCase(),
        invoice_date: inv.value.invoiceDate,
        amount_micros: c.totalMicros,
        tax_micros: c.taxMicros,
      },
      { silent: true },
    )
    Message.success(
      r.status === 'invoice_pending'
        ? '发票没通过系统查验，已退回：请看退回原因，重新开具或申请人工查验'
        : r.invoice?.verify_outcome === 'matched'
          ? '发票已上传并通过系统查验，等待审核'
          : '发票已上传，等待财务审核',
    )
    inv.visible = false
    await load()
    emit('changed')
  } catch (e) {
    Message.error(errMsg(e))
  } finally {
    inv.saving = false
  }
}

// ---- 打款信息 / 原因 ----
function showPaid(r: SettlementRequest) {
  Modal.info({
    title: `打款信息 ${r.request_no}`,
    content: () =>
      h(
        'div',
        { style: 'line-height: 26px' },
        [
          `金额：¥${microToYuan(r.amount_micros)}`,
          `收款账户：${r.payout_account.bank_name} ****${r.payout_account.account_no_tail}（${r.payout_account.holder_name}）`,
          `付款日期：${r.paid_on ?? '—'}`,
          `银行流水号：${r.bank_serial ?? '—'}`,
        ]
          .map((t) => h('div', t))
          .concat(
            r.voucher_url
              ? [h('div', [h('a', { href: r.voucher_url, target: '_blank', rel: 'noopener', style: 'color: var(--st-primary-active)' }, '下载打款回单')])]
              : [h('div', { style: 'color: var(--st-text-3)' }, `打款回单：财务登记的回单编号 ${r.voucher_key ?? '—'}（未上传回单文件）`), h('a', { style: 'color: var(--st-primary-active); cursor: pointer', onClick: () => openContact({ topic: 'settlement', objectRef: r.id, draft: '请提供这笔结算的打款回单文件。' }) }, '联系平台要回单')],
          ),
      ),
  })
}

// ---- 认为系统查验结果有误时申请人工查验 ----
const recheck = reactive({ visible: false, target: null as SettlementRequest | null, reason: '', saving: false, err: '' })
function openRecheck(r: SettlementRequest) {
  Object.assign(recheck, { visible: true, target: r, reason: '', saving: false, err: '' })
}
async function submitRecheck() {
  if (!recheck.target) return
  if (recheck.reason.trim().length < 4) {
    recheck.err = '请写明你认为查验结果有误的原因（至少 4 个字）'
    return
  }
  recheck.saving = true
  try {
    await recheckSettlementInvoice(recheck.target.id, recheck.reason.trim(), { silent: true })
    Message.success('已申请人工查验，财务会人工核对这张发票')
    recheck.visible = false
    await load()
    emit('changed')
  } catch (e) {
    Message.error(errMsg(e))
  } finally {
    recheck.saving = false
  }
}

/** 待办直达：先在当前页找，找不到再按「待开票」查一页 */
async function openFromTodo(id: string) {
  let r = items.value.find((x) => x.id === id)
  if (!r) {
    try {
      r = (await listSettlementRequests({ status: 'invoice_pending', page_size: 50 }, { silent: true })).items?.find((x) => x.id === id)
    } catch {
      r = undefined
    }
  }
  if (r && r.status === 'invoice_pending') openInvoice(r)
  else if (r) Message.info(`结算申请 ${r.request_no} 已不在待开票状态`)
}

defineExpose({ reload: load })
void load().then(() => {
  if (props.openInvoiceId) void openFromTodo(props.openInvoiceId)
})
watch(
  () => props.openInvoiceId,
  (id, old) => {
    if (id && id !== old) void openFromTodo(id)
  },
)
</script>

<template>
  <div>
    <div class="tab-filter">
      <a-select v-model="filter.status" placeholder="全部状态" allow-clear style="width: 160px" @change="search">
        <a-option v-for="o in STATUS_OPTIONS" :key="o.value" :value="o.value">{{ o.label }}</a-option>
      </a-select>
      <div class="tab-filter__btns">
        <a-button type="primary" @click="search">查询</a-button>
        <a-button @click="reset">重置</a-button>
      </div>
    </div>
    <a-alert v-if="loadError" type="error" class="tab-alert">{{ loadError }} <a-link @click="load">重试</a-link></a-alert>
    <a-table
      :data="items"
      :loading="loading"
      row-key="id"
      :scroll="{ x: 1320 }"
      :pagination="{ current: page.page, pageSize: page.pageSize, total, showTotal: true, showPageSize: true }"
      @page-change="(p: number) => { page.page = p; load() }"
      @page-size-change="(s: number) => { page.pageSize = s; page.page = 1; load() }"
    >
      <template #empty>
        <EmptyState title="还没有结算申请" description="对账单锁定后，可以发起结算申请（企业卖家）或整单转入余额" compact />
      </template>
      <template #columns>
        <a-table-column title="申请时间" :width="170">
          <template #cell="{ record }">{{ formatTime(record.created_at, 'YYYY-MM-DD HH:mm') }}</template>
        </a-table-column>
        <a-table-column title="申请单号" :width="230">
          <template #cell="{ record }"><span class="st-num">{{ record.request_no }}</span></template>
        </a-table-column>
        <a-table-column title="对账单" :width="190">
          <template #cell="{ record }">
            <div v-for="s in record.statements" :key="s.id">
              <a-link class="st-num" @click="emit('open-statement', s.id)">{{ s.period }}</a-link>
            </div>
          </template>
        </a-table-column>
        <a-table-column title="金额" align="right" :width="110">
          <template #cell="{ record }"><Money :value="record.amount_micros" /></template>
        </a-table-column>
        <a-table-column title="收款账户" :width="180">
          <template #cell="{ record }">
            {{ record.payout_account?.bank_name }} <span class="st-num">****{{ record.payout_account?.account_no_tail }}</span>
          </template>
        </a-table-column>
        <a-table-column title="发票" :width="100">
          <template #cell="{ record }">
            <a-tooltip v-if="record.invoice_state === 'returned' && (record.invoice_return_reason || record.invoice?.return_reason)" :content="`退回原因：${record.invoice_return_reason || record.invoice?.return_reason}`">
              <a-tag size="small" class="st-tag" :class="`st-tag--${INVOICE_STATE.returned.color}`">{{ INVOICE_STATE.returned.label }}</a-tag>
            </a-tooltip>
            <a-tag v-else size="small" class="st-tag" :class="`st-tag--${(INVOICE_STATE[record.invoice_state] ?? INVOICE_STATE.none).color}`">
              {{ (INVOICE_STATE[record.invoice_state] ?? INVOICE_STATE.none).label }}
            </a-tag>
          </template>
        </a-table-column>
        <a-table-column title="状态" :width="150">
          <template #cell="{ record }">
            <StatusTag kind="settlement" :value="upper(record.status)" :second-review="record.awaiting_second_review" />
            <div v-if="record.status === 'rejected' && record.reject_reason" class="tab-sub tab-sub--danger">{{ record.reject_reason }}</div>
            <div v-else-if="record.status === 'failed' && record.fail_reason" class="tab-sub tab-sub--danger">{{ record.fail_reason }}</div>
            <div v-else-if="record.status === 'invoice_pending' && record.invoice_return_reason" class="tab-sub tab-sub--danger">发票被退回：{{ record.invoice_return_reason }}</div>
            <div v-if="record.status === 'invoice_pending' && record.invoice_deadline" class="tab-sub">{{ formatTime(record.invoice_deadline, 'MM-DD HH:mm') }} 前上传</div>
            <div v-if="record.status === 'reviewing' && record.invoice?.verify_outcome === 'matched'" class="tab-sub">发票已通过系统查验</div>
            <div v-else-if="record.status === 'reviewing' && record.invoice?.recheck_requested_at" class="tab-sub">已申请人工查验，等财务核对</div>
            <div v-if="record.auto_rule && (record.status === 'approved' || record.status === 'done')" class="tab-sub">系统初审通过</div>
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="190" fixed="right">
          <template #cell="{ record }">
            <a-space :size="4" wrap>
              <a-link v-if="record.status === 'invoice_pending'" @click="openInvoice(record)">上传发票</a-link>
              <a-link v-if="record.can_recheck" @click="openRecheck(record)">申请人工查验</a-link>
              <a-link v-if="canCancel(record)" status="danger" @click="doCancel(record)">取消</a-link>
              <a-link v-if="record.status === 'done'" @click="showPaid(record)">打款信息</a-link>
              <a-popover v-if="record.status === 'rejected' || record.status === 'failed'" trigger="click">
                <a-link>查看原因</a-link>
                <template #content>
                  <div class="tab-reason">
                    {{ record.status === 'rejected' ? '驳回原因' : '付款失败原因' }}：{{ record.reject_reason || record.fail_reason || '—' }}
                    <div v-if="record.status === 'failed'" class="tab-sub">请核对并更正收款账户，财务会重新付款。</div>
                    <div v-else class="tab-sub">金额已回到「可用」，对账单回到「已锁定」，可以重新发起。</div>
                  </div>
                </template>
              </a-popover>
            </a-space>
          </template>
        </a-table-column>
      </template>
    </a-table>

    <a-modal
      v-model:visible="inv.visible"
      title="上传发票"
      :width="520"
      :mask-closable="false"
      :ok-loading="inv.saving"
      ok-text="提交"
      unmount-on-close
      @before-ok="(done: (v: boolean) => void) => { submitInvoice().finally(() => done(false)) }"
    >
      <p class="tab-p">
        申请单 {{ inv.target?.request_no }}，价税合计必须等于申请金额 <Money :value="inv.target?.amount_micros ?? null" />；号码、日期、税额都要填。
      </p>
      <a-alert v-if="inv.target?.invoice_return_reason" type="warning" class="tab-alert">上次发票被退回：{{ inv.target.invoice_return_reason }}</a-alert>
      <InvoiceFields v-model="inv.value" :amount-text="`¥${microToYuan(inv.target?.amount_micros ?? 0)}`" :amount-micros="inv.target?.amount_micros" :show-errors="inv.tried" />
    </a-modal>
    <a-modal
      v-model:visible="recheck.visible"
      title="申请人工查验"
      :width="520"
      :mask-closable="false"
      :ok-loading="recheck.saving"
      ok-text="提交"
      unmount-on-close
      @before-ok="(done: (v: boolean) => void) => { submitRecheck().finally(() => done(false)) }"
    >
      <p class="tab-p">
        系统查验结果：{{ recheck.target?.returned_invoice?.verify_note || recheck.target?.invoice_return_reason }}。
        如果你确认这张发票没问题（例如刚开具、税务系统还没同步），可以申请财务人工查验；如果确实开错了，请重新开具后上传。
      </p>
      <a-textarea v-model="recheck.reason" :max-length="500" :auto-size="{ minRows: 3, maxRows: 6 }" placeholder="写明你认为查验结果有误的原因" @input="recheck.err = ''" />
      <div v-if="recheck.err" class="tab-sub tab-sub--danger">{{ recheck.err }}</div>
    </a-modal>
  </div>
</template>

<style scoped>
.tab-filter { display: flex; gap: 12px; margin-bottom: 12px; align-items: center; }
.tab-filter__btns { margin-left: auto; display: flex; gap: 8px; }
.tab-alert { margin-bottom: 12px; }
.tab-sub { font-size: 12px; color: var(--st-text-3); margin-top: 2px; }
.tab-sub--danger { color: var(--st-danger); }
.tab-p { margin: 0 0 12px; color: var(--st-text-2); }
.tab-err { margin-top: 8px; font-size: 12px; color: var(--st-danger); }
.tab-reason { max-width: 320px; }
</style>
