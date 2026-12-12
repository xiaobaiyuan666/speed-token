<script setup lang="ts">
/**
 * 页签「对账单」：列表、详情抽屉、确认、提异议、整单转入余额、下载逐笔明细 CSV。
 */
import { downloadFile } from '@/utils/download'
import { computed, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import EmptyState from '@/components/EmptyState.vue'
import { newIdempotencyKey } from '@/api/http'
import { createIncomeTransfer } from '@/api/console/wallet'
import { useSessionStore } from '@/stores/session'
import {
  confirmStatement,
  disputeStatement,
  lateDisputeStatement,
  statementEntriesCSVURL,
  listStatements,
  getSettlePrefs,
  type AfterLockCode,
  type Statement,
  type StatementStatusCode,
} from '@/api/console/sell-statements'
import { listPayoutAccounts, type PayoutAccount } from '@/api/console/payout'
import { formatTime, microToYuan } from '@/utils/format'
import StatementDrawer from './StatementDrawer.vue'
import EvidenceUpload from '../Disputes/EvidenceUpload.vue'
import type { UploadedFile } from '@/api/console/files'
import { errMsg, PAID_VIA_LABEL, upper } from './helpers'

const props = defineProps<{ individual: boolean; openId?: string | null }>()
const session = useSessionStore()
const emit = defineEmits<{ (e: 'changed'): void; (e: 'request', ids: string[]): void }>()

const STATUS_OPTIONS: { label: string; value: StatementStatusCode }[] = [
  { label: '待确认', value: 'pending_confirm' },
  { label: '已确认', value: 'confirmed' },
  { label: '有异议', value: 'disputed' },
  { label: '已锁定', value: 'locked' },
  { label: '已结清', value: 'paid' },
]

const filter = reactive<{ status: StatementStatusCode | '' }>({ status: '' })
const page = reactive({ page: 1, pageSize: 20 })
const loading = ref(false)
const loadError = ref('')
const items = ref<Statement[]>([])
const total = ref(0)

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const r = await listStatements({ page: page.page, page_size: page.pageSize, status: filter.status || undefined }, { silent: true })
    items.value = r.items ?? []
    total.value = r.total
  } catch (e) {
    loadError.value = errMsg(e, '对账单加载失败')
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

const adjustOf = (s: Statement) => s.probe_total_micros - s.reversal_total_micros + s.adjustment_total_micros + s.reversal_external_total_micros

// ---- 抽屉 ----
const drawer = reactive({ visible: false, id: null as string | null, version: 0 })
function openDrawer(id: string) {
  drawer.id = id
  drawer.visible = true
}
watch(
  () => props.openId,
  (id) => {
    if (id) openDrawer(id)
  },
  { immediate: true },
)

async function afterChange() {
  drawer.version++
  await load()
  emit('changed')
}

// ---- 确认（「确认并结算」：确认时选好锁定后系统怎么做，配合系统往下走） ----
const confirm = reactive({
  visible: false,
  target: null as Statement | null,
  afterLock: 'none' as AfterLockCode,
  accountId: '' as string,
  remember: true,
  saving: false,
})
const payoutOptions = ref<PayoutAccount[]>([])
async function doConfirm(s: Statement) {
  confirm.target = s
  confirm.afterLock = props.individual ? 'transfer' : 'settle'
  confirm.accountId = ''
  confirm.remember = true
  confirm.visible = true
  try {
    const [prefs, accs] = await Promise.all([getSettlePrefs({ silent: true }), listPayoutAccounts({ silent: true })])
    payoutOptions.value = (accs.items ?? []).filter((a) => a.status !== 'disabled' && a.status !== 'failed')
    if (prefs.updated_at) {
      confirm.afterLock = props.individual && prefs.after_lock === 'settle' ? 'transfer' : prefs.after_lock
      confirm.accountId = prefs.payout_account_id ?? ''
    }
  } catch {
    payoutOptions.value = []
  }
}
const chosenAccount = computed(() =>
  confirm.accountId ? payoutOptions.value.find((a) => a.id === confirm.accountId) : payoutOptions.value.find((a) => a.is_default),
)
async function submitConfirm() {
  if (!confirm.target) return
  confirm.saving = true
  try {
    await confirmStatement(
      confirm.target.id,
      { after_lock: confirm.afterLock, payout_account_id: confirm.afterLock === 'settle' && confirm.accountId ? confirm.accountId : undefined, remember: confirm.remember },
      { silent: true },
    )
    Message.success(
      confirm.afterLock === 'settle'
        ? '已确认。系统检查锁定后会自动申请结算，并提醒你上传发票'
        : confirm.afterLock === 'transfer'
          ? '已确认。系统检查锁定后会自动整单转入余额'
          : '已确认，系统检查后锁定',
    )
    confirm.visible = false
    await afterChange()
  } catch (e) {
    Message.error(errMsg(e))
  } finally {
    confirm.saving = false
  }
}

// ---- 提异议 ----
// late = 对系统「视为确认」的对账单在期限内提异议（不改对账单状态，财务核实后更正计入下期）
const dispute = reactive({ visible: false, target: null as Statement | null, note: '', files: [] as UploadedFile[], tried: false, saving: false, late: false })
function openLateDispute(s: Statement) {
  openDispute(s)
  dispute.late = true
}
function openDispute(s: Statement) {
  dispute.late = false
  dispute.target = s
  dispute.note = ''
  dispute.files = []
  dispute.tried = false
  dispute.visible = true
}
const disputeError = computed(() => {
  const n = dispute.note.trim()
  if (!n) return '请填写异议说明'
  if (n.length < 5) return '说明至少 5 个字，写清楚哪一项金额有问题'
  return ''
})
async function submitDispute() {
  dispute.tried = true
  if (disputeError.value || !dispute.target) return
  dispute.saving = true
  try {
    const body = { note: dispute.note.trim(), attachments: dispute.files.map((f) => f.key) }
    if (dispute.late) {
      await lateDisputeStatement(dispute.target.id, body, { silent: true })
      Message.success('已提交异议，财务核实后会把差额计入下一期对账单，结果站内信通知你')
    } else {
      await disputeStatement(dispute.target.id, body, { silent: true })
      Message.success('已提交异议，财务处理后对账单回到「待确认」')
    }
    dispute.visible = false
    await afterChange()
  } catch (e) {
    Message.error(errMsg(e))
  } finally {
    dispute.saving = false
  }
}

// ---- 整单转入余额 ----
const transfer = reactive({ visible: false, target: null as Statement | null, key: '', saving: false })
function openTransfer(s: Statement) {
  transfer.target = s
  transfer.key = newIdempotencyKey()
  transfer.visible = true
}
async function submitTransfer() {
  if (!transfer.target) return
  transfer.saving = true
  try {
    const r = await createIncomeTransfer({ mode: 'statement', statement_id: transfer.target.id }, transfer.key, { silent: true })
    if (r.status === 'pending_review') {
      Message.info({ content: '已提交，复核中：本次转入需人工复核后到账，结果会发站内信通知', duration: 5000 })
    } else {
      Message.success(`已转入 ¥${microToYuan(r.amount_micros)}，对账单已结清`)
    }
    transfer.visible = false
    void session.refreshWallet()
    await afterChange()
  } catch (e) {
    Message.error(errMsg(e))
  } finally {
    transfer.saving = false
  }
}

// ---- 下载逐笔明细（服务端生成 CSV，UTF-8 BOM、不限条数；经 utils/download 带 Cookie 下载，出错弹提示不存错误体） ----
const downloading = ref('')
async function downloadCsv(s: Statement) {
  downloading.value = s.id
  try {
    await downloadFile(statementEntriesCSVURL(s.id), `${s.statement_no}-明细.csv`)
  } finally {
    downloading.value = ''
  }
}

defineExpose({ reload: load })
void load()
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
      :scroll="{ x: 1380 }"
      :pagination="{ current: page.page, pageSize: page.pageSize, total, showTotal: true, showPageSize: true }"
      @page-change="(p: number) => { page.page = p; load() }"
      @page-size-change="(s: number) => { page.pageSize = s; page.page = 1; load() }"
    >
      <template #empty>
        <EmptyState title="还没有对账单" description="每月出上月的对账单，出单后会发站内信提醒你确认" compact />
      </template>
      <template #columns>
        <a-table-column title="对账单号" :width="200">
          <template #cell="{ record }">
            <a-link class="st-num" @click="openDrawer(record.id)">{{ record.statement_no }}</a-link>
          </template>
        </a-table-column>
        <a-table-column title="成交期间" :width="190">
          <template #cell="{ record }">{{ record.period_start }} ~ {{ record.period_end }}</template>
        </a-table-column>
        <a-table-column title="成交额" align="right" :width="110">
          <template #cell="{ record }"><Money :value="record.gross_total_micros" /></template>
        </a-table-column>
        <a-table-column title="平台服务费" align="right" :width="110">
          <template #cell="{ record }"><Money :value="-record.platform_fee_total_micros" /></template>
        </a-table-column>
        <a-table-column align="right" :width="100">
          <template #title>
            调整
            <a-tooltip content="验真补偿 − 冲正扣减 + 返还、补偿与调整；悬停金额查看构成">
              <icon-question-circle class="tab-q" />
            </a-tooltip>
          </template>
          <template #cell="{ record }">
            <a-tooltip>
              <template #content>
                <div>验真补偿 ¥{{ microToYuan(record.probe_total_micros, 6) }}</div>
                <div>冲正扣减 −¥{{ microToYuan(record.reversal_total_micros, 6) }}</div>
                <div>返还、赔付与调整 ¥{{ microToYuan(record.adjustment_total_micros, 6) }}</div>
                <div v-if="record.reversal_external_total_micros">保证金或欠款承担（加回） ¥{{ microToYuan(record.reversal_external_total_micros, 6) }}</div>
              </template>
              <span><Money :value="adjustOf(record)" :tooltip="false" /></span>
            </a-tooltip>
          </template>
        </a-table-column>
        <a-table-column title="已转入余额" align="right" :width="110">
          <template #cell="{ record }"><Money :value="-record.transferred_amount_micros" /></template>
        </a-table-column>
        <a-table-column title="本期应结" align="right" :width="110">
          <template #cell="{ record }"><Money class="tab-strong" :value="record.payable_amount_micros" /></template>
        </a-table-column>
        <a-table-column title="状态" :width="150">
          <template #cell="{ record }">
            <StatusTag kind="statement" :value="upper(record.status)" />
            <div v-if="record.status === 'paid' && record.paid_via" class="tab-sub">{{ PAID_VIA_LABEL[record.paid_via] }}</div>
            <div v-else-if="record.settlement_request_id" class="tab-sub">已发起结算申请</div>
            <div v-else-if="record.after_lock === 'settle' && !record.after_lock_done" class="tab-sub">锁定后自动申请结算</div>
            <div v-else-if="record.after_lock === 'transfer' && !record.after_lock_done" class="tab-sub">锁定后自动转入余额</div>
            <div v-if="record.status === 'pending_confirm' && record.deemed_deadline" class="tab-sub tab-warn">{{ formatTime(record.deemed_deadline, 'MM-DD HH:mm') }} 前不确认也不提异议，按协议视为确认</div>
            <div v-if="record.deemed_confirmed_at" class="tab-sub">系统视为确认<template v-if="record.can_late_dispute">，{{ formatTime(record.late_dispute_until, 'MM-DD HH:mm') }} 前仍可提异议</template></div>
            <div v-if="record.late_dispute" class="tab-sub">
              {{ record.late_dispute.status === 'pending' ? '异议已提交，等财务核实' : record.late_dispute.status === 'corrected' ? '异议属实，已更正计入下期' : '异议已处理：维持原单' }}
            </div>
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="300" fixed="right">
          <template #cell="{ record }">
            <a-space wrap :size="4">
              <a-link @click="openDrawer(record.id)">查看</a-link>
              <a-link :loading="downloading === record.id" @click="downloadCsv(record)">明细 CSV</a-link>
              <template v-if="record.status === 'pending_confirm'">
                <a-link @click="doConfirm(record)">{{ individual ? '确认' : '确认并结算' }}</a-link>
                <a-link status="warning" @click="openDispute(record)">提异议</a-link>
              </template>
              <a-link v-if="record.can_late_dispute" status="warning" @click="openLateDispute(record)">提异议</a-link>
              <a-link v-if="record.can_transfer" @click="openTransfer(record)">整单转入余额</a-link>
              <a-link v-if="record.can_request && !individual" @click="emit('request', [record.id])">发起结算申请</a-link>
            </a-space>
          </template>
        </a-table-column>
      </template>
    </a-table>

    <StatementDrawer
      v-model:visible="drawer.visible"
      :statement-id="drawer.id"
      :individual="individual"
      :version="drawer.version"
      @confirm="doConfirm"
      @dispute="openDispute"
      @transfer="openTransfer"
      @request="(s) => emit('request', [s.id])"
      @download="downloadCsv"
    />

    <a-modal
      v-model:visible="confirm.visible"
      :title="individual ? '确认对账单' : '确认并结算'"
      :width="560"
      :mask-closable="false"
      :ok-loading="confirm.saving"
      ok-text="确认无误"
      unmount-on-close
      @before-ok="(done: (v: boolean) => void) => { submitConfirm().finally(() => done(false)) }"
    >
      <p class="tab-p">
        确认对账单 {{ confirm.target?.statement_no }}（本期应结 ¥{{ microToYuan(confirm.target?.payable_amount_micros ?? 0) }}）无误？
        确认后系统检查锁定，锁定后金额不再变化。
      </p>
      <a-form :model="confirm" layout="vertical">
        <a-form-item label="锁定后">
          <a-radio-group v-model="confirm.afterLock" direction="vertical">
            <a-radio value="settle" :disabled="individual">
              自动申请结算<span v-if="individual" class="tab-sub">（个人卖家暂不支持提现到银行卡）</span>
            </a-radio>
            <a-radio value="transfer">自动整单转入余额（即时到账，只能在平台内消费）</a-radio>
            <a-radio value="none">都不，我自己来</a-radio>
          </a-radio-group>
        </a-form-item>
        <a-form-item v-if="confirm.afterLock === 'settle'" label="收款账户">
          <a-select v-model="confirm.accountId" placeholder="用默认收款账户" allow-clear>
            <a-option v-for="a in payoutOptions" :key="a.id" :value="a.id">
              {{ a.bank_name }} ****{{ a.account_no_tail }}{{ a.is_default ? '（默认）' : '' }}{{ a.usable ? '' : a.status === 'pending' ? ' · 核验中' : ' · 冷却中' }}
            </a-option>
          </a-select>
          <div class="tab-sub">
            <template v-if="!payoutOptions.length">还没有收款账户：先在「收款账户」里添加，核验和 3 天冷却期走完后系统自动申请。</template>
            <template v-else-if="chosenAccount && !chosenAccount.usable">这个账户还不能收款（{{ chosenAccount.status === 'pending' ? '等核验' : '冷却期内' }}），可用后系统自动申请。</template>
            <template v-else>金额不足最低结算金额时自动累积到下期；申请后系统提醒你上传发票，发票系统查验通过后进入审核。</template>
          </div>
        </a-form-item>
        <a-checkbox v-model="confirm.remember">记住我的选择，下个月确认时默认这样</a-checkbox>
      </a-form>
    </a-modal>

    <a-modal
      v-model:visible="dispute.visible"
      title="对账单提异议"
      :width="520"
      :mask-closable="false"
      :ok-loading="dispute.saving"
      ok-text="提交异议"
      unmount-on-close
      @before-ok="(done: (v: boolean) => void) => { submitDispute().finally(() => done(false)) }"
    >
      <p v-if="dispute.late" class="tab-p">
        对账单 {{ dispute.target?.statement_no }}（{{ dispute.target?.period }}）已按《卖家服务协议》视为确认。现在提异议不影响这张对账单的锁定和结算，
        财务核实属实的，差额调账后计入下一期对账单；处理结果站内信通知你。
      </p>
      <p v-else class="tab-p">对账单 {{ dispute.target?.statement_no }}（{{ dispute.target?.period }}）。提交后状态变「有异议」，财务处理后回到「待确认」。</p>
      <a-form :model="dispute" layout="vertical">
        <a-form-item label="异议说明" required :validate-status="dispute.tried && disputeError ? 'error' : undefined" :help="dispute.tried && disputeError ? disputeError : undefined">
          <a-textarea v-model="dispute.note" :max-length="2000" show-word-limit :auto-size="{ minRows: 4, maxRows: 8 }" placeholder="写清楚哪一项金额、哪个挂牌或哪天的收入有问题，以及你的依据" />
        </a-form-item>
        <a-form-item label="附件（可选）">
          <EvidenceUpload v-model="dispute.files" />
        </a-form-item>
      </a-form>
    </a-modal>

    <a-modal
      v-model:visible="transfer.visible"
      title="整单转入余额"
      :width="520"
      :mask-closable="false"
      :ok-loading="transfer.saving"
      ok-text="确认转入"
      unmount-on-close
      @before-ok="(done: (v: boolean) => void) => { submitTransfer().finally(() => done(false)) }"
    >
      <div class="tab-row">
        <span>对账单</span><span class="st-num">{{ transfer.target?.statement_no }}</span>
      </div>
      <div class="tab-row">
        <span>转入金额（本期应结）</span><Money class="tab-big" :value="transfer.target?.payable_amount_micros ?? null" />
      </div>
      <ul class="tab-notes">
        <li>即时到账充值余额，转入后只能用于平台内消费</li>
        <li>转入不可撤销，转入的金额不能退款、不能再结算；对账单变「已结清」，付款方式记「转入余额」</li>
        <li>平台服务费已在成交时扣除，转入不再收费</li>
      </ul>
    </a-modal>
  </div>
</template>

<style scoped>
.tab-filter { display: flex; gap: 12px; margin-bottom: 12px; align-items: center; }
.tab-filter__btns { margin-left: auto; display: flex; gap: 8px; }
.tab-alert { margin-bottom: 12px; }
.tab-q { color: var(--st-text-3); cursor: help; }
.tab-strong { font-weight: 600; }
.tab-sub { font-size: 12px; color: var(--st-text-3); margin-top: 2px; }
.tab-warn { color: rgb(var(--orange-6)); }
.tab-p { margin: 0 0 12px; color: var(--st-text-2); }
.tab-row { display: flex; justify-content: space-between; align-items: baseline; padding: 6px 0; }
.tab-big { font-size: 20px; font-weight: 600; }
.tab-notes { margin: 12px 0 0; padding-left: 18px; color: var(--st-text-3); font-size: 12px; line-height: 20px; }
</style>
