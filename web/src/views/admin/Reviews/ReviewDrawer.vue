<script setup lang="ts">
/**
 * 审核详情抽屉（720px）。两种用法：
 * - mode=review：待审核单。底部：审核意见 + 快捷项 +「要求补充资料」「驳回」「通过并上架」。
 * - mode=listing：在售 / 已暂停挂牌的「详情 / 去复核」。底部：在售「强制暂停」，已暂停「解除暂停」「维持暂停并下架」（必填复核结论）。
 * 运营全程看不到 Key 明文；本页不提供追溯冲正和罚金操作（请通过争议或调账处理）。
 */
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import {
  approveReview,
  decideVerification,
  forceDelistListing,
  forcePauseListing,
  getAdminAsset,
  getAdminListing,
  getReview,
  getVerification,
  listVerifications,
  rejectReview,
  requestReviewInfo,
  rerunVerification,
  triggerVerification,
  unpauseListing,
  type AdminListing,
  type AdminVerification,
  type AssetDTO,
  type ListingDTO,
  type ReviewItem,
  type ReviewPriceRow,
  type SellerBrief,
} from '@/api/admin/reviews'
import { listSyncTasks, retrySyncTask } from '@/api/admin/overview'
import { listModels } from '@/api/admin/models'
import StatusTag from '@/components/StatusTag.vue'
import SourceTag from '@/components/SourceTag.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import CopyText from '@/components/CopyText.vue'
import { formatTime, formatDate, formatNumber } from '@/utils/format'
import { cacheHitText, formatOverheadDist, OVERHEAD_BEARER_LABEL, OVERHEAD_UNSTABLE_HELP, pendingBearerText, perRequestText } from '@/utils/overhead'
import { proxyFailureSummary, proxyText } from '@/utils/proxy'
import VerifyReport from './VerifyReport.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import DrawerNav from '../admin2/DrawerNav.vue'
import { grayActions } from './gray-actions'
import {
  RISK_TAG_LABEL,
  REVIEW_STATUS_LABEL,
  REVIEW_TYPE_LABEL,
  TRIGGER_LABEL,
  VERDICT_LABEL,
  kycTypeLabel,
  ppmPct,
  riskTagColor,
  up,
  REVIEWABLE_PAUSE,
} from './helpers'

const props = defineProps<{
  visible: boolean
  mode: 'review' | 'listing'
  review?: ReviewItem | null
  listing?: AdminListing | null
  /** 按当前列表顺序有没有上一条 / 下一条 */
  hasPrev?: boolean
  hasNext?: boolean
}>()
const emit = defineEmits<{
  (e: 'update:visible', v: boolean): void
  (e: 'changed'): void
  /** 通过、驳回、要求补充这类「这一单处理完了」的动作成功后（列表页据此打开下一条） */
  (e: 'processed'): void
  (e: 'prev'): void
  (e: 'next'): void
}>()

const rv = ref<ReviewItem | null>(null)
const lst = ref<ListingDTO | AdminListing | null>(null)
const asset = ref<AssetDTO | null>(null)
const seller = ref<SellerBrief | null>(null)
const report = ref<AdminVerification | null>(null)
const reportLoading = ref(false)
const history = ref<AdminVerification[]>([])
const pricing = ref<ReviewPriceRow[]>([])
const opinion = ref('')
const acting = ref('')
let pollTimer: ReturnType<typeof setTimeout> | null = null
let activatePoll: ReturnType<typeof setTimeout> | null = null
const activation = ref<'' | 'activating' | 'listed' | 'failed'>('')
// 刚点了「通过」：等上架生效有结果（已上架）再通知列表页跳下一条（审查修正）。
// 立即跳会让抽屉换成下一条、停掉这条的生效轮询，同步失败时就看不到「重试同步」。
const nextAfterActivation = ref(false)

const listingId = computed(() => lst.value?.id ?? '')
const title = computed(() => (props.mode === 'review' ? `上架审核　${rv.value?.no ?? ''}` : `挂牌详情　${lst.value?.short_code ?? lst.value?.id ?? ''}`))
const isPendingReview = computed(() => props.mode === 'review' && rv.value?.status === 'pending')
const tags = computed(() => rv.value?.risk_tags ?? [])
const needOpinionForApprove = computed(() => tags.value.some((t) => ['gray', 'low_price', 'below_market_half', 'overhead_increased'].includes(t)))
const canRerun = computed(() => {
  const s = lst.value?.status
  return !!s && ['verifying', 'pending_review', 'listed', 'paused'].includes(s) && !(report.value && ['queued', 'running'].includes(report.value.state))
})
const PAUSE_REVIEW_TEXT: Record<string, string> = { fingerprint: '模型一致性', metering: '计量偏差', reconcile: '对账异常', overhead: '附加提示词增加' }
const reviewMode = computed(() => props.mode === 'listing' && lst.value?.status === 'paused' && REVIEWABLE_PAUSE.includes(lst.value?.pause_reason ?? ''))

