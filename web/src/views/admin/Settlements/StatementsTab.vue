<script setup lang="ts">
/**
 * 「对账单」页签：生成（补生成）、锁定（先跑关联交易与集中度检查，命中不能锁）、处理异议、剔除并重出、集中度复核。
 * 集中度复核：财务提交结论（可带白名单买卖对），超管复核通过后才能放行锁定；单管理员模式下提交即生效。
 * 卖家确认后系统每分钟跑一遍锁定前检查，全部通过由系统锁定（标「系统自动」）；被拦的留在「已确认」并写明原因，
 *   系统每小时重试；关联交易、暂挂、集中度命中的由财务「去复核」或人工锁定。
 * 勾选多张「已确认」的对账单「批量检查并锁定」，结果逐条显示成功 / 被拦原因，被拦的给「去复核」。
 * 地址栏 ?status=confirmed 预选状态（财务待办直达）。
 * 生成分两步——先「预览」（GET /generate-preview，与生成同一套选单，只读）看会出几张、合计应结、被暂挂排除的金额，
 * 再「确认生成」；预览后改了期间或卖家要重新预览。详情抽屉「下载逐笔明细 CSV」（服务端生成，含买家与支付构成）。
 */
import { downloadFile } from '@/utils/download'
import UserPicker from '@/components/UserPicker.vue'
import { computed, onMounted, reactive, ref } from 'vue'
import { useRoute } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import AutoTag from '@/components/AutoTag.vue'
import dayjs from 'dayjs'
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import CopyText from '@/components/CopyText.vue'
import {
  batchLockStatements,
  decideConcentrationReview,
  adminStatementEntriesCSVURL,
  generateStatements,
  listAdminStatements,
  previewGenerateStatements,
  lockStatement,
  regenerateStatement,
  requestConcentrationReview,
  resolveLateDispute,
  resolveStatementDispute,
  type AdminStatement,
  type AdminStatementStatus,
  type BatchLockItem,
  type GeneratePreview,
  type GenerateResult,
  getAdminStatement,
} from '@/api/admin/settlements'
import { useDrawerId } from '@/utils/drawer-id'
import { queryStr } from '@/utils/route-query'
import { useAdminSessionStore } from '@/stores/admin-session'
import { isApiError } from '@/api/errors'
import { formatTime } from '@/utils/format'
import { fourEyesText, ppmPercent, STATEMENT_STATUS, toastErr } from '../admin2/helpers'
import { usePaged } from '../admin2/usePaged'
import LabelTag from '../admin2/LabelTag.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import FileLink from '../admin2/FileLink.vue'
import { useRowClick } from '@/composables/row-click'
import { useAutoQuery } from '@/composables/auto-query'

const session = useAdminSessionStore()
const isSuper = computed(() => session.role === 'super')

const route = useRoute()
// status 另有 late_disputed（视为确认后卖家又提了异议、待财务处理），财务待办直达
type StatusFilter = AdminStatementStatus | 'late_disputed' | ''
const filters = reactive<{ status: StatusFilter; period: string; seller_id: string }>({
  status:
    typeof route.query.status === 'string' && (route.query.status in STATEMENT_STATUS || route.query.status === 'late_disputed')
      ? (route.query.status as StatusFilter)
      : '',
  period: '',
  seller_id: '',
})
const list = usePaged<AdminStatement>((pq) =>
  listAdminStatements({ ...pq, status: filters.status || undefined, period: filters.period || undefined, seller_id: filters.seller_id.trim() || undefined }),
)
const statusOpts = [...Object.entries(STATEMENT_STATUS).map(([value, d]) => ({ value, label: d.label })), { value: 'late_disputed', label: '视为确认后有异议' }]
function reset() {
  Object.assign(filters, { status: '', period: '', seller_id: '' })
  list.reload()
  listQuery.sync()
}

// ---- 生成 ----
const genVisible = ref(false)
const gen = reactive({ period: '', seller_id: '' })
const genLoading = ref(false)
const genResult = ref<GenerateResult | null>(null)
/** 预览结果；为空时停在填表这一步 */
const genPreview = ref<GeneratePreview | null>(null)
/** 预览时用的参数：确认生成用同一组，避免预览后改了参数直接生成 */
const previewedWith = ref({ period: '', seller_id: '' })
function openGenerate() {
  gen.period = dayjs().subtract(1, 'month').format('YYYY-MM')
  gen.seller_id = ''
  genResult.value = null
  genPreview.value = null
  genVisible.value = true
}
const PREVIEW_SKIP: Record<string, string> = { exists: '已有本期对账单', empty: '没有可收录的明细', held_only: '全部暂挂', failed: '计算失败' }
async function doPreview() {
  if (!gen.period) {
    Message.warning('请选择成交期间')
    return false
  }
  genLoading.value = true
  try {
    const q = { period: gen.period, seller_id: gen.seller_id.trim() || undefined }
    genPreview.value = await previewGenerateStatements(q, { silent: true })
    previewedWith.value = { period: q.period, seller_id: q.seller_id ?? '' }
  } catch (e) {
    toastErr(e)
  } finally {
    genLoading.value = false
  }
  return false
}
function backToForm() {
  genPreview.value = null
}
async function doGenerate() {
  if (!genPreview.value) return doPreview()
  gen.period = previewedWith.value.period
  gen.seller_id = previewedWith.value.seller_id
  genLoading.value = true
  try {
    genResult.value = await generateStatements({ period: gen.period, seller_id: gen.seller_id.trim() || undefined }, { silent: true })
    genPreview.value = null
    Message.success(`已生成 ${genResult.value.created_count} 张对账单`)
    list.reload()
  } catch (e) {
    toastErr(e)
  } finally {
    genLoading.value = false
  }
  return false
}

