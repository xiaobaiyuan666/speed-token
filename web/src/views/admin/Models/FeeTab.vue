<script setup lang="ts">
/**
 * 「服务费率」页签（原「费率与限价」）：卖家特殊费率优先于平台默认费率；费率不能为 0，低于最低服务费率时校验拒绝。
 * 新费率对生效时间之后发起的请求计收。财务提交、超管复核，发起人不能复核自己的单据；单管理员模式下提交即生效。
 * 服务费返还：财务发起（选卖家、期间、金额、原因），超管复核；生成 type=rebate 的结算明细。
 * 服务费返还在单管理员模式下后端提交即生效（返回 approved，settlement.CreateRebate 走 approval.OneStep），
 * 前端按返回状态直接提示「已生效」，不再弹核对窗口、不再二次调复核；返还单列表默认显示全部。
 * 限价比例在「模型目录 › 编辑」逐个模型维护。
 */
import LabelTag from '../admin2/LabelTag.vue'
import { computed, onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import {
  createFeeRebate,
  createServiceFeeRule,
  listFeeRebates,
  listServiceFeeRules,
  reviewFeeRebate,
  reviewServiceFeeRule,
  type FeeRebate,
  type ServiceFeeRule,
} from '@/api/admin/models'
import { useAdminSessionStore } from '@/stores/admin-session'
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import { formatPpm, formatTime, yuanToMicro } from '@/utils/format'
import ReasonModal from '@/components/ReasonModal.vue'
import { fourEyesText, type LabelMap } from '../admin2/helpers'
import UserPicker from '@/components/UserPicker.vue'

const admin = useAdminSessionStore()
const isSuper = computed(() => admin.role === 'super')
const canSubmit = computed(() => admin.hasRole(['finance']))

const rules = ref<ServiceFeeRule[]>([])
const total = ref(0)
const pageNo = ref(1)
const loading = ref(false)
const error = ref('')
const filter = reactive({ scope: '' as '' | 'platform' | 'seller', status: '' as '' | 'pending' | 'approved' | 'rejected' })

async function load() {
  loading.value = true
  error.value = ''
  try {
    const r = await listServiceFeeRules({ scope: filter.scope || undefined, status: filter.status || undefined, page: pageNo.value, page_size: 20 }, { silent: true })
    rules.value = r.items ?? []
    total.value = r.total
  } catch (e) {
    rules.value = []
    error.value = (e as { display?: string }).display ?? '加载失败'
  } finally {
    loading.value = false
  }
}
onMounted(load)

const current = computed(() => rules.value.find((r) => r.scope === 'platform' && r.in_effect) ?? null)
/** 导入自动生成的复核意见（「数据导入 imp_…」）不当说明展示；只显示人工填写的 */
const AUTO_OPINION = /^(数据导入|初始化导入) imp_/
const manualOpinion = (r: ServiceFeeRule) => (r.review_opinion && !AUTO_OPINION.test(r.review_opinion) ? r.review_opinion : '')
/** 发起人 / 复核人（悬停显示）：同一人时只写一个名字 */
function operatorsText(r: ServiceFeeRule): string {
  const by = r.created_by_name || r.created_by || ''
  const rv = r.reviewed_by ? r.reviewed_by_name || r.reviewed_by : ''
  if (!rv) return by ? `发起人：${by}` : ''
  if (admin.singleAdmin || r.created_by === r.reviewed_by) return `操作人：${rv}`
  return `发起人：${by || '—'}；复核人：${rv}`
}
const sellerText = (name?: string | null, id?: string | null) => name || id || '—'
const STATUS: LabelMap = {
  pending: { label: '待复核', color: 'orange' },
  approved: { label: '已通过', color: 'green' },
  rejected: { label: '已驳回', color: 'red' },
}

/* ---------------- 新建费率规则 ---------------- */
const ruleVisible = ref(false)
const ruleForm = reactive({ scope: 'platform' as 'platform' | 'seller', seller_id: '', rate: undefined as number | undefined, min_rate: undefined as number | undefined, effective_from: '', note: '' })
const ruleErr = reactive<Record<string, string>>({})
const ruleSaving = ref(false)
function openRule() {
  Object.assign(ruleForm, { scope: 'platform', seller_id: '', rate: undefined, min_rate: current.value ? current.value.min_rate_ppm / 10_000 : undefined, effective_from: '', note: '' })
  for (const k of Object.keys(ruleErr)) delete ruleErr[k]
  ruleVisible.value = true
}
async function onSaveRule() {
  for (const k of Object.keys(ruleErr)) delete ruleErr[k]
  const minFloor = current.value?.min_rate_ppm ?? 0
  if (ruleForm.rate === undefined || ruleForm.rate <= 0 || ruleForm.rate > 100) ruleErr.rate = '费率取 0–100% 之间（不提供 0 费率）'
  if (ruleForm.scope === 'platform') {
    if (ruleForm.min_rate === undefined || ruleForm.min_rate <= 0) ruleErr.min_rate = '平台默认费率必须给出最低服务费率，且大于 0'
    else if (ruleForm.rate !== undefined && ruleForm.rate < ruleForm.min_rate) ruleErr.rate = '平台默认费率不得低于最低服务费率'
  } else {
    if (!/^usr_[a-z0-9]+$/.test(ruleForm.seller_id.trim())) ruleErr.seller_id = '请选择卖家'
    if (ruleForm.rate !== undefined && Math.round(ruleForm.rate * 10_000) < minFloor) ruleErr.rate = `不得低于平台最低服务费率 ${formatPpm(minFloor)}`
  }
  if (ruleForm.effective_from && new Date(ruleForm.effective_from).getTime() < Date.now()) ruleErr.effective_from = '生效时间不能早于现在'
  if (Object.keys(ruleErr).length) return false
  ruleSaving.value = true
  try {
    const rule = await createServiceFeeRule({
      scope: ruleForm.scope,
      seller_id: ruleForm.scope === 'seller' ? ruleForm.seller_id.trim() : undefined,
      rate_ppm: Math.round(ruleForm.rate! * 10_000),
      min_rate_ppm: ruleForm.scope === 'platform' ? Math.round(ruleForm.min_rate! * 10_000) : undefined,
      effective_from: ruleForm.effective_from ? new Date(ruleForm.effective_from).toISOString() : undefined,
      note: ruleForm.note.trim() || undefined,
    })
    ruleVisible.value = false
    load()
    // 单管理员模式下发起即生效（返回已生效）；否则待超管复核
    Message.success(rule.status === 'approved' ? '已生效，到生效时间后对新请求计收' : fourEyesText('已提交，待超管复核', '已提交，待复核'))
  } catch {
    /* 已提示 */
  } finally {
    ruleSaving.value = false
  }
  return false
}

/* ---------------- 复核费率规则 ---------------- */
const rvVisible = ref(false)
const rvRule = ref<ServiceFeeRule | null>(null)
const rvApprove = ref(true)
function openReview(r: ServiceFeeRule, approve: boolean) {
  rvRule.value = r
  rvApprove.value = approve
  rvVisible.value = true
}
async function doReview(opinion: string) {
  if (!rvRule.value) return
  await reviewServiceFeeRule(rvRule.value.id, { approve: rvApprove.value, opinion: opinion || undefined })
  Message.success(rvApprove.value ? '复核通过，到生效时间后对新请求生效' : '已驳回')
  load()
}

/* ---------------- 服务费返还 ---------------- */
const rebate = reactive({ seller_id: '', period: '', amount: '', note: '' })
const rebateErr = reactive<Record<string, string>>({})
const rebateSaving = ref(false)
const lastRebate = ref<FeeRebate | null>(null)
async function onRebate() {
  for (const k of Object.keys(rebateErr)) delete rebateErr[k]
  if (!/^usr_[a-z0-9]+$/.test(rebate.seller_id.trim())) rebateErr.seller_id = '请选择卖家'
  if (!/^\d{4}-\d{2}$/.test(rebate.period)) rebateErr.period = '选择期间（月）'
  let amount: number | undefined
  if (rebate.amount.trim()) {
    const m = /^\d+(\.\d{1,2})?$/.test(rebate.amount.trim()) ? yuanToMicro(rebate.amount.trim()) : null
    if (m === null || m <= 0n) rebateErr.amount = '金额为正数，最多 2 位小数；留空按规则计算'
    else amount = Number(m)
  }
  if (!rebate.note.trim()) rebateErr.note = '原因必填'
  if (Object.keys(rebateErr).length) return
  rebateSaving.value = true
  try {
    const rb = await createFeeRebate({ seller_id: rebate.seller_id.trim(), period: rebate.period, rebate_amount_micros: amount, rule_note: rebate.note.trim() })
    lastRebate.value = rb
    void loadRebates()
    // 单管理员模式下提交即生效（返回 approved）；多人模式待超管复核
    Message.success(rb.status === 'approved' ? '已生效，返还随当期应结一起结算' : fourEyesText('已提交服务费返还，待超管复核', '已提交服务费返还，待复核'))
  } catch {
    /* 已提示 */
  } finally {
    rebateSaving.value = false
  }
}
/* 返还单列表（GET /api/admin/fee-rebates）：默认显示全部；超管在行内复核 */
const rebates = ref<FeeRebate[]>([])
const rebateTotal = ref(0)
const rebatePage = ref(1)
const rebateStatus = ref<'pending' | 'approved' | 'rejected' | ''>('')
const rebatesLoading = ref(false)
async function loadRebates() {
  rebatesLoading.value = true
  try {
    const r = await listFeeRebates({ status: rebateStatus.value || undefined, page: rebatePage.value, page_size: 10 }, { silent: true })
    rebates.value = r.items ?? []
    rebateTotal.value = r.total
  } catch {
    rebates.value = []
  } finally {
    rebatesLoading.value = false
  }
}
onMounted(loadRebates)

const rbReview = reactive({ id: '', decision: 'approve' as 'approve' | 'reject', visible: false })
function startReview(r: FeeRebate, decision: 'approve' | 'reject') {
  Object.assign(rbReview, { id: r.id, decision, visible: true })
}
/** 返还单复核改用公共原因弹窗（驳回必填意见，通过可不填） */
async function onReviewRebate(note: string) {
  if (!rbReview.id) return
  lastRebate.value = await reviewFeeRebate({ rebate_id: rbReview.id, decision: rbReview.decision, note: note || undefined })
  Message.success(rbReview.decision === 'approve' ? '已通过，返还随当期应结一起结算' : '已驳回')
  rbReview.id = ''
  void loadRebates()
}
</script>

<template>
  <div class="ft">
    <div class="ft-sec">
      <div class="st-section-title ft-head">
        <span>服务费规则</span>
        <a-button v-if="canSubmit" type="primary" size="small" @click="openRule">新建费率规则</a-button>
      </div>
      <div class="ft-summary">
        <div class="ft-cur">
          <span class="ft-muted">当前平台默认费率</span>
          <b class="st-num">{{ current ? formatPpm(current.rate_ppm) : '—' }}</b>
          <span class="ft-muted">最低服务费率 {{ current ? formatPpm(current.min_rate_ppm) : '—' }} · 自 {{ current ? formatTime(current.effective_from, 'YYYY-MM-DD HH:mm') : '—' }} 起</span>
        </div>
        <div class="ft-rules">卖家特殊费率优先于平台默认费率，费率不能为 0；新费率对生效时间之后发起的请求计收。{{ fourEyesText('财务提交、超管复核。', '') }}模型限价在「模型目录 › 编辑」中设置。</div>
      </div>
      <div class="ft-filter">
        <a-select v-model="filter.scope" allow-clear placeholder="范围" style="width: 130px" @change="() => { pageNo = 1; load() }"><a-option value="platform">平台默认</a-option><a-option value="seller">卖家特殊</a-option></a-select>
        <a-select v-model="filter.status" allow-clear placeholder="状态" style="width: 110px" @change="() => { pageNo = 1; load() }"><a-option v-for="(v, k) in STATUS" :key="k" :value="k">{{ v.label }}</a-option></a-select>
      </div>
      <a-alert v-if="error" type="error" class="ft-alert">{{ error }}<template #action><a-button size="mini" @click="load">重试</a-button></template></a-alert>
      <a-table :data="rules" :loading="loading" row-key="id" size="small" :pagination="{ current: pageNo, pageSize: 20, total, showTotal: true }" @page-change="(p: number) => { pageNo = p; load() }">
        <template #empty><EmptyState compact title="没有费率规则" /></template>
        <template #columns>
          <a-table-column title="范围" :width="180"><template #cell="{ record }">{{ record.scope === 'platform' ? '平台默认费率' : '卖家特殊费率' }}<template v-if="record.seller_id"><div class="ft-small">{{ sellerText(record.seller_name, record.seller_id) }}</div><div v-if="record.seller_name" class="st-num ft-muted ft-small">{{ record.seller_id }}</div></template></template></a-table-column>
          <a-table-column title="费率" :width="90" align="right"><template #cell="{ record }"><span class="st-num">{{ formatPpm(record.rate_ppm) }}</span></template></a-table-column>
          <a-table-column title="最低费率" :width="90" align="right"><template #cell="{ record }"><span class="st-num">{{ record.scope === 'platform' ? formatPpm(record.min_rate_ppm) : '—' }}</span></template></a-table-column>
          <a-table-column title="生效时间" :width="200"><template #cell="{ record }"><span class="st-num">{{ formatTime(record.effective_from, 'YYYY-MM-DD HH:mm') }}</span><span class="ft-muted"> 至 {{ record.effective_to ? formatTime(record.effective_to, 'YYYY-MM-DD HH:mm') : '长期' }}</span></template></a-table-column>
          <a-table-column title="状态" :width="130">
            <template #cell="{ record }">
              <LabelTag :map="STATUS" :value="record.status" />
              <a-tag v-if="record.in_effect" size="small" class="st-tag st-tag--blue">生效中</a-tag>
            </template>
          </a-table-column>
          <a-table-column title="说明"><template #cell="{ record }"><a-tooltip :content="operatorsText(record)" :disabled="!operatorsText(record)"><span class="ft-small">{{ record.note || '—' }}</span></a-tooltip><div v-if="manualOpinion(record)" class="ft-muted ft-small">复核意见：{{ manualOpinion(record) }}</div></template></a-table-column>
          <a-table-column title="操作" :width="150">
            <template #cell="{ record }">
              <template v-if="record.status === 'pending' && isSuper">
                <a-tooltip :content="admin.blockedBySelf(record.created_by) ? '不能复核自己发起的单据' : ''" :disabled="!admin.blockedBySelf(record.created_by)">
                  <a-button type="text" size="small" :disabled="admin.blockedBySelf(record.created_by)" @click="openReview(record, true)">复核通过</a-button>
                </a-tooltip>
                <a-button type="text" size="small" status="danger" :disabled="admin.blockedBySelf(record.created_by)" @click="openReview(record, false)">驳回</a-button>
              </template>
              <span v-else-if="record.status === 'pending'" class="ft-muted ft-small">{{ fourEyesText('待超管复核', '待复核') }}</span>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </div>

    <div class="ft-sec">
      <div class="st-section-title">服务费返还</div>
      <div class="ft-muted ft-small ft-gap">{{ fourEyesText('财务发起（选卖家、期间、金额、原因），超管复核；', '选卖家、期间、金额、原因后提交即生效；') }}通过后生成返还明细，随当期应结一起结算。金额留空按规则计算，填写时不能超过计算值。</div>
      <a-row :gutter="24">
        <a-col :span="14">
          <a-form :model="rebate" layout="vertical" :disabled="!canSubmit">
            <a-row :gutter="12">
              <a-col :span="12"><a-form-item label="卖家" required :validate-status="rebateErr.seller_id ? 'error' : undefined" :help="rebateErr.seller_id"><UserPicker v-model="rebate.seller_id" width="100%" /></a-form-item></a-col>
              <a-col :span="12"><a-form-item label="期间" required :validate-status="rebateErr.period ? 'error' : undefined" :help="rebateErr.period"><a-month-picker v-model="rebate.period" style="width: 100%" /></a-form-item></a-col>
              <a-col :span="12"><a-form-item label="返还金额（元）" :validate-status="rebateErr.amount ? 'error' : undefined" :help="rebateErr.amount || '留空按规则计算'"><a-input v-model="rebate.amount" placeholder="留空按规则计算" /></a-form-item></a-col>
              <a-col :span="12"><a-form-item label="原因" required :validate-status="rebateErr.note ? 'error' : undefined" :help="rebateErr.note"><a-input v-model="rebate.note" :max-length="200" /></a-form-item></a-col>
            </a-row>
            <a-button type="primary" :loading="rebateSaving" @click="onRebate">提交返还</a-button>
            <span v-if="!canSubmit" class="ft-muted ft-small">　只有财务可以发起</span>
          </a-form>
        </a-col>
        <a-col :span="10">
          <div v-if="lastRebate" class="ft-result">
            <div>返还单号 <span class="st-num">{{ lastRebate.id }}</span> · {{ STATUS[lastRebate.status]?.label }}</div>
            <div class="ft-muted ft-small">卖家 {{ sellerText(lastRebate.seller_name, lastRebate.seller_id) }} · 期间 {{ lastRebate.period }} · 计算基数 <Money :value="lastRebate.base_amount_micros" /> · 返还 <Money :value="lastRebate.rebate_amount_micros" /></div>
          </div>
        </a-col>
      </a-row>
      <div class="ft-filter ft-rebate-filter">
        <a-radio-group v-model="rebateStatus" type="button" size="small" @change="() => { rebatePage = 1; loadRebates() }">
          <a-radio value="">全部</a-radio>
          <a-radio value="pending">待复核</a-radio>
          <a-radio value="approved">已通过</a-radio>
          <a-radio value="rejected">已驳回</a-radio>
        </a-radio-group>
      </div>
      <a-table
        :data="rebates"
        :loading="rebatesLoading"
        row-key="id"
        size="small"
        :bordered="false"
        :scroll="{ x: 980 }"
        :pagination="rebateTotal > 10 ? { total: rebateTotal, current: rebatePage, pageSize: 10 } : false"
        @page-change="(p: number) => { rebatePage = p; loadRebates() }"
      >
        <template #empty><EmptyState compact :title="rebateStatus === 'pending' ? '没有待复核的返还' : '没有返还单'" /></template>
        <template #columns>
          <a-table-column title="返还单号" :width="170"><template #cell="{ record }"><span class="st-num">{{ record.id }}</span></template></a-table-column>
          <a-table-column title="卖家" :width="170"><template #cell="{ record }">{{ sellerText(record.seller_name, record.seller_id) }}<div v-if="record.seller_name" class="st-num ft-muted ft-small">{{ record.seller_id }}</div></template></a-table-column>
          <a-table-column title="期间" data-index="period" :width="80" />
          <a-table-column title="返还金额" :width="110" align="right"><template #cell="{ record }"><Money :value="record.rebate_amount_micros" /></template></a-table-column>
          <a-table-column title="原因"><template #cell="{ record }">{{ record.rule_note || '—' }}</template></a-table-column>
          <a-table-column title="发起人" :width="100"><template #cell="{ record }">{{ record.created_by_name || record.created_by || '—' }}</template></a-table-column>
          <a-table-column title="状态" :width="150">
            <template #cell="{ record }">
              <a-tag size="small" :color="STATUS[record.status]?.color">{{ STATUS[record.status]?.label }}</a-tag>
              <div v-if="(record.reviewed_by_name || record.reviewed_by) && !admin.singleAdmin && record.reviewed_by !== record.created_by" class="ft-muted ft-small">复核 {{ record.reviewed_by_name || record.reviewed_by }}</div>
            </template>
          </a-table-column>
          <a-table-column title="发起时间" :width="150"><template #cell="{ record }">{{ formatTime(record.created_at, 'YYYY-MM-DD HH:mm') }}</template></a-table-column>
          <a-table-column v-if="isSuper" title="操作" :width="120" fixed="right">
            <template #cell="{ record }">
              <template v-if="record.status === 'pending'">
                <a-tooltip v-if="admin.blockedBySelf(record.created_by)" content="发起人不能复核自己的单"><a-button type="text" size="mini" disabled>复核</a-button></a-tooltip>
                <a-space v-else :size="2">
                  <a-button type="text" size="mini" @click="startReview(record, 'approve')">通过</a-button>
                  <a-button type="text" size="mini" status="danger" @click="startReview(record, 'reject')">驳回</a-button>
                </a-space>
              </template>
              <span v-else class="ft-muted">—</span>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </div>

    <a-modal :mask-closable="false" v-model:visible="ruleVisible" title="新建费率规则" :width="540" :ok-loading="ruleSaving" :ok-text="fourEyesText('提交复核', '提交')" unmount-on-close @before-ok="onSaveRule">
      <a-form :model="ruleForm" layout="vertical">
        <a-form-item label="范围" required>
          <a-radio-group v-model="ruleForm.scope" type="button"><a-radio value="platform">平台默认费率</a-radio><a-radio value="seller">卖家特殊费率</a-radio></a-radio-group>
        </a-form-item>
        <a-form-item v-if="ruleForm.scope === 'seller'" label="卖家" required :validate-status="ruleErr.seller_id ? 'error' : undefined" :help="ruleErr.seller_id"><UserPicker v-model="ruleForm.seller_id" width="100%" /></a-form-item>
        <a-row :gutter="12">
          <a-col :span="12">
            <a-form-item label="服务费率 %" required :validate-status="ruleErr.rate ? 'error' : undefined" :help="ruleErr.rate"><a-input-number v-model="ruleForm.rate" :min="0" :max="100" :precision="2" placeholder="8" /></a-form-item>
          </a-col>
          <a-col v-if="ruleForm.scope === 'platform'" :span="12">
            <a-form-item label="最低服务费率 %" required :validate-status="ruleErr.min_rate ? 'error' : undefined" :help="ruleErr.min_rate"><a-input-number v-model="ruleForm.min_rate" :min="0" :max="100" :precision="2" placeholder="3" /></a-form-item>
          </a-col>
        </a-row>
        <a-form-item label="生效时间" :validate-status="ruleErr.effective_from ? 'error' : undefined" :help="ruleErr.effective_from || fourEyesText('留空为复核通过后立即生效；对之后发起的请求计收', '留空为提交后立即生效；对之后发起的请求计收')">
          <a-date-picker v-model="ruleForm.effective_from" show-time style="width: 100%" :disabled-date="(d?: Date) => !!d && d.getTime() < Date.now() - 86_400_000" />
        </a-form-item>
        <a-form-item label="说明"><a-textarea v-model="ruleForm.note" :max-length="500" :auto-size="{ minRows: 2, maxRows: 4 }" /></a-form-item>
      </a-form>
    </a-modal>

    <ReasonModal v-model:visible="rbReview.visible" :title="`${rbReview.decision === 'approve' ? '复核通过' : '驳回'}返还单　${rbReview.id}`"
      label="复核意见" :required="rbReview.decision === 'reject'" :max-length="200" :ok-text="rbReview.decision === 'approve' ? '通过' : '驳回'"
      :danger="rbReview.decision === 'reject'" :submit="onReviewRebate" />
    <ReasonModal :min-length="2" audit v-model:visible="rvVisible" :title="rvApprove ? '复核通过费率规则' : '驳回费率规则'"
      :tip="rvRule ? `${rvRule.scope === 'platform' ? '平台默认费率' : `卖家 ${sellerText(rvRule.seller_name, rvRule.seller_id)} 特殊费率`} ${formatPpm(rvRule.rate_ppm)}，自 ${formatTime(rvRule.effective_from, 'YYYY-MM-DD HH:mm')} 起` : ''"
      :label="rvApprove ? '复核意见' : '驳回意见'" :required="!rvApprove" :ok-text="rvApprove ? '通过' : '驳回'" :danger="!rvApprove" :action="doReview" />
  </div>
</template>

<style scoped>
.ft { display: flex; flex-direction: column; gap: 24px; }
.ft-sec + .ft-sec { border-top: 1px solid var(--st-table-line); padding-top: 20px; }
.ft-head { display: flex; justify-content: space-between; align-items: center; }
.ft-summary { display: flex; gap: 32px; margin-bottom: 16px; flex-wrap: wrap; }
.ft-cur { display: flex; flex-direction: column; gap: 4px; }
.ft-cur b { font-size: 22px; font-weight: 400; }
.ft-rules { max-width: 560px; font-size: 12px; color: var(--st-text-3); line-height: 20px; align-self: center; }
.ft-filter { display: flex; gap: 8px; margin-bottom: 12px; }
.ft-alert { margin-bottom: 12px; }
.ft-muted { color: var(--st-text-3); }
.ft-small { font-size: 12px; }
.ft-strong { font-weight: 600; margin-bottom: 8px; }
.ft-gap { margin-bottom: 8px; }
.ft-rebate-filter { margin-top: 16px; }
.ft-result { margin-top: 12px; padding: 10px 12px; background: var(--st-bg-page); border-radius: 6px; font-size: 13px; }
</style>