const QUICK = [
  { code: 'model_identity', text: '模型一致性不符' },
  { code: 'metering', text: '计量偏差' },
  { code: 'price', text: '价格异常' },
  { code: 'contact_info', text: '展示说明含联系方式' },
]
const pickedReasons = ref<string[]>([])
function pickQuick(q: { code: string; text: string }) {
  if (!pickedReasons.value.includes(q.code)) pickedReasons.value.push(q.code)
  if (!opinion.value.includes(q.text)) opinion.value = opinion.value.trim() ? `${opinion.value.trim()}；${q.text}` : q.text
}

watch(
  () => [props.visible, props.review?.id, props.listing?.id] as const,
  ([v]) => {
    if (v) init()
    else stopPolls()
  },
)
onBeforeUnmount(stopPolls)

function stopPolls() {
  if (pollTimer) clearTimeout(pollTimer)
  if (activatePoll) clearTimeout(activatePoll)
  pollTimer = activatePoll = null
}

async function init() {
  stopPolls()
  opinion.value = ''
  pickedReasons.value = []
  activation.value = ''
  nextAfterActivation.value = false
  report.value = null
  history.value = []
  pricing.value = []
  if (props.mode === 'review' && props.review) {
    rv.value = props.review
    lst.value = props.review.listing
    asset.value = props.review.asset
    seller.value = props.review.seller
    pricing.value = props.review.pricing
    if (props.review.listing.sub_status === 'activating') watchActivation()
  } else if (props.listing) {
    rv.value = null
    lst.value = props.listing
    seller.value = props.listing.seller
    asset.value = null
    loadAsset(props.listing)
    loadPricing(props.listing)
  }
  await loadReports()
}

async function loadAsset(l: AdminListing) {
  try {
    asset.value = await getAdminAsset(l.asset_id, { silent: true })
  } catch {
    asset.value = null
  }
}

/** 在售挂牌没有审核单里的定价表：按挂牌价 + 目录参考价与限价拼一份 */
async function loadPricing(l: AdminListing) {
  try {
    const r = await listModels({ q: l.model_code, page_size: 20 }, { silent: true })
    const m = r.items.find((x) => x.model_code === l.model_code)
    const pr = l.price
    if (!m || !pr) return
    const ratio = (a: number, b: number) => (b ? Math.floor((a * 1_000_000) / b) : 0)
    pricing.value = [
      { item: 'in', listing_micros_per_m: pr.price_in_micros_per_m, ref_micros_per_m: m.ref_price_in_micros_per_m, ratio_to_ref_ppm: ratio(pr.price_in_micros_per_m, m.ref_price_in_micros_per_m), cap_micros_per_m: m.price_cap_in_micros_per_m, floor_micros_per_m: m.price_floor_in_micros_per_m, market_min_micros_per_m: l.market_min?.price_in_micros_per_m ?? null },
      { item: 'out', listing_micros_per_m: pr.price_out_micros_per_m, ref_micros_per_m: m.ref_price_out_micros_per_m, ratio_to_ref_ppm: ratio(pr.price_out_micros_per_m, m.ref_price_out_micros_per_m), cap_micros_per_m: m.price_cap_out_micros_per_m, floor_micros_per_m: m.price_floor_out_micros_per_m, market_min_micros_per_m: l.market_min?.price_out_micros_per_m ?? null },
      { item: 'cache_read', listing_micros_per_m: pr.price_cache_read_micros_per_m, ref_micros_per_m: m.ref_price_cache_read_micros_per_m, ratio_to_ref_ppm: ratio(pr.price_cache_read_micros_per_m, m.ref_price_cache_read_micros_per_m), cap_micros_per_m: null, floor_micros_per_m: null, market_min_micros_per_m: null },
      { item: 'cache_write', listing_micros_per_m: pr.price_cache_write_micros_per_m, ref_micros_per_m: m.ref_price_cache_write_micros_per_m, ratio_to_ref_ppm: ratio(pr.price_cache_write_micros_per_m, m.ref_price_cache_write_micros_per_m), cap_micros_per_m: null, floor_micros_per_m: null, market_min_micros_per_m: null },
    ]
  } catch {
    /* 定价表拿不到时只显示挂牌价 */
  }
}

async function loadReports() {
  if (!listingId.value) return
  reportLoading.value = true
  try {
    const page = await listVerifications({ listing_id: listingId.value, page_size: 20 }, { silent: true })
    history.value = page.items
    // 审核单引用的报告优先；否则用最近一份（进行中的也显示进度）
    const id = rv.value?.report?.id ?? page.items[0]?.id ?? lst.value?.last_report_id
    report.value = id ? await getVerification(id) : null
    if (report.value && ['queued', 'running'].includes(report.value.state)) schedulePoll(report.value.id)
  } catch {
    report.value = null
  } finally {
    reportLoading.value = false
  }
}