// ---- 详情 ----
const current = ref<AdminStatement | null>(null)
const detail = ref(false)
function openDetail(s: AdminStatement) {
  current.value = s
  detail.value = true
}
// 链接直达 ?id=stm_…：先在当前列表里找，没有就按编号取
async function openDetailById(id: string) {
  try {
    openDetail(list.items.value.find((x) => x.id === id) ?? (await getAdminStatement(id)))
  } catch {
    /* http 已提示 */
  }
}
useDrawerId({ visible: () => detail.value, id: () => current.value?.id, open: openDetailById, prefixes: ['stm_'], active: () => queryStr(route.query.tab) === 'statements' })
// 逐笔明细 CSV 经 utils/download 下载，服务端报错时弹提示，不把错误体存成 .csv
const csvDownloading = ref(false)
async function downloadEntriesCsv() {
  const s = current.value
  if (!s || csvDownloading.value) return
  csvDownloading.value = true
  try {
    await downloadFile(adminStatementEntriesCSVURL(s.id), `${s.statement_no}-明细.csv`)
  } finally {
    csvDownloading.value = false
  }
}

// ---- 锁定 ----
const busyId = ref('')
function lock(s: AdminStatement) {
  Modal.confirm({
    title: `锁定对账单 ${s.statement_no}`,
    content: '锁定前将检查关联交易与买家集中度，未通过的不能锁定。',
    okText: '检查并锁定',
    onBeforeOk: async () => {
      busyId.value = s.id
      try {
        await lockStatement(s.id, { silent: true })
        Message.success('已锁定')
        list.load()
        return true
      } catch (e) {
        toastErr(e)
        list.load()
        // 集中度命中：直接打开复核表单。409 的检查明细在 error.detail（后端同时写进 lock_check，列表刷新后也能看到「暂停锁定」）
        if (isApiError(e) && e.status === 409) {
          const detail = (e.body?.detail ?? null) as AdminStatement['lock_check']
          if (detail?.concentration || /集中度|买家/.test(e.serverMessage)) setTimeout(() => openConc(detail ? { ...s, lock_check: detail } : s), 0)
        }
        return false
      } finally {
        busyId.value = ''
      }
    },
  })
}

// ---- 批量检查并锁定 ----
const selected = ref<string[]>([])
const selectable = (s: AdminStatement) => s.status === 'confirmed' && !concBlocked(s) && !s.pending_concentration_review
const tableData = computed(() => list.items.value.map((x) => ({ ...x, disabled: !selectable(x) })))
const batchBusy = ref(false)
const batchResult = ref<BatchLockItem[] | null>(null)
const batchVisible = ref(false)
async function batchLock() {
  if (!selected.value.length) return
  batchBusy.value = true
  try {
    const r = await batchLockStatements(selected.value, { silent: true })
    batchResult.value = r.items
    batchVisible.value = true
    selected.value = []
    list.load()
  } catch (e) {
    toastErr(e)
  } finally {
    batchBusy.value = false
  }
}
function batchReview(it: BatchLockItem) {
  const s = list.items.value.find((x) => x.id === it.id)
  batchVisible.value = false
  if (s) openConc(it.detail ? { ...s, lock_check: it.detail } : s)
}
/** 系统自动锁定检查拦下的软原因（新卖家免审待抽查；前的欠款等旧记录）：不需要复核，系统每小时重试，财务也可人工锁定 */
const softBlocked = (s: AdminStatement) => (s.status === 'confirmed' && s.lock_check?.blocked && (s.lock_check?.auto_soft_block || s.lock_check?.new_seller_audits) ? (s.lock_check.blocked_reason ?? '') : '')

// ---- 处理异议 ----
const disputeVisible = ref(false)
const disputeDecision = ref<'maintain' | 'regenerate'>('maintain')
function openDispute(s: AdminStatement) {
  current.value = s
  disputeDecision.value = 'maintain'
  disputeVisible.value = true
}
async function doDispute(note: string) {
  if (!current.value) return
  try {
    await resolveStatementDispute(current.value.id, { decision: disputeDecision.value, note }, { silent: true })
    Message.success(disputeDecision.value === 'maintain' ? '已答复：维持原单，回到「待确认」' : '已更正并重新出具，原单作废')
    list.load()
  } catch (e) {
    toastErr(e)
    throw e
  }
}

