<script setup lang="ts">
/**
 * 内容安全命中详情抽屉（草图）。
 * 只看元数据和标签：请求 ID、Key（含平台停用与解除）、项目、挂牌、卖家、来源与服务商请求 ID、标签与等级、该用户近期命中次数、正文留存状态。
 * 查看正文要两人审批：申请人写理由 → 另一位运营批准 → 申请人在有效期内看一次；每次解密写审计。
 * 单管理员模式下提交申请即批准（后端返回 approved，不再弹核对窗口、不二次调审批接口；已排查）。
 * 解密后的正文只放在本组件的局部变量里，关闭弹窗或抽屉即丢弃，不进 store、不写本地存储。
 * 复核结论：确认违规 / 误判 + 必填备注 + 快捷处置（停用该 Key、冻结用户，只在确认违规时）；可设或解除法律保全。
 */
import LabelTag from '../admin2/LabelTag.vue'
import EmptyState from '@/components/EmptyState.vue'
import { computed, reactive, ref, shallowRef, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import dayjs from 'dayjs'
import CopyText from '@/components/CopyText.vue'
import {
  getContentHit,
  holdContentHit,
  requestHitView,
  revealContentHit,
  reviewContentHit,
  reviewHitViewRequest,
  unlockHitKey,
  type HitDetail,
  type HitQuickOp,
  type RevealResponse,
  type ViewRequest,
} from '@/api/admin/content-safety'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import {
  HIT_ACTION,
  HIT_ACTION_HINT,
  HIT_DIRECTION,
  HIT_STAGE,
  HIT_STATUS,
  RISK_LEVEL,
  VIEW_STATUS,
  bodyStatusText,
  hitLabelText,
  providerText,
  reviewFormError,
  viewStateText,
} from '@/utils/content-safety'
import { callTypeLabel, fourEyesText, SAFETY_SUGGESTION, toastErr } from '../admin2/helpers'
import ReasonModal from '@/components/ReasonModal.vue'

const props = defineProps<{ visible: boolean; hitId: string | null; canEdit: boolean }>()
const emit = defineEmits<{ 'update:visible': [boolean]; changed: []; user: [string] }>()

const d = ref<HitDetail | null>(null)
const loading = ref(false)
const loadError = ref(false)

async function load() {
  if (!props.hitId) return
  loading.value = true
  try {
    d.value = await getContentHit(props.hitId)
    resetForm()
    loadError.value = false
  } catch {
    d.value = null
    loadError.value = true
  } finally {
    loading.value = false
  }
}

const t = (v?: string | null) => (v ? formatTime(v, 'YYYY-MM-DD HH:mm:ss') : '—')
const viewRequests = computed<ViewRequest[]>(() => d.value?.view_requests ?? [])
/** 我已有一张待审批的申请时不能再申请（同一人同一记录只能有一张待审批） */
const session = useAdminSessionStore()
const myPending = computed(() => viewRequests.value.some((v) => v.status === 'pending' && v.applicant_id === session.staff?.id))
/** 单管理员模式：申请即批准（后端写审计），提示文案随之变化 */
const approverText = computed(() => fourEyesText('须经其他管理员批准', '填写理由后即可查看'))
const canApply = computed(() => props.canEdit && !!d.value?.body_available && !d.value?.body_purged_at && !myPending.value)

async function after(fn: () => Promise<unknown>, ok: string) {
  await fn()
  Message.success(ok)
  await load()
  emit('changed')
}

/* ---- 申请查看正文 ---- */
const applyVisible = ref(false)
const submitApply = async (reason: string) => {
  const hit = d.value!
  let vr: ViewRequest
  try {
    vr = await requestHitView(hit.id, { reason })
  } catch (e) {
    toastErr(e)
    throw e
  }
  // 单管理员模式下填写理由即批准（返回已批准），可在有效期内查看一次；否则等其他管理员批准
  Message.success(vr.status === 'approved' ? '已批准，可在有效期内查看一次' : `已提交申请，${approverText.value}`)
  await load()
  emit('changed')
}

/* ---- 审批查看申请 ---- */
const reviewTarget = ref<ViewRequest | null>(null)
const reviewDecision = ref<'approve' | 'reject'>('approve')
const reviewVisible = ref(false)
function openViewReview(v: ViewRequest, decision: 'approve' | 'reject') {
  reviewTarget.value = v
  reviewDecision.value = decision
  reviewVisible.value = true
}
const submitViewReview = (note: string) =>
  after(
    () => reviewHitViewRequest(reviewTarget.value!.id, { decision: reviewDecision.value, note: note || undefined }),
    reviewDecision.value === 'approve' ? '已批准，申请人可在有效期内查看一次' : '已驳回',
  ).catch((e) => {
    toastErr(e)
    throw e
  })

/* ---- 查看正文（解密结果只在这里，关闭即丢弃） ---- */
const revealed = shallowRef<RevealResponse | null>(null)
const revealVisible = ref(false)
const revealing = ref('')
async function reveal(v: ViewRequest) {
  if (!d.value) return
  revealing.value = v.id
  try {
    revealed.value = await revealContentHit(d.value.id, { view_request_id: v.id })
    revealVisible.value = true
    void load()
  } catch (e) {
    toastErr(e)
  } finally {
    revealing.value = ''
  }
}
function closeReveal() {
  revealVisible.value = false
  revealed.value = null
}
// 放在 closeReveal 用到的 ref 声明之后：immediate 回调同步执行，提前调用会撞上暂时性死区
watch(
  () => [props.visible, props.hitId],
  () => {
    if (props.visible && props.hitId) load()
    if (!props.visible) closeReveal()
  },
  { immediate: true },
)

/* ---- 复核结论 ---- */
const form = reactive<{ status: '' | 'confirmed' | 'false_positive'; note: string; ops: HitQuickOp[] }>({ status: '', note: '', ops: [] })
const formErr = ref('')
const submitting = ref(false)
function resetForm() {
  Object.assign(form, { status: '', note: '', ops: [] })
  formErr.value = ''
}
watch(
  () => form.status,
  (s) => {
    if (s !== 'confirmed') form.ops = []
  },
)
async function submitReview() {
  formErr.value = reviewFormError(form)
  if (formErr.value || !d.value) return
  submitting.value = true
  try {
    await after(
      () => reviewContentHit(d.value!.id, { status: form.status as 'confirmed' | 'false_positive', note: form.note.trim(), ops: form.ops.length ? form.ops : undefined }),
      '复核结论已提交',
    )
  } catch (e) {
    toastErr(e)
  } finally {
    submitting.value = false
  }
}

/* ---- 法律保全 ---- */
const holdVisible = ref(false)
const holdUntil = ref('')
const releaseVisible = ref(false)
function openHold() {
  holdUntil.value = dayjs().add(1, 'year').format('YYYY-MM-DD')
  holdVisible.value = true
}
const disabledPast = (cur?: Date) => !dayjs(cur).isAfter(dayjs(), 'day')
const submitHold = (reason: string) => {
  if (!holdUntil.value) {
    Message.warning('请选择保全截止日期')
    return Promise.reject(new Error('no until'))
  }
  // 截止日当天结束（北京时间 23:59:59）
  const until = dayjs(holdUntil.value).endOf('day').toISOString()
  return after(() => holdContentHit(d.value!.id, { until, reason }), '已设为法律保全').catch((e) => {
    toastErr(e)
    throw e
  })
}
/* ---- 解除 Key 的平台停用（买家经「联系平台」申请人工复核后） ---- */
const unlockVisible = ref(false)
const submitUnlock = (note: string) =>
  after(() => unlockHitKey(d.value!.id, { note }), '已解除平台停用').catch((e) => {
    toastErr(e)
    throw e
  })
const hitsWindow = computed(() => d.value?.user_hits_window_hours || 24)
const hitsMax = computed(() => d.value?.repeat_max || 3)
const submitRelease = (reason: string) =>
  after(() => holdContentHit(d.value!.id, { reason, release: true }), '已解除法律保全').catch((e) => {
    toastErr(e)
    throw e
  })
</script>

<template>
  <a-drawer :mask-closable="false" :visible="visible" width="min(960px, 100vw)" :footer="false" unmount-on-close @cancel="emit('update:visible', false)">
    <template #title>内容安全命中 {{ d?.id ?? '' }}</template>
    <a-spin :loading="loading" class="hd-spin">
      <template v-if="d">
        <div class="hd-head">
          <LabelTag :map="HIT_STATUS" :value="d.status" />
          <span>{{ HIT_DIRECTION[d.direction] ?? d.direction }} · {{ HIT_STAGE[d.stage] ?? d.stage }}</span>
          <a-tooltip :content="HIT_ACTION_HINT[d.action]"><span class="hd-action">{{ HIT_ACTION[d.action] ?? d.action }}</span></a-tooltip>
          <a-tag v-if="d.legal_hold" size="small" class="st-tag st-tag--blue">法律保全</a-tag>
          <span class="hd-muted">{{ t(d.created_at) }}</span>
        </div>

        <a-descriptions :column="{ xs: 1, md: 2 }" size="small" bordered class="hd-block">
          <a-descriptions-item label="请求 ID"><CopyText :text="d.request_id" /></a-descriptions-item>
          <a-descriptions-item label="用户">
            <a-link @click="emit('user', d.user_id)">{{ d.user_label || d.user_id }}</a-link>
          </a-descriptions-item>
          <a-descriptions-item label="API Key">
            <template v-if="d.api_key_id">
              {{ d.api_key_name || d.api_key_id }}
              <span v-if="d.api_key_status" class="hd-muted">（{{ d.api_key_status === 'active' ? '启用中' : d.api_key_status === 'disabled' ? '已停用' : d.api_key_status }}）</span>
              <a-tooltip v-if="d.api_key_platform_locked" content="平台停用，买家不可自行启用">
                <a-tag size="small" class="st-tag st-tag--red">平台停用</a-tag>
              </a-tooltip>
              <a-button v-if="d.api_key_platform_locked" size="mini" type="text" @click="unlockVisible = true">解除平台停用</a-button>
            </template>
            <span v-else>—</span>
          </a-descriptions-item>
          <a-descriptions-item label="模型">{{ d.model_code }}</a-descriptions-item>
          <a-descriptions-item label="项目">{{ d.project_name || '默认项目' }}</a-descriptions-item>
          <a-descriptions-item label="挂牌">{{ d.listing_short_code || '—' }}</a-descriptions-item>
          <a-descriptions-item label="卖家">{{ d.seller_label || d.seller_id || '—' }}</a-descriptions-item>
          <a-descriptions-item label="调用类型">{{ callTypeLabel(d.call_type) }}{{ d.is_stream ? ' · 流式' : '' }}</a-descriptions-item>
          <a-descriptions-item label="来源">{{ providerText(d.provider) }}</a-descriptions-item>
          <a-descriptions-item label="服务商请求 ID">
            <CopyText v-if="d.provider_request_id" :text="d.provider_request_id" />
            <span v-else>—</span>
          </a-descriptions-item>
          <a-descriptions-item label="标签">
            <a-space wrap :size="4">
              <a-tag v-for="l in d.labels" :key="l" size="small" class="st-tag st-tag--red" :title="l">{{ hitLabelText(l) }}</a-tag>
              <span v-if="!d.labels?.length">—</span>
            </a-space>
          </a-descriptions-item>
          <a-descriptions-item label="风险等级">{{ RISK_LEVEL[d.risk_level] ?? (d.risk_level || '—') }}<template v-if="d.suggestion">（建议{{ SAFETY_SUGGESTION[d.suggestion] ?? d.suggestion }}）</template></a-descriptions-item>
          <a-descriptions-item :label="`该用户近 ${hitsWindow} 小时命中`">
            <a-tooltip :content="`截至现在，按请求 ID 去重；达到 ${hitsMax} 次升级为风控事件`">
              <span :class="{ 'hd-bad': d.user_hits_24h >= hitsMax }">{{ d.user_hits_24h }} 次</span>
            </a-tooltip>
            <router-link v-if="d.risk_event_id" :to="{ path: '/admin/risk', query: { tab: 'events', view: 'all', rule_code: 'content_safety', id: d.risk_event_id } }" class="hd-link">查看风控事件</router-link>
          </a-descriptions-item>
          <a-descriptions-item label="客户端 IP">{{ d.client_ip || '—' }}</a-descriptions-item>
          <a-descriptions-item v-if="d.call_id" label="调用编号"><CopyText :text="d.call_id" /></a-descriptions-item>
        </a-descriptions>

        <!-- 正文 -->
        <div class="hd-sec">正文</div>
        <div class="hd-body">
          <div>
            <icon-lock /> {{ bodyStatusText(d) }}
            <span v-if="d.body_available" class="hd-muted">　{{ d.body_chars }} 字{{ d.body_truncated ? '，超出上限已截断' : '' }}</span>
          </div>
          <a-tooltip :content="`${approverText}；批准后在有效期内可查看一次，每次查看均留存记录`">
            <a-button v-if="canApply" size="small" @click="applyVisible = true">申请查看正文</a-button>
          </a-tooltip>
          <span v-if="myPending" class="hd-muted">查看申请待审批</span>
        </div>
        <div class="hd-muted hd-note">命中正文只用于内容安全复核和依法追溯，不作争议证据。</div>

        <a-table v-if="viewRequests.length" :data="viewRequests" row-key="id" :pagination="false" size="small" class="hd-block" :scroll="{ x: 680 }">
          <template #columns>
            <a-table-column title="申请人" :width="110"><template #cell="{ record }">{{ record.applicant }}</template></a-table-column>
            <a-table-column title="理由"><template #cell="{ record }"><div class="hd-pre">{{ record.reason }}</div></template></a-table-column>
            <a-table-column title="状态" :width="160">
              <template #cell="{ record }">
                <a-tag size="small" :class="['st-tag', `st-tag--${VIEW_STATUS[record.status as keyof typeof VIEW_STATUS]?.color ?? 'gray'}`]">{{ viewStateText(record) }}</a-tag>
                <div v-if="record.reviewer" class="hd-muted">审批 {{ record.reviewer }}{{ record.review_note ? `：${record.review_note}` : '' }}</div>
                <div v-if="record.status === 'approved' && record.expires_at && !record.viewed_at" class="hd-muted">{{ t(record.expires_at) }} 前有效</div>
                <div v-if="record.viewed_at" class="hd-muted">查看于 {{ t(record.viewed_at) }}</div>
              </template>
            </a-table-column>
            <a-table-column title="申请时间" :width="150"><template #cell="{ record }">{{ t(record.created_at) }}</template></a-table-column>
            <a-table-column title="操作" :width="130" fixed="right">
              <template #cell="{ record }">
                <template v-if="record.can_review && props.canEdit">
                  <a-button type="text" size="mini" @click="openViewReview(record, 'approve')">批准</a-button>
                  <a-button type="text" size="mini" status="danger" @click="openViewReview(record, 'reject')">驳回</a-button>
                </template>
                <a-button v-else-if="record.can_reveal" type="text" size="mini" :loading="revealing === record.id" @click="reveal(record)">查看正文</a-button>
                <span v-else class="hd-muted">—</span>
              </template>
            </a-table-column>
          </template>
        </a-table>

        <!-- 复核 -->
        <div class="hd-sec">复核结论</div>
        <a-alert v-if="d.status !== 'pending'" :type="d.status === 'confirmed' ? 'warning' : 'info'" class="hd-block">
          {{ HIT_STATUS[d.status]?.label }}（{{ d.reviewed_by || '—' }}，{{ t(d.reviewed_at) }}）
          <div v-if="d.note">备注：{{ d.note }}</div>
        </a-alert>
        <template v-else-if="props.canEdit">
          <a-form :model="form" layout="vertical" class="hd-form">
            <a-form-item label="结论" required>
              <a-radio-group v-model="form.status">
                <a-radio value="confirmed">确认违规</a-radio>
                <a-radio value="false_positive">误判</a-radio>
              </a-radio-group>
            </a-form-item>
            <a-form-item label="备注" required>
              <a-textarea v-model="form.note" :max-length="500" show-word-limit :auto-size="{ minRows: 2, maxRows: 5 }" placeholder="复核依据（不要摘抄命中原文）" />
            </a-form-item>
            <a-form-item label="快捷处置（与结论一并提交）">
              <a-checkbox-group v-model="form.ops" :disabled="form.status !== 'confirmed'">
                <a-checkbox value="disable_key" :disabled="!d.api_key_id">停用该 API Key</a-checkbox>
                <a-checkbox value="disable_user">禁用账号</a-checkbox>
              </a-checkbox-group>
              <template #extra>仅确认违规时可选，系统将通知用户。</template>
            </a-form-item>
            <div v-if="formErr" class="hd-err">{{ formErr }}</div>
          </a-form>
        </template>
        <div v-else class="hd-muted">待复核（无处理权限）</div>

        <div class="hd-act">
          <template v-if="props.canEdit">
            <a-button v-if="!d.legal_hold" @click="openHold">设为法律保全</a-button>
            <a-button v-else @click="releaseVisible = true">解除法律保全</a-button>
            <a-button v-if="d.status === 'pending'" type="primary" :loading="submitting" @click="submitReview">提交</a-button>
          </template>
          <span v-if="d.legal_hold" class="hd-muted">保全至 {{ t(d.legal_hold_until) }}（{{ d.hold_by || '—' }}：{{ d.hold_reason || '—' }}）</span>
        </div>
      </template>
      <EmptyState v-if="!d && loadError && !loading" title="加载失败"><a-button @click="load()">重试</a-button></EmptyState>
    </a-spin>

    <ReasonModal
      v-model:visible="applyVisible"
      title="申请查看正文"
      label="理由"
      :tip="`提交后${approverText}；批准后在有效期内可查看一次。申请、审批与查看均留存记录。`"
      placeholder="例如：复核是否误判 / 执法机关协查（文号）"
      ok-text="提交申请"
      :submit="submitApply"
    />
    <ReasonModal
      v-model:visible="reviewVisible"
      :title="reviewDecision === 'approve' ? '批准查看正文' : '驳回查看申请'"
      :label="reviewDecision === 'approve' ? '审批意见' : '驳回理由'"
      :required="reviewDecision === 'reject'"
      :danger="reviewDecision === 'reject'"
      :tip="reviewTarget ? `申请人：${reviewTarget.applicant}；理由：${reviewTarget.reason}` : ''"
      :ok-text="reviewDecision === 'approve' ? '批准' : '驳回'"
      :submit="submitViewReview"
    />
    <ReasonModal
      v-model:visible="holdVisible"
      title="设为法律保全"
      label="保全原因"
      tip="法律保全期间正文和元数据都不清除，到期后恢复按留存期限清除。"
      placeholder="例如：执法机关协查文号"
      ok-text="设为法律保全"
      :submit="submitHold"
    >
      <a-form layout="vertical" :model="{}">
        <a-form-item label="保全截止日期" required>
          <a-date-picker v-model="holdUntil" :disabled-date="disabledPast" style="width: 200px" />
        </a-form-item>
      </a-form>
    </ReasonModal>
    <ReasonModal v-model:visible="releaseVisible" title="解除法律保全" label="解除原因" danger ok-text="解除" :submit="submitRelease" />
    <ReasonModal
      v-model:visible="unlockVisible"
      title="解除平台停用"
      label="复核说明"
      tip="解除后买家可自行重新启用该 API Key，系统将通知买家。"
      ok-text="解除"
      :submit="submitUnlock"
    />

    <a-modal :visible="revealVisible" title="命中正文" width="min(860px, 100vw)" :footer="false" unmount-on-close @cancel="closeReveal">
      <a-alert type="warning" class="hd-block">
        本次查看已记录。正文仅在此窗口显示，关闭后不可再次查看，请勿复制、截图或外传。
      </a-alert>
      <template v-if="revealed">
        <div class="hd-sub">输入</div>
        <pre class="hd-mono">{{ revealed.input || '（空）' }}</pre>
        <template v-if="revealed.output">
          <div class="hd-sub">输出（截至命中）</div>
          <pre class="hd-mono">{{ revealed.output }}</pre>
        </template>
        <div v-if="revealed.body_truncated" class="hd-muted">正文超出留存上限，已截断（输入保留最新部分，输出保留末尾部分）。</div>
      </template>
    </a-modal>
  </a-drawer>
</template>

<style scoped>
.hd-spin { display: block; min-height: 200px; }
.hd-head { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 12px; margin-bottom: 12px; font-size: 13px; }
.hd-action { font-weight: 600; cursor: help; }
.hd-block { margin-bottom: 12px; }
.hd-sec { font-weight: 600; margin: 16px 0 8px; font-size: 14px; }
.hd-sub { font-size: 13px; color: var(--st-text-2); margin: 10px 0 4px; }
.hd-muted { font-size: 12px; color: var(--st-text-3); }
.hd-note { margin: 4px 0 8px; }
.hd-bad { color: var(--st-danger); font-weight: 600; }
.hd-err { color: var(--st-danger); font-size: 12px; }
.hd-link { margin-left: 8px; color: var(--st-primary); }
.hd-pre { white-space: pre-wrap; word-break: break-word; }
.hd-body { display: flex; align-items: center; gap: 12px; flex-wrap: wrap; font-size: 13px; }
.hd-form { max-width: 640px; }
.hd-act { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; margin-top: 16px; padding-top: 12px; border-top: 1px solid var(--st-table-line); }
.hd-mono {
  font-family: var(--st-mono);
  font-size: 12px;
  line-height: 18px;
  white-space: pre-wrap;
  word-break: break-word;
  background: var(--st-fill-1, var(--color-fill-1));
  border: 1px solid var(--st-border);
  border-radius: 4px;
  padding: 8px 10px;
  max-height: 360px;
  overflow: auto;
  margin: 0;
}
</style>