function schedulePoll(id: string) {
  if (pollTimer) clearTimeout(pollTimer)
  pollTimer = setTimeout(async () => {
    try {
      const r = await getVerification(id, { silent: true })
      report.value = r
      if (['queued', 'running'].includes(r.state)) schedulePoll(id)
      else {
        const page = await listVerifications({ listing_id: listingId.value, page_size: 20 }, { silent: true })
        history.value = page.items
        // 加测完成后审核单的「能否通过」可能变化
        await refreshReview()
      }
    } catch {
      schedulePoll(id)
    }
  }, 5000)
}

async function viewReport(id: string) {
  reportLoading.value = true
  try {
    report.value = await getVerification(id)
  } finally {
    reportLoading.value = false
  }
}

/* ---------------- 验真：重新验真、灰区裁决 ---------------- */
const rerunning = ref(false)
async function onRerun() {
  if (!lst.value) return
  rerunning.value = true
  try {
    // 已完成的报告：加测一轮（灰区只重跑模型身份组）；没有报告：触发全量验真
    const r = report.value && ['finished', 'error'].includes(report.value.state)
      ? await rerunVerification(report.value.id, { note: '运营重新验真' })
      : await triggerVerification({ listing_id: lst.value.id, scope: 'full', note: '运营重新验真' })
    Message.success('已发起重新验真，旧报告保留在审核记录里')
    report.value = r
    history.value = [r, ...history.value]
    schedulePoll(r.id)
  } catch {
    /* 已提示 */
  } finally {
    rerunning.value = false
  }
}

const decideVisible = ref(false)
const decideKind = ref<'approve' | 'reject'>('approve')
function onDecide(d: 'approve' | 'reject') {
  decideKind.value = d
  decideVisible.value = true
}
async function doDecide(reason: string) {
  if (!report.value) return
  report.value = await decideVerification(report.value.id, { decision: decideKind.value, reason })
  Message.success(decideKind.value === 'approve' ? '复核通过，可继续审核上架' : '已记录复核不通过')
  await refreshReview()
}

/** 审核单动作后重新取一次（can_approve、状态） */
async function refreshReview() {
  emit('changed')
  if (props.mode !== 'review' || !rv.value) return
  try {
    const hit = await getReview(rv.value.id, { silent: true })
    rv.value = hit
    lst.value = hit.listing
  } catch {
    /* 忽略 */
  }
}

/* ---------------- 审核动作 ---------------- */
/** 验真是未裁决的灰区时，「放行灰区并上架 / 驳回」一次填理由，后端同一事务写灰区裁决与审核结论 */
const grayPending = computed(() => report.value?.state === 'finished' && report.value?.verdict === 'gray' && !report.value?.decision)
/** 灰区按钮口径（见 gray-actions.ts）：灰区是唯一阻碍时才能「放行灰区并上架」；驳回选了「模型一致性不符」才同时登记不予放行 */
const grayAct = computed(() =>
  grayActions({ grayPending: grayPending.value, grayDecidable: rv.value?.gray_decidable, canApprove: rv.value?.can_approve, reasons: pickedReasons.value }),
)
const grayApprovable = computed(() => grayAct.value.decideGrayOnApprove)
const grayRejectWith = computed(() => grayAct.value.decideGrayOnReject)
const GRAY_QUICK = ['逐题核对原始回答，与官方模型表现一致，复核通过', '加测后模型身份仍明显不一致，复核不通过']
function useGrayQuick(text: string) {
  opinion.value = text
}
async function onApprove() {
  if (!rv.value || acting.value) return
  if ((needOpinionForApprove.value || grayApprovable.value) && !opinion.value.trim()) {
    Message.warning('存在结论存疑、低价或附加提示词增加时，通过须填写审核意见')
    return
  }
  const gray = grayApprovable.value
  // 通过不再弹二次确认（意见必填时已经填过、按钮文字就是动作本身；上架后仍可暂停或下架）。驳回仍确认。
  acting.value = 'approve'
  try {
    const r = await approveReview(rv.value.id, { opinion: opinion.value.trim(), reasons: pickedReasons.value, decide_gray: gray })
    rv.value = r
    lst.value = r.listing
    Message.success(gray ? '已复核通过，上架生效中' : '审核已通过，上架生效中')
    emit('changed')
    nextAfterActivation.value = true
    watchActivation()
  } catch {
    // 错误提示由请求层统一弹出
  } finally {
    acting.value = ''
  }
}

async function onReject() {
  if (!rv.value) return
  if (!opinion.value.trim()) {
    Message.warning('驳回必须填写原因')
    return
  }
  const gray = grayRejectWith.value
  Modal.confirm({
    title: '驳回',
    content: gray
      ? '确认驳回？卖家需重新验真。'
      : '确认驳回？驳回原因将通知卖家。',
    okText: '驳回',
    okButtonProps: { status: 'danger' },
    onBeforeOk: async () => {
      acting.value = 'reject'
      try {
        rv.value = await rejectReview(rv.value!.id, { opinion: opinion.value.trim(), reasons: pickedReasons.value, decide_gray: gray })
        lst.value = rv.value.listing
        Message.success('已驳回')
        emit('changed')
        emit('processed')
        return true
      } catch {
        return false
      } finally {
        acting.value = ''
      }
    },
  })
}