// ---- 视为确认后的异议 ----
const lateVisible = ref(false)
const lateDecision = ref<'correct' | 'maintain'>('correct')
const lateAdj = ref('')
function openLate(s: AdminStatement) {
  current.value = s
  lateDecision.value = 'correct'
  lateAdj.value = ''
  lateVisible.value = true
}
async function doLate(note: string) {
  if (!current.value) return
  try {
    await resolveLateDispute(current.value.id, { decision: lateDecision.value, note, adjustment_id: lateAdj.value.trim() || undefined }, { silent: true })
    Message.success(lateDecision.value === 'correct' ? '已处理：调账更正，计入下一期对账单' : '已处理：维持原单')
    list.load()
  } catch (e) {
    toastErr(e)
    throw e
  }
}

// ---- 剔除并重出 ----
const regenVisible = ref(false)
function openRegen(s: AdminStatement) {
  current.value = s
  regenVisible.value = true
}
async function doRegen(reason: string) {
  if (!current.value) return
  try {
    await regenerateStatement(current.value.id, { reason }, { silent: true })
    Message.success('已剔除暂挂明细并重新出具，原单作废')
    list.load()
  } catch (e) {
    toastErr(e)
    throw e
  }
}

// ---- 集中度复核 ----
const concVisible = ref(false)
const conc = reactive({ conclusion: '', basis: '', whitelist: false, buyer_id: '' })
const concErrors = reactive<Record<string, string>>({})
const concLoading = ref(false)
function openConc(s: AdminStatement) {
  current.value = s
  Object.assign(conc, { conclusion: '', basis: '', whitelist: false, buyer_id: s.lock_check?.concentration?.max_buyer_id ?? '' })
  Object.keys(concErrors).forEach((k) => delete concErrors[k])
  concVisible.value = true
}
async function submitConc() {
  const s = current.value
  if (!s) return false
  Object.keys(concErrors).forEach((k) => delete concErrors[k])
  if (!conc.conclusion.trim()) concErrors.conclusion = '请填写复核结论'
  if (!conc.basis.trim()) concErrors.basis = '请填写依据'
  if (conc.whitelist && !/^usr_/.test(conc.buyer_id.trim())) concErrors.buyer_id = '请选择买家'
  if (Object.keys(concErrors).length) return false
  concLoading.value = true
  try {
    await requestConcentrationReview(
      s.id,
      {
        conclusion: conc.conclusion.trim(),
        basis: conc.basis.trim(),
        whitelist_pair: conc.whitelist ? { seller_id: s.seller_id, buyer_id: conc.buyer_id.trim() } : undefined,
      },
      { silent: true },
    )
    Message.success(fourEyesText('已提交，等待超管复核', conc.conclusion.trim() ? '复核结论已生效' : '已生效'))
    list.load()
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    concLoading.value = false
  }
}
const concDecideVisible = ref(false)
const concDecision = ref<'approve' | 'reject'>('approve')
function openConcDecide(s: AdminStatement, d: 'approve' | 'reject') {
  current.value = s
  concDecision.value = d
  concDecideVisible.value = true
}
async function doConcDecide(note: string) {
  if (!current.value) return
  try {
    await decideConcentrationReview(current.value.id, { decision: concDecision.value, note: note || undefined }, { silent: true })
    Message.success(concDecision.value === 'approve' ? '复核通过，可以锁定' : '已驳回复核结论')
    list.load()
  } catch (e) {
    toastErr(e)
    throw e
  }
}

const concBlocked = (s: AdminStatement) => {
  const c = s.lock_check?.concentration
  // 已锁定 / 已结清 / 已作废的对账单不再需要集中度复核，不显示「暂停锁定」和「去复核」
  if (!c || c.reviewed || s.concentration_reviewed || ['locked', 'paid', 'voided'].includes(s.status)) return false
  return (c.max_buyer_ppm ?? 0) > (c.threshold_ppm ?? Number.MAX_SAFE_INTEGER) || (c.top3_ppm ?? 0) > (c.top3_threshold_ppm ?? Number.MAX_SAFE_INTEGER)
}
const canRegen = (s: AdminStatement) => !['locked', 'paid', 'voided'].includes(s.status)
const adjustTotal = (s: AdminStatement) =>
  s.adjustment_total_micros + s.reversal_total_micros + s.reversal_external_total_micros - s.transferred_amount_micros - s.debt_offset_micros + s.carry_in_micros

onMounted(() => list.reload())
/** 整行点开详情 */
const rowClick = useRowClick((r: any) => openDetail(r))
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const listQuery = useAutoQuery({ instant: () => [filters.status, filters.period, filters.seller_id], run: () => list.reload() })
</script>

<template>
  <div>
    <div class="sm-bar">
      <a-form :model="filters" layout="inline" class="sm-filter" @submit="listQuery.flush()" @keydown.enter="listQuery.flush()">
        <a-form-item label="状态">
          <a-select v-model="filters.status" :options="statusOpts" allow-clear placeholder="全部" style="width: 120px" />
        </a-form-item>
        <a-form-item label="成交期间">
          <a-month-picker v-model="filters.period" value-format="YYYY-MM" style="width: 130px" />
        </a-form-item>
        <a-form-item label="卖家">
          <UserPicker v-model="filters.seller_id" query-key="seller_id" />
        </a-form-item>
        <a-form-item>
          <a-space>
            <a-button @click="reset">重置</a-button>
          </a-space>
        </a-form-item>
      </a-form>
      <a-space>
        <a-button :disabled="!selected.length" :loading="batchBusy" @click="batchLock">批量检查并锁定{{ selected.length ? `（${selected.length}）` : '' }}</a-button>
        <a-button type="primary" @click="openGenerate"><template #icon><icon-plus /></template>生成对账单</a-button>
      </a-space>
    </div>

    <a-table :row-class="rowClick.rowClass" @row-click="rowClick.onRowClick" size="small"
      v-model:selected-keys="selected"
      row-key="id"
      :row-selection="{ type: 'checkbox', showCheckedAll: true, onlyCurrent: true }"
      :data="tableData"
      :loading="list.loading.value"
      :pagination="list.pager"
      :scroll="{ x: 950 }"
      @page-change="list.onPageChange"
      @page-size-change="list.onPageSizeChange"
    >
      <template #columns>
        <!-- 成交期间并进对账单号一列（1280 宽时一屏放下本期应结与操作） -->
        <a-table-column title="对账单号 / 成交期间" :width="170">
          <template #cell="{ record }">
            <CopyText :text="record.statement_no" />
            <div class="sm-sub">{{ record.period }}</div>
          </template>
        </a-table-column>
        <a-table-column title="卖家" :width="150">
          <template #cell="{ record }">
            <div>{{ record.seller_name || '—' }}</div>
            <CopyText class="sm-sub" :text="record.seller_id" />
          </template>
        </a-table-column>
        <!-- 状态与被拦原因放在金额前：1280 宽时放在后面会被横向滚动藏住 -->
        <a-table-column title="状态" :width="170">
          <template #cell="{ record }">
            <LabelTag :map="STATEMENT_STATUS" :value="record.status" />
            <AutoTag v-if="record.auto_locked" label="卖家已确认的对账单检查全过自动锁定" />
            <AutoTag v-if="record.deemed_confirmed_at" label="对账单逾期未确认视为确认（《卖家服务协议》）" />
            <AutoTag v-if="record.concentration_auto_at" label="沿用近期人工复核结论自动通过" />
            <a-tag v-if="record.late_dispute?.status === 'pending'" size="small" class="st-tag st-tag--orange sm-tag">视为确认后有异议待处理</a-tag>
            <div v-if="softBlocked(record)" class="sm-block">{{ softBlocked(record) }}</div>
            <a-tag v-if="concBlocked(record)" size="small" class="st-tag st-tag--red sm-tag">
              暂停锁定：单一买家占比 {{ ppmPercent(record.lock_check?.concentration?.max_buyer_ppm, 0) }}
            </a-tag>
            <a-tag v-if="(record.lock_check?.related_party?.hit_entries ?? 0) > 0 && record.status !== 'locked'" size="small" class="st-tag st-tag--red sm-tag">关联交易命中</a-tag>
            <a-tag v-if="record.held_entries" size="small" class="st-tag st-tag--orange sm-tag">暂挂 {{ record.held_entries }} 笔</a-tag>
            <a-tag v-if="record.pending_concentration_review" size="small" class="st-tag st-tag--orange sm-tag">{{ fourEyesText('集中度复核待超管', '集中度待复核') }}</a-tag>
          </template>
        </a-table-column>
        <!-- 成交额、平台服务费、调整合成一列 -->
        <a-table-column title="成交额 / 服务费 / 调整" align="right" :width="140">
          <template #cell="{ record }">
            <div><Money :value="record.gross_total_micros" /></div>
            <div class="sm-sub">服务费 <Money :value="record.platform_fee_total_micros" /></div>
            <div class="sm-sub">调整 <Money :value="adjustTotal(record)" signed /></div>
          </template>
        </a-table-column>
        <a-table-column title="本期应结" align="right" :width="110">
          <template #cell="{ record }"><strong><Money :value="record.payable_amount_micros" /></strong></template>
        </a-table-column>
        <a-table-column title="操作" :width="170" fixed="right">
          <template #cell="{ record }">
            <a-space :size="4" wrap>
              <a-button type="text" size="small" @click="openDetail(record)">详情</a-button>
              <!-- 有暂挂明细时锁定必然被拦（后端 409），不再给「锁定」，只留「去复核」「剔除并重出」 -->
              <a-button v-if="record.status === 'confirmed' && !concBlocked(record) && !record.held_entries" type="text" size="small" :loading="busyId === record.id" @click="lock(record)">锁定</a-button>
              <a-button v-if="record.status === 'disputed'" type="text" size="small" @click="openDispute(record)">处理异议</a-button>
              <a-button v-if="record.late_dispute?.status === 'pending'" type="text" size="small" status="warning" @click="openLate(record)">处理确认后异议</a-button>
              <template v-if="record.pending_concentration_review">
                <template v-if="isSuper">
                  <a-button type="text" size="small" @click="openConcDecide(record, 'approve')">复核通过</a-button>
                  <a-button type="text" size="small" status="danger" @click="openConcDecide(record, 'reject')">驳回</a-button>
                </template>
              </template>
              <a-button v-else-if="concBlocked(record) || (record.status === 'confirmed' && record.held_entries)" type="text" size="small" status="warning" @click="openConc(record)">去复核</a-button>
              <a-button v-if="canRegen(record)" type="text" size="small" status="danger" @click="openRegen(record)">剔除并重出</a-button>
            </a-space>
          </template>
        </a-table-column>
      </template>
      <template #empty>
        <EmptyState v-if="list.error.value" title="加载失败"><a-button @click="list.load()">重试</a-button></EmptyState>
        <EmptyState v-else title="没有符合条件的对账单" description="每月 10 日自动生成上月对账单" compact />
      </template>
    </a-table>

    <!-- 生成对账单 -->
    <a-modal :mask-closable="false" v-model:visible="genVisible" title="生成对账单" :width="genPreview ? 900 : 520" unmount-on-close>
      <template v-if="genResult">
        <a-descriptions :column="2" size="small" bordered>
          <a-descriptions-item label="成交期间">{{ genResult.period }}</a-descriptions-item>
          <a-descriptions-item label="涉及卖家">{{ genResult.sellers }}</a-descriptions-item>
          <a-descriptions-item label="新生成">{{ genResult.created_count }} 张</a-descriptions-item>
          <a-descriptions-item label="已存在跳过">{{ genResult.skipped }}</a-descriptions-item>
          <a-descriptions-item label="合计应结"><Money :value="genResult.payable_total_micros" /></a-descriptions-item>
          <a-descriptions-item label="暂停结算明细">{{ genResult.held_entries }} 笔</a-descriptions-item>
          <a-descriptions-item label="失败" :span="2"><span :class="genResult.failures ? 'sm-bad' : ''">{{ genResult.failures }}</span></a-descriptions-item>
        </a-descriptions>
      </template>
      <template v-else-if="genPreview">
        <a-steps :current="2" size="small" class="sm-gen-steps">
          <a-step>选择期间</a-step>
          <a-step>预览</a-step>
          <a-step>生成</a-step>
        </a-steps>
        <a-descriptions :column="3" size="small" bordered>
          <a-descriptions-item label="成交期间">{{ genPreview.period }}<span v-if="previewedWith.seller_id" class="sm-sub">（仅限卖家 {{ genPreview.items[0]?.seller_name || '指定卖家' }}）</span></a-descriptions-item>
          <a-descriptions-item label="将生成">{{ genPreview.statements_count }} 张</a-descriptions-item>
          <a-descriptions-item label="合计应结"><Money :value="genPreview.payable_total_micros" /></a-descriptions-item>
          <a-descriptions-item label="已有本期对账单">{{ genPreview.skipped_exists }} 个卖家</a-descriptions-item>
          <a-descriptions-item label="暂挂排除">{{ genPreview.held_entries }} 笔 · <Money :value="genPreview.held_micros" /></a-descriptions-item>
          <a-descriptions-item label="计算失败"><span :class="genPreview.failures ? 'sm-bad' : ''">{{ genPreview.failures }}</span></a-descriptions-item>
        </a-descriptions>
        <a-table :data="genPreview.items" row-key="seller_id" size="small" :pagination="genPreview.items.length > 10 ? { pageSize: 10 } : false" class="sm-gen-table">
          <template #empty><EmptyState title="本期没有要出对账单的卖家" compact /></template>
          <template #columns>
            <a-table-column title="卖家">
              <template #cell="{ record }">
                {{ record.seller_name ?? '—' }}
                <div class="sm-sub st-num">{{ record.seller_id }}</div>
              </template>
            </a-table-column>
            <a-table-column title="张数" :width="70" align="right">
              <template #cell="{ record }">{{ record.statements }}</template>
            </a-table-column>
            <a-table-column title="明细笔数" :width="90" align="right">
              <template #cell="{ record }">{{ record.statements ? record.entry_count : '—' }}</template>
            </a-table-column>
            <a-table-column title="成交额" align="right">
              <template #cell="{ record }"><Money :value="record.gross_micros" /></template>
            </a-table-column>
            <a-table-column title="应结" align="right">
              <template #cell="{ record }">
                <Money :value="record.payable_micros" />
                <div v-if="record.debt_offset_micros" class="sm-sub">欠款抵扣 <Money :value="record.debt_offset_micros" /></div>
                <div v-if="record.deficit_micros" class="sm-sub sm-bad">转为欠款 <Money :value="record.deficit_micros" /></div>
              </template>
            </a-table-column>
            <a-table-column title="暂挂排除" align="right">
              <template #cell="{ record }">
                <template v-if="record.held_entries">{{ record.held_entries }} 笔 · <Money :value="record.held_micros" /></template>
                <span v-else>—</span>
              </template>
            </a-table-column>
            <a-table-column title="说明" :width="200">
              <template #cell="{ record }">
                <template v-if="record.skip">
                  <a-tag size="small" :color="record.skip === 'failed' ? 'red' : 'gray'">{{ PREVIEW_SKIP[record.skip] ?? record.skip }}</a-tag>
                  <div class="sm-sub">{{ record.skip_reason }}</div>
                </template>
                <span v-else>—</span>
              </template>
            </a-table-column>
          </template>
        </a-table>
      </template>
      <template v-else>
        <a-form layout="vertical" :model="gen">
          <a-form-item label="成交期间" required help="默认上一自然月；只能为已结束的自然月出对账单">
            <a-month-picker v-model="gen.period" value-format="YYYY-MM" style="width: 100%" />
          </a-form-item>
          <a-form-item label="只为某个卖家生成（选填）">
            <UserPicker v-model="gen.seller_id" width="100%" />
          </a-form-item>
        </a-form>
        <p class="sm-sub">已有本期对账单的卖家将跳过。</p>
      </template>
      <template #footer>
        <a-space>
          <template v-if="genResult">
            <a-button type="primary" @click="genVisible = false">关闭</a-button>
          </template>
          <template v-else-if="genPreview">
            <a-button :disabled="genLoading" @click="backToForm">返回修改</a-button>
            <a-button :loading="genLoading" @click="doPreview">重新预览</a-button>
            <a-button type="primary" :loading="genLoading" :disabled="!genPreview.statements_count" @click="doGenerate">确认生成 {{ genPreview.statements_count }} 张</a-button>
          </template>
          <template v-else>
            <a-button @click="genVisible = false">取消</a-button>
            <a-button type="primary" :loading="genLoading" @click="doPreview">预览</a-button>
          </template>
        </a-space>
      </template>
    </a-modal>

    <!-- 详情 -->
    <a-drawer v-model:visible="detail" width="min(560px, 100vw)" :footer="false" unmount-on-close>
      <template #title>对账单 <span v-if="current" class="st-num">{{ current.statement_no }}</span></template>
      <template v-if="current">
        <div class="sm-csv">
          <a-button size="small" :loading="csvDownloading" @click="downloadEntriesCsv">
            <template #icon><icon-download /></template>下载逐笔明细 CSV
          </a-button>
          <span class="sm-sub">含买家 ID、请求 ID 与支付构成，下载记入审计</span>
        </div>
        <a-descriptions :column="2" size="small" bordered>
          <a-descriptions-item label="卖家" :span="2">{{ current.seller_name || '—' }} <CopyText class="sm-sub" :text="current.seller_id" /></a-descriptions-item>
          <a-descriptions-item label="成交期">{{ current.period_start }} ~ {{ current.period_end }}</a-descriptions-item>
          <a-descriptions-item label="状态"><LabelTag :map="STATEMENT_STATUS" :value="current.status" /></a-descriptions-item>
          <a-descriptions-item label="成交额"><Money :value="current.gross_total_micros" trim /></a-descriptions-item>
          <a-descriptions-item label="平台服务费"><Money :value="current.platform_fee_total_micros" trim /></a-descriptions-item>
          <a-descriptions-item label="验真调用收入"><Money :value="current.probe_total_micros" trim /></a-descriptions-item>
          <a-descriptions-item label="冲正扣减"><Money :value="current.reversal_total_micros" trim /></a-descriptions-item>
          <a-descriptions-item label="外部冲正"><Money :value="current.reversal_external_total_micros" trim /></a-descriptions-item>
          <a-descriptions-item label="调整"><Money :value="current.adjustment_total_micros" trim /></a-descriptions-item>
          <a-descriptions-item label="已转入余额"><Money :value="current.transferred_amount_micros" trim /></a-descriptions-item>
          <a-descriptions-item label="欠款抵扣"><Money :value="current.debt_offset_micros" trim /></a-descriptions-item>
          <a-descriptions-item label="上期尾差"><Money :value="current.carry_in_micros" trim /></a-descriptions-item>
          <a-descriptions-item label="小计"><Money :value="current.subtotal_micros" trim /></a-descriptions-item>
          <a-descriptions-item label="本期应结"><strong><Money :value="current.payable_amount_micros" /></strong></a-descriptions-item>
          <a-descriptions-item label="尾差滚入下期"><Money :value="current.rounding_carry_micros" trim /></a-descriptions-item>
          <a-descriptions-item label="转为欠款"><Money :value="current.deficit_to_debt_micros" trim /></a-descriptions-item>
          <a-descriptions-item label="明细笔数">{{ current.entry_count }}（暂挂 {{ current.held_entries ?? 0 }}）</a-descriptions-item>
          <a-descriptions-item label="结算方式">{{ current.paid_via === 'transfer' ? '转入余额' : current.paid_via === 'settlement' ? '结算付款' : '—' }}</a-descriptions-item>
          <a-descriptions-item label="卖家确认">{{ formatTime(current.confirmed_at) }}</a-descriptions-item>
          <a-descriptions-item label="锁定">{{ formatTime(current.locked_at) }} {{ current.auto_locked ? '系统自动锁定' : current.locked_by || '' }}</a-descriptions-item>
          <a-descriptions-item v-if="current.seller_dispute_note" label="卖家异议" :span="2">
            {{ current.seller_dispute_note }}
            <FileLink v-if="current.seller_dispute_attachments?.length" :file-keys="current.seller_dispute_attachments" text="附件" />
          </a-descriptions-item>
          <a-descriptions-item v-if="current.finance_note" label="财务处理" :span="2">{{ current.finance_note }}</a-descriptions-item>
          <a-descriptions-item v-if="current.deemed_confirmed_at" label="视为确认" :span="2">
            {{ formatTime(current.deemed_confirmed_at) }} 系统按《卖家服务协议》视为确认；卖家 {{ formatTime(current.late_dispute_until) }} 前仍可提异议
          </a-descriptions-item>
          <a-descriptions-item v-if="current.late_dispute" label="确认后异议" :span="2">
            {{ current.late_dispute.note }}
            <FileLink v-if="current.late_dispute.attachments.length" :file-keys="current.late_dispute.attachments" text="附件" />
            <div v-if="current.late_dispute.resolution_note" class="sm-sub">
              {{ current.late_dispute.status === 'corrected' ? '已调账更正' : '维持原单' }}：{{ current.late_dispute.resolution_note }}
            </div>
          </a-descriptions-item>
          <a-descriptions-item v-if="current.regenerate_reason" label="重出依据" :span="2">{{ current.regenerate_reason }}</a-descriptions-item>
          <a-descriptions-item v-if="current.replaced_by" label="已被替换为" :span="2"><span class="st-num">{{ current.replaced_by }}</span></a-descriptions-item>
        </a-descriptions>
        <template v-if="current.pending_concentration_review">
          <div class="st-section-title sm-gap">待复核的集中度结论</div>
          <a-descriptions :column="1" size="small" bordered>
            <a-descriptions-item label="结论">{{ current.pending_concentration_review.conclusion }}</a-descriptions-item>
            <a-descriptions-item label="依据">{{ current.pending_concentration_review.basis }}</a-descriptions-item>
            <a-descriptions-item label="白名单买家">
              <CopyText v-if="current.pending_concentration_review.whitelist_buyer_id" :text="current.pending_concentration_review.whitelist_buyer_id" />
              <span v-else>—</span>
            </a-descriptions-item>
            <a-descriptions-item v-if="!session.singleAdmin" label="提交时间">{{ formatTime(current.pending_concentration_review.created_at) }}</a-descriptions-item>
          </a-descriptions>
        </template>
        <div class="st-section-title sm-gap">锁定检查</div>
        <a-descriptions v-if="current.lock_check" :column="1" size="small" bordered>
          <a-descriptions-item v-if="current.lock_check.related_party" label="关联交易">
            {{ (current.lock_check.related_party.hit_entries ?? 0) > 0 ? `命中 ${current.lock_check.related_party.hit_entries} 笔` : '无命中' }}
          </a-descriptions-item>
          <template v-if="current.lock_check.concentration">
            <a-descriptions-item label="单一买家占比">
              {{ ppmPercent(current.lock_check.concentration.max_buyer_ppm) }}（阈值 {{ ppmPercent(current.lock_check.concentration.threshold_ppm) }}）
            </a-descriptions-item>
            <a-descriptions-item label="前三名买家占比">
              {{ ppmPercent(current.lock_check.concentration.top3_ppm) }}（阈值 {{ ppmPercent(current.lock_check.concentration.top3_threshold_ppm) }}）
            </a-descriptions-item>
          </template>
          <a-descriptions-item v-if="current.lock_check.held_entries !== undefined" label="暂挂明细">{{ current.lock_check.held_entries }} 笔</a-descriptions-item>
          <a-descriptions-item v-if="current.lock_check.blocked && current.lock_check.blocked_reason" label="未锁定原因">{{ current.lock_check.blocked_reason }}</a-descriptions-item>
          <a-descriptions-item v-if="current.lock_check.checked_at" label="检查时间">{{ formatTime(current.lock_check.checked_at) }}</a-descriptions-item>
        </a-descriptions>
        <div v-else class="sm-sub">尚未检查</div>
      </template>
    </a-drawer>

    <!-- 处理异议 -->
    <ReasonModal v-model:visible="disputeVisible" title="处理对账单异议" label="处理结论" :submit="doDispute" ok-text="提交">
      <div v-if="current?.seller_dispute_note" class="sm-quote">
        卖家异议：{{ current.seller_dispute_note }}
        <FileLink v-if="current.seller_dispute_attachments?.length" :file-keys="current.seller_dispute_attachments" text="附件" />
      </div>
      <a-radio-group v-model="disputeDecision" type="button" class="sm-radio">
        <a-radio value="maintain">维持原单（回到待确认）</a-radio>
        <a-radio value="regenerate">更正后重新出具</a-radio>
      </a-radio-group>
    </ReasonModal>

    <!-- 视为确认后的异议 -->
    <ReasonModal v-model:visible="lateVisible" title="处理视为确认后的异议" label="处理说明（会发给卖家）" :submit="doLate" ok-text="提交"
      :tip="'该对账单已视为确认，不再修改。异议属实的，请在「用户」中打开该卖家的详情发起调账，差额计入下期对账单。'">
      <div v-if="current?.late_dispute" class="sm-quote">
        卖家异议：{{ current.late_dispute.note }}
        <FileLink v-if="current.late_dispute.attachments.length" :file-keys="current.late_dispute.attachments" text="附件" />
      </div>
      <a-radio-group v-model="lateDecision" type="button" class="sm-radio">
        <a-radio value="correct">属实，已调账更正（滚入下期）</a-radio>
        <a-radio value="maintain">维持原单</a-radio>
      </a-radio-group>
      <a-input v-if="lateDecision === 'correct'" v-model="lateAdj" allow-clear placeholder="调账单号（选填）" class="sm-radio" />
    </ReasonModal>

    <ReasonModal
      v-model:visible="regenVisible"
      title="剔除并重出"
      label="依据"
      tip="剔除暂挂（如关联交易命中）的明细后重新出具，原对账单作废，卖家需重新确认。已锁定的对账单不能重出。"
      :submit="doRegen"
      danger
      ok-text="剔除并重出"
    />

    <!-- 集中度复核：财务提交 -->
    <a-modal :mask-closable="false" v-model:visible="concVisible" title="集中度复核" :width="560" :ok-text="fourEyesText('提交超管复核', '提交')" :ok-loading="concLoading" :on-before-ok="submitConc" unmount-on-close>
      <a-alert v-if="current?.lock_check?.concentration" type="warning" class="sm-alert">
        单一买家占本期应结 {{ ppmPercent(current.lock_check.concentration.max_buyer_ppm) }}（阈值 {{ ppmPercent(current.lock_check.concentration.threshold_ppm) }}）；
        前三名合计 {{ ppmPercent(current.lock_check.concentration.top3_ppm) }}（阈值 {{ ppmPercent(current.lock_check.concentration.top3_threshold_ppm) }}）。复核有结论前不冲正、不罚款。
      </a-alert>
      <a-form layout="vertical" :model="conc">
        <a-form-item label="复核结论" required :validate-status="concErrors.conclusion ? 'error' : undefined" :help="concErrors.conclusion || undefined">
          <a-textarea v-model="conc.conclusion" :max-length="500" :auto-size="{ minRows: 2 }" placeholder="调用模式是否正常、买家是否已实名等" />
        </a-form-item>
        <a-form-item label="依据" required :validate-status="concErrors.basis ? 'error' : undefined" :help="concErrors.basis || undefined">
          <a-textarea v-model="conc.basis" :max-length="500" :auto-size="{ minRows: 2 }" />
        </a-form-item>
        <a-form-item>
          <a-checkbox v-model="conc.whitelist">复核通过后对该买卖对设白名单</a-checkbox>
        </a-form-item>
        <a-form-item v-if="conc.whitelist" label="买家" required :validate-status="concErrors.buyer_id ? 'error' : undefined" :help="concErrors.buyer_id || undefined">
          <UserPicker v-model="conc.buyer_id" width="100%" />
        </a-form-item>
      </a-form>
    </a-modal>

    <ReasonModal
      v-model:visible="concDecideVisible"
      :title="concDecision === 'approve' ? '集中度复核通过' : '驳回集中度复核'"
      label="复核意见"
      :required="concDecision === 'reject'"
      :tip="concDecision === 'approve' ? fourEyesText('通过后解除本单的集中度暂挂。发起人不能复核自己的单。', '通过后解除本单的集中度暂挂。') : undefined"
      :submit="doConcDecide"
      :danger="concDecision === 'reject'"
      :ok-text="concDecision === 'approve' ? '通过' : '驳回'"
    />
    <!-- 批量检查并锁定的结果 -->
    <a-modal v-model:visible="batchVisible" title="批量检查并锁定结果" :width="640" :footer="false" unmount-on-close>
      <div v-if="batchResult" class="sm-batch">
        <div class="sm-sub">锁定 {{ batchResult.filter((x) => x.locked).length }} 张，未锁定 {{ batchResult.filter((x) => !x.locked).length }} 张</div>
        <div v-for="it in batchResult" :key="it.id" class="sm-batch__row">
          <span class="st-num">{{ it.statement_no || it.id }}</span>
          <a-tag v-if="it.locked" size="small" color="green">已锁定</a-tag>
          <template v-else>
            <a-tag size="small" color="red">未锁定</a-tag>
            <span class="sm-batch__reason">{{ it.reason }}</span>
            <a-link v-if="it.detail?.concentration || it.detail?.related_party || it.detail?.held_entries" @click="batchReview(it)">去复核</a-link>
          </template>
        </div>
      </div>
    </a-modal>
  </div>