async function onRequestInfo() {
  if (!rv.value) return
  if (!opinion.value.trim()) {
    Message.warning('要求补充资料必须填写说明')
    return
  }
  acting.value = 'info'
  try {
    rv.value = await requestReviewInfo(rv.value.id, { opinion: opinion.value.trim(), reasons: pickedReasons.value })
    lst.value = rv.value.listing
    Message.success('已要求补充资料，挂牌回到卖家草稿并标「待补充」')
    emit('changed')
    emit('processed')
  } catch {
    /* 已提示 */
  } finally {
    acting.value = ''
  }
}

/** 不等生效结果，先看下一条（这条的生效情况到「挂牌管理」或同步任务里看） */
function skipToNext() {
  nextAfterActivation.value = false
  emit('processed')
}

/** 通过后轮询挂牌：上架生效中 → 已上架；同步失败 → 重试同步 */
function watchActivation(tries = 0) {
  activation.value = 'activating'
  if (activatePoll) clearTimeout(activatePoll)
  activatePoll = setTimeout(async () => {
    const l = lst.value
    if (!l) return
    try {
      const cur = await getAdminListing(l.id, { silent: true })
      lst.value = cur
      if (cur.status === 'listed') {
        activation.value = 'listed'
        emit('changed')
        if (nextAfterActivation.value) {
          nextAfterActivation.value = false
          emit('processed')
        }
        return
      }
      if (cur?.engine_state === 'sync_failed') {
        activation.value = 'failed'
        return
      }
    } catch {
      /* 继续轮询 */
    }
    if (tries < 40) watchActivation(tries + 1)
  }, 3000)
}

const retrying = ref(false)
async function onRetrySync() {
  if (!lst.value) return
  retrying.value = true
  try {
    const page = await listSyncTasks({ object_id: lst.value.id, page_size: 20 })
    const failed = page.items.filter((t) => t.status === 'failed' || t.status === 'abandoned')
    if (!failed.length) {
      Message.info('没有失败的同步任务，请稍后刷新')
    } else {
      for (const t of failed) await retrySyncTask(t.id)
      Message.success('已重试同步')
    }
    watchActivation()
  } catch {
    /* 已提示 */
  } finally {
    retrying.value = false
  }
}

/* ---------------- 在售 / 已暂停挂牌 ---------------- */
const reasonModal = ref<{ visible: boolean; title: string; tip: string; label: string; ok: string; danger: boolean; quick?: string[]; action: (r: string) => Promise<unknown> }>({
  visible: false, title: '', tip: '', label: '原因', ok: '确认', danger: false, action: async () => undefined,
})
function openReason(kind: 'pause' | 'unpause' | 'delist') {
  const l = lst.value
  if (!l) return
  if (kind === 'pause') {
    reasonModal.value = { visible: true, title: '强制暂停', label: '暂停原因', ok: '强制暂停', danger: true,
      tip: '仅暂停此挂牌，立即停止接单，卖家将收到暂停原因。',
      quick: ['模型一致性存疑，暂停复核', '计量偏差复核', '接口地址异常', '卖家违规'],
      action: async (r) => { await forcePauseListing(l.id, { reason: r }); Message.success('已暂停') } }
  } else if (kind === 'unpause') {
    reasonModal.value = { visible: true, title: '解除暂停', label: '复核结论', ok: '解除暂停', danger: false,
      tip: '解除后挂牌恢复上架。',
      quick: ['复核无异常', '卖家已整改', '误判，恢复'],
      action: async (r) => { await unpauseListing(l.id, { reason: r }); Message.success('已解除暂停') } }
  } else {
    reasonModal.value = { visible: true, title: '维持暂停并下架', label: '复核结论', ok: '下架', danger: true,
      tip: '下架后挂牌不能恢复，卖家需重新上架；按确认违规记录。已成交部分如需处理请走争议处理或在用户详情里调账。',
      quick: ['模型一致性复核不通过', '计量偏差属实', '卖家违规'],
      action: async (r) => { await forceDelistListing(l.id, { reason: r, violation: true }); Message.success('已下架') } }
  }
}
async function afterListingAction() {
  emit('changed')
  const l = lst.value
  if (!l) return
  try {
    lst.value = await getAdminListing(l.id, { silent: true })
  } catch {
    /* 忽略 */
  }
}