</template>

<style scoped>
.sm-tip { font-size: 12px; color: var(--st-text-3); margin: -4px 0 8px; }
.sm-gen-steps { margin-bottom: 16px; }
.sm-gen-table { margin-top: 12px; }
.sm-csv { display: flex; align-items: center; gap: 8px; margin-bottom: 12px; }
.sm-block { font-size: 12px; color: var(--st-warning, #d25f00); margin-top: 2px; }
.sm-batch { display: flex; flex-direction: column; gap: 8px; }
.sm-batch__row { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.sm-batch__reason { font-size: 13px; color: var(--st-text-2); flex: 1; min-width: 200px; }
.sm-bar { display: flex; justify-content: space-between; align-items: flex-start; gap: 12px; flex-wrap: wrap; margin-bottom: 12px; }
.sm-filter { row-gap: 8px; }
.sm-sub { font-size: 12px; color: var(--st-text-3); }
.sm-tag { margin: 4px 4px 0 0; max-width: 100%; height: auto; min-height: 20px; white-space: normal; line-height: 18px; }
.sm-bad { color: var(--st-danger); font-weight: 600; }
.sm-gap { margin-top: 16px; }
.sm-quote { background: var(--st-bg-page); padding: 8px 10px; border-radius: 4px; margin-bottom: 12px; color: var(--st-text-2); }
.sm-radio { margin-bottom: 12px; }
.sm-alert { margin-bottom: 12px; }
</style>