/* ---------------- 展示 ---------------- */
const sellerDays = computed(() => {
  const s = seller.value?.seller_since
  if (!s) return null
  return Math.max(0, Math.floor((Date.now() - new Date(s).getTime()) / 86_400_000))
})
const ITEM_LABEL: Record<string, string> = { in: '输入', out: '输出', cache_read: '缓存读', cache_write: '缓存写' }
const resolvedIps = computed(() => {
  const g = report.value?.groups.find((x) => x.code === 'address')
  const d = g?.checks?.find((c) => c.code === 'V0-2')?.detail as { resolved_ips?: string[] } | undefined
  return d?.resolved_ips?.length ? d.resolved_ips.join('、') : '—'
})
const statusLabel = computed(() => {
  if (props.mode === 'review' && rv.value) {
    if (activation.value === 'activating' || lst.value?.sub_status === 'activating') return { label: '上架生效中', color: 'orange' }
    if (activation.value === 'listed') return { label: '已上架', color: 'green' }
    return REVIEW_STATUS_LABEL[rv.value.status] ?? { label: rv.value.status, color: 'gray' }
  }
  return null
})
</script>

<template>
  <a-drawer :mask-closable="false" :visible="visible" width="min(760px, 100vw)" :footer="isPendingReview || mode === 'listing' || !!hasPrev || !!hasNext" unmount-on-close @cancel="emit('update:visible', false)">
    <template #title>
      <div class="rd-title">
        <span>{{ title }}</span>
        <a-tag v-if="statusLabel" size="small" :class="['st-tag', `st-tag--${statusLabel.color}`]">{{ statusLabel.label }}</a-tag>
        <StatusTag v-else-if="lst" kind="listing" :value="up(lst.status)" :pause-reason="lst.pause_reason" />
      </div>
    </template>

    <div v-if="lst" class="rd">
      <a-alert v-if="activation === 'activating' && nextAfterActivation" type="info" class="rd-block">
        上架处理中，完成后自动打开下一条。
        <template #action><a-button size="mini" @click="skipToNext">下一条</a-button></template>
      </a-alert>
      <a-alert v-if="activation === 'failed'" type="error" class="rd-block">
        上架未生效，请重试。
        <template #action><a-button size="mini" type="primary" status="danger" :loading="retrying" @click="onRetrySync">重试</a-button></template>
      </a-alert>
      <a-alert v-if="lst.pause_note && lst.status === 'paused'" type="warning" class="rd-block">暂停说明：{{ lst.pause_note }}</a-alert>
      <a-alert v-if="tags.includes('baseline_collect')" type="info" class="rd-block">该模型尚无验真基线，本挂牌的上架验真已采集候选基线。审核通过后，候选基线将设为该模型的验真基线，此后其他卖家的挂牌按它比对；请对照验真报告确认上游确为该模型后再通过。</a-alert>

      <!-- 卖家信息 -->
      <section class="rd-block">
        <div class="st-section-title">卖家信息</div>
        <div class="rd-line">
          <b>{{ seller?.real_name ?? '—' }}</b>
          <span>· {{ kycTypeLabel(seller?.kyc_type) }}实名</span>
          <span v-if="sellerDays !== null">· 开通卖出 {{ sellerDays }} 天</span>
          <span v-if="rv">· 在售挂牌 {{ rv.seller_history.listed }}</span>
          <span class="rd-muted">· {{ seller?.phone_masked }} · <span class="st-num">{{ seller?.id }}</span></span>
        </div>
        <div v-if="rv" class="rd-line rd-muted">
          历史：上架 {{ rv.seller_history.submissions }} 次，驳回 {{ rv.seller_history.rejections }} 次，被暂停 {{ rv.seller_history.system_or_operator_pauses }} 次，模型一致性异常 {{ rv.seller_history.fingerprint_hits }} 次
        </div>
        <div v-if="tags.length" class="rd-line">
          <a-tag v-for="t in tags" :key="t" size="small" :class="['st-tag', `st-tag--${riskTagColor(t)}`]">{{ RISK_TAG_LABEL[t] ?? t }}</a-tag>
          <span v-if="rv?.reused_report" class="rd-muted rd-small">复用 7 天内的验真报告</span>
        </div>
      </section>

      <!-- 资产与挂牌 -->
      <section class="rd-block">
        <div class="st-section-title">资产与挂牌</div>
        <a-descriptions :column="2" size="small" :label-style="{ width: '108px', color: 'var(--st-text-3)' }" bordered>
          <a-descriptions-item label="资产名称">{{ lst.asset_name }}</a-descriptions-item>
          <a-descriptions-item label="来源标签"><SourceTag :source="lst.source_tag" /><span v-if="asset?.endpoint_vendor" class="rd-small"> {{ asset.endpoint_vendor }}</span></a-descriptions-item>
          <a-descriptions-item label="接口地址" :span="2"><span class="st-num rd-break">{{ asset?.base_url ?? (lst as AdminListing).base_url ?? '—' }}</span></a-descriptions-item>
          <a-descriptions-item label="解析到的 IP" :span="2"><span class="st-num">{{ resolvedIps }}</span></a-descriptions-item>
          <a-descriptions-item label="出站代理" :span="2">
            <span :class="{ 'st-num': !!asset?.proxy }">{{ asset ? proxyText(asset.proxy) : '—' }}</span>
            <span v-if="asset?.proxy" class="rd-muted rd-small">（已设置认证信息）</span>
            <div v-if="asset?.pending_change?.kind === 'proxy_change'" class="rd-v-orange rd-small">
              待生效：{{ asset.pending_change.proxy_cleared || !asset.pending_change.proxy ? '取消出站代理' : `变更为 ${proxyText(asset.pending_change.proxy)}` }}（验真中）
            </div>
            <div v-if="proxyFailureSummary(asset?.proxy)" class="rd-warn rd-small">{{ proxyFailureSummary(asset?.proxy) }}</div>
          </a-descriptions-item>
          <a-descriptions-item label="上游协议">{{ lst.protocol === 'anthropic' ? 'Anthropic 格式' : 'OpenAI 格式' }}</a-descriptions-item>
          <a-descriptions-item label="平台模型"><span class="st-num">{{ lst.model_code }}</span></a-descriptions-item>
          <a-descriptions-item label="上游模型名"><span class="st-num">{{ lst.upstream_model }}</span></a-descriptions-item>
          <a-descriptions-item label="挂牌短码"><CopyText v-if="lst.short_code" :text="lst.short_code" /><span v-else>未上架</span></a-descriptions-item>
          <a-descriptions-item label="RPM / TPM"><span class="st-num">{{ formatNumber(lst.rpm_limit) }} / {{ formatNumber(lst.tpm_limit) }}</span></a-descriptions-item>
          <a-descriptions-item label="超时"><span class="st-num">{{ asset ? `${asset.timeout_sec}s（流式首字 ${asset.stream_timeout_sec}s）` : '—' }}</span></a-descriptions-item>
          <a-descriptions-item label="API Key"><span class="st-num">{{ asset?.key_masked ?? '—' }}</span></a-descriptions-item>
          <a-descriptions-item label="同域名其他账号">
            <span :class="{ 'rd-warn': (rv?.same_host_other_sellers ?? 0) > 0 }">{{ rv ? (rv.same_host_other_sellers ? `${rv.same_host_other_sellers} 个` : '无') : '—' }}</span>
          </a-descriptions-item>
          <a-descriptions-item v-if="lst.low_price_watch_until" label="低价观察期" :span="2">截止 {{ formatDate(lst.low_price_watch_until) }}（期间提高模型一致性抽检频次）</a-descriptions-item>
        </a-descriptions>
      </section>

      <!-- 定价 -->
      <section class="rd-block">
        <div class="st-section-title">定价</div>
        <a-table :data="pricing" :pagination="false" size="small" :bordered="false" row-key="item">
          <template #columns>
            <a-table-column title="计费项" :width="80"><template #cell="{ record }">{{ ITEM_LABEL[record.item] }}</template></a-table-column>
            <a-table-column title="卖家挂牌价" align="right"><template #cell="{ record }"><UnitPrice :value="record.listing_micros_per_m" bare primary /></template></a-table-column>
            <a-table-column title="官方参考价（占比）" align="right">
              <template #cell="{ record }"><UnitPrice :value="record.ref_micros_per_m" bare /> <span class="rd-muted">（{{ ppmPct(record.ratio_to_ref_ppm, 0) }}）</span></template>
            </a-table-column>
            <a-table-column title="限价范围" align="right">
              <template #cell="{ record }">
                <span v-if="record.cap_micros_per_m !== null"><UnitPrice :value="record.floor_micros_per_m" bare /> – <UnitPrice :value="record.cap_micros_per_m" bare /></span>
                <span v-else>—</span>
              </template>
            </a-table-column>
            <a-table-column title="市场最低价" align="right"><template #cell="{ record }"><UnitPrice :value="record.market_min_micros_per_m" bare /></template></a-table-column>
          </template>
        </a-table>
        <div class="rd-muted rd-small">单位：¥ / 百万 tokens<span v-if="lst.below_floor">；<span class="rd-warn">低于限价下限</span></span><span v-if="lst.above_cap">；<span class="rd-warn">高于限价上限</span></span></div>
        <!-- 附加提示词 -->
        <a-descriptions :column="2" size="small" class="rd-overhead" :label-style="{ width: '120px', color: 'var(--st-text-3)' }">
          <a-descriptions-item label="附加提示词">
            <a-tag size="small" :class="['st-tag', lst.overhead_bearer === 'buyer' ? 'st-tag--orange' : 'st-tag--green']">{{ OVERHEAD_BEARER_LABEL[lst.overhead_bearer ?? 'seller'] }}</a-tag>
            <span v-if="lst.overhead_bearer_pending" class="rd-warn rd-small"> {{ pendingBearerText(lst.overhead_bearer_pending, lst.overhead_bearer_effective_at) }}</span>
          </a-descriptions-item>
          <a-descriptions-item label="每次固定成本">
            <span class="st-num">{{ lst.overhead_tokens ? perRequestText(lst.overhead_cost_micros, lst.overhead_cost_max_micros) : '—' }}</span>
            <a-tooltip content="按附加量中位数与缓存命中率估算，仅供参考"><icon-question-circle class="rd-muted" /></a-tooltip>
          </a-descriptions-item>
          <a-descriptions-item label="生效区间 / 标准值">
            <span class="st-num">{{ formatOverheadDist(lst.overhead_min_tokens, lst.overhead_tokens) }} / {{ lst.overhead_baseline_tokens === null ? '—' : formatNumber(lst.overhead_baseline_tokens) }}</span>
            <span v-if="lst.overhead_tokens && lst.overhead_median_tokens !== null && lst.overhead_median_tokens !== undefined" class="rd-muted rd-small">
              （中位数 {{ formatNumber(lst.overhead_median_tokens) }}）
            </span>
          </a-descriptions-item>
          <a-descriptions-item v-if="lst.overhead_tokens && cacheHitText(lst.overhead_cache_hit_ppm, lst.overhead_cache_source)" label="缓存命中" :span="2">
            <span class="rd-muted rd-small">{{ cacheHitText(lst.overhead_cache_hit_ppm, lst.overhead_cache_source) }}</span>
          </a-descriptions-item>
          <a-descriptions-item v-if="lst.overhead_unstable" label="附加量不固定" :span="2">
            <!-- 灰色提示，不是驳回理由 -->
            <span class="rd-gray-hint rd-small">{{ OVERHEAD_UNSTABLE_HELP }}不影响验真结论，按需审阅。</span>
          </a-descriptions-item>
          <a-descriptions-item label="最近实测">
            <span class="st-num">{{ lst.overhead_last_tokens === null ? '—' : formatNumber(lst.overhead_last_tokens) }}</span>
            <span v-if="lst.overhead_measured_at" class="rd-muted rd-small">（{{ formatTime(lst.overhead_measured_at, 'MM-DD HH:mm') }}）</span>
          </a-descriptions-item>
        </a-descriptions>
      </section>

      <!-- 验真报告 -->
      <section class="rd-block">
        <VerifyReport :report="report" :loading="reportLoading" :can-rerun="canRerun" :rerunning="rerunning" @rerun="onRerun" @decide="onDecide" />
      </section>

      <!-- 审核记录 -->
      <section class="rd-block">
        <div class="st-section-title">审核记录</div>
        <a-timeline>
          <a-timeline-item v-for="t in rv?.timeline ?? []" :key="t.review_id" :label="formatTime(t.submitted_at, 'MM-DD HH:mm')">
            {{ REVIEW_TYPE_LABEL[t.type] ?? t.type }}提交 →
            <span>{{ REVIEW_STATUS_LABEL[t.status]?.label ?? t.status }}</span>
            <span v-if="t.decided_at" class="rd-muted">（{{ formatTime(t.decided_at, 'MM-DD HH:mm') }}）</span>
            <div v-if="t.opinion" class="rd-muted rd-small">意见：{{ t.opinion }}</div>
          </a-timeline-item>
          <a-timeline-item v-if="!rv && lst.latest_review" :label="formatTime(lst.latest_review.submitted_at, 'MM-DD HH:mm')">
            {{ REVIEW_TYPE_LABEL[lst.latest_review.type] ?? '' }}审核 → {{ REVIEW_STATUS_LABEL[lst.latest_review.status]?.label }}
            <div v-if="lst.latest_review.opinion" class="rd-muted rd-small">意见：{{ lst.latest_review.opinion }}</div>
          </a-timeline-item>
          <a-timeline-item v-for="h in history" :key="h.id" :label="formatTime(h.created_at, 'MM-DD HH:mm')" dot-color="var(--st-text-4)">
            {{ TRIGGER_LABEL[h.trigger] ?? h.trigger }}：
            <span v-if="h.verdict" :class="`rd-v-${VERDICT_LABEL[h.verdict]?.color}`">{{ VERDICT_LABEL[h.verdict]?.label }}</span>
            <span v-else class="rd-muted">{{ h.state === 'running' || h.state === 'queued' ? '进行中' : h.state === 'cancelled' ? '已取消' : '未出结论' }}</span>
            <a v-if="report?.id !== h.id && h.state === 'finished'" class="rd-link" @click="viewReport(h.id)">查看</a>
            <span v-if="report?.id === h.id" class="rd-muted rd-small">（当前查看）</span>
          </a-timeline-item>
        </a-timeline>
      </section>
    </div>

    <template #footer>
      <DrawerNav v-if="hasPrev || hasNext || isPendingReview" :visible="visible" :has-prev="hasPrev" :has-next="hasNext" :show-auto="isPendingReview" class="rd-nav" @prev="emit('prev')" @next="emit('next')" />
      <div v-if="isPendingReview" class="rd-foot">
        <a-textarea v-model="opinion" :max-length="2000" show-word-limit :auto-size="{ minRows: 2, maxRows: 4 }"
          :placeholder="needOpinionForApprove ? '审核意见（存在结论存疑、低价或附加提示词增加，通过时必填）' : '审核意见（驳回、要求补充时必填）'" />
        <div class="rd-foot__row">
          <span class="rd-quick">
            <span class="rd-muted rd-small">驳回原因：</span>
            <a-tag v-for="q in QUICK" :key="q.code" checkable :checked="pickedReasons.includes(q.code)" size="small" @check="pickQuick(q)">{{ q.text }}</a-tag>
          </span>
          <span class="rd-ops">
            <a-button :loading="acting === 'info'" @click="onRequestInfo">要求补充资料</a-button>
            <a-button status="danger" :loading="acting === 'reject'" @click="onReject">驳回</a-button>
            <a-tooltip :content="rv?.approve_block_reason ?? ''" :disabled="rv?.can_approve !== false || grayApprovable">
              <a-button type="primary" :disabled="!grayAct.approveEnabled" :loading="acting === 'approve'" @click="onApprove">{{ grayApprovable ? '复核通过并上架' : '通过并上架' }}</a-button>
            </a-tooltip>
          </span>
        </div>
        <div v-if="grayApprovable" class="rd-quick">
          <span class="rd-muted rd-small">常用复核意见：</span>
          <a-tag v-for="g in GRAY_QUICK" :key="g" checkable size="small" @check="useGrayQuick(g)">{{ g }}</a-tag>
        </div>
        <div v-else-if="rv && !rv.can_approve && (rv.approve_block_reason || report?.verdict === 'fail')" class="rd-muted rd-small">不能通过：{{ report?.verdict === 'fail' ? '验真必检项未通过' : rv.approve_block_reason }}</div>
      </div>
      <div v-else-if="mode === 'listing'" class="rd-foot__row rd-foot__row--end">
        <span v-if="reviewMode" class="rd-muted rd-small rd-grow">系统暂停原因：{{ PAUSE_REVIEW_TEXT[lst?.pause_reason ?? ''] ?? '对账异常' }}。<template v-if="lst?.pause_reason === 'overhead'">解除后以最近实测值 {{ formatNumber(lst.overhead_last_tokens) }} token 作为新标准值。</template></span>
        <a-button v-if="lst?.status === 'listed'" status="danger" @click="openReason('pause')">强制暂停</a-button>
        <template v-if="lst?.status === 'paused'">
          <a-button v-if="lst.pause_reason !== 'seller'" @click="openReason('unpause')">解除暂停</a-button>
          <a-button status="danger" @click="openReason('delist')">维持暂停并下架</a-button>
        </template>
        <a-button @click="emit('update:visible', false)">关闭</a-button>
      </div>
    </template>

    <ReasonModal
      :min-length="2"
      audit
      v-model:visible="reasonModal.visible"
      :title="reasonModal.title"
      :tip="reasonModal.tip"
      :label="reasonModal.label"
      :ok-text="reasonModal.ok"
      :danger="reasonModal.danger"
      :quick="reasonModal.quick"
      :action="reasonModal.action"
      @done="afterListingAction"
    />
    <ReasonModal
      :min-length="2"
      audit
      v-model:visible="decideVisible"
      :title="decideKind === 'approve' ? '存疑结论复核：通过' : '存疑结论复核：不通过'"
      :tip="decideKind === 'approve' ? '复核通过后可继续审核上架，复核意见将通知卖家。' : '复核意见将通知卖家，卖家需重新验真。'"
      label="复核意见"
      :ok-text="decideKind === 'approve' ? '通过' : '不通过'"
      :danger="decideKind === 'reject'"
      :max-length="1000"
      :action="doDecide"
    />
  </a-drawer>
</template>

<style scoped>
.rd-nav { margin-bottom: 8px; }
.rd { display: flex; flex-direction: column; gap: 20px; }
.rd-title { display: flex; align-items: center; gap: 10px; }
.rd-block { display: block; }
.rd-overhead { margin-top: 8px; }
.rd-line { display: flex; flex-wrap: wrap; gap: 6px; align-items: center; font-size: 13px; color: var(--st-text-1); margin-bottom: 6px; }
.rd-muted { color: var(--st-text-3); }
.rd-gray-hint { color: var(--st-text-3); background: var(--st-fill-2, rgba(0, 0, 0, 0.04)); padding: 2px 6px; border-radius: 4px; }
.rd-small { font-size: 12px; }
.rd-warn { color: var(--st-danger); }
.rd-break { word-break: break-all; }
.rd-link { margin-left: 8px; cursor: pointer; color: var(--st-primary-active); font-size: 12px; }
.rd-v-green { color: var(--st-success); }
.rd-v-orange { color: var(--st-warning); }
.rd-v-red { color: var(--st-danger); }
.rd-foot { display: flex; flex-direction: column; gap: 8px; text-align: left; }
.rd-foot__row { display: flex; justify-content: space-between; align-items: center; gap: 12px; }
.rd-foot__row--end { justify-content: flex-end; }
.rd-grow { flex: 1; text-align: left; }
.rd-quick { display: inline-flex; flex-wrap: wrap; gap: 4px; align-items: center; }
.rd-ops { display: inline-flex; gap: 8px; flex-shrink: 0; }
</style>
