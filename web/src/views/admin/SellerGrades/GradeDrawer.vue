<script setup lang="ts">
/**
 * 卖家等级详情抽屉：头部（生效等级、公式结果、调整）、公式明细（每日结果 / 实时重算）、
 * 每日得分曲线、进入观察 / 暂停的原因、买家分散度、调整记录（超管通过 / 驳回，运营取消 / 撤销）、该卖家的申诉。
 * 超管发起、或单管理员模式下，提交即生效；多名员工时运营发起的仍待超管审批。
 * 「人工调整」弹窗：目标等级（优选 / 正常 / 观察）、1～30 天、理由（卖家能看到）；公式为暂停或违规观察时直接提示不能调高。
 */
import EmptyState from '@/components/EmptyState.vue'
import { computed, reactive, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import CopyText from '@/components/CopyText.vue'
import { IconQuestionCircle } from '@arco-design/web-vue/es/icon'
import GradeTag from '@/components/GradeTag.vue'
import {
  getAdminGrade,
  overrideAction,
  recomputeSellerGrade,
  requestGradeOverride,
  type AdminGradeDetail,
  type GradeOverride,
} from '@/api/admin/trust'
import type { SellerGrade, SellerGradeCode } from '@/api/trust'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatNumber, formatTime } from '@/utils/format'
import {
  APPEAL_TARGET_LABEL,
  CRITERION_LABEL,
  GRADE_LABEL,
  OVERRIDE_END,
  gradeLabel,
  OVERRIDE_STATUS,
  SUSPEND_REASON,
  ppmPct,
} from '@/utils/trust'
import ReasonModal from '@/components/ReasonModal.vue'
import { toastErr } from '../admin2/helpers'
import GroupDrawer from '../AccountLinks/GroupDrawer.vue'
import { ADMIN_APPEAL_STATUS } from '../TrustAppeals/labels'
import CriteriaTable from './CriteriaTable.vue'
import GradeCurve from './GradeCurve.vue'
import DisputeEvidence from './DisputeEvidence.vue'

const props = defineProps<{ visible: boolean; sellerId: string | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; changed: [] }>()
const groupDrawer = ref(false)
const groupId = ref<string | null>(null)
function openGroup(id: string) {
  groupId.value = id
  groupDrawer.value = true
}
const router = useRouter()
const session = useAdminSessionStore()
const isSuper = computed(() => session.role === 'super')
/** 提交即生效：超管发起或单管理员模式 */
const oneStep = computed(() => isSuper.value || session.singleAdmin)
const myId = computed(() => session.staff?.id ?? '')

const d = ref<AdminGradeDetail | null>(null)
const loading = ref(false)
const loadError = ref(false)
const view = ref<'official' | 'live'>('official')
let pending: AbortController | undefined
async function load(page = 1) {
  if (!props.sellerId || !props.visible) return
  pending?.abort()
  const task = new AbortController()
  pending = task
  loading.value = true
  try {
    const result = await getAdminGrade(props.sellerId, { signal: task.signal, query: { page, page_size: 6 } })
    if (task.signal.aborted) return
    if (result.seller_id !== props.sellerId) throw new Error('卖家信息不匹配')
    d.value = result
    if (!d.value.official) view.value = 'live'
    loadError.value = false
  } catch {
    if (task.signal.aborted) return
    d.value = null
    loadError.value = true
  } finally {
    if (!task.signal.aborted) loading.value = false
  }
}
const cur = computed<SellerGrade | null>(() => (view.value === 'live' ? d.value?.live : d.value?.official) ?? null)
const formula = computed<SellerGradeCode>(() => d.value?.live?.grade ?? d.value?.official?.formula_grade ?? 'normal')
/** 硬规则（与后端 hardFloor 同口径，按实时结果）：暂停 → 不能调；违规观察 → 只能观察 */
const hard = computed<{ floor: number; why: string } | null>(() => {
  const g = d.value?.live
  if (!g) return null
  if (g.grade === 'suspended') return { floor: 4, why: '当前为暂停状态，不可人工调高。' }
  if (g.grade === 'watch' && g.criteria?.some((c) => c.key === 'violations' && c.watch_hit))
    return { floor: 3, why: '因违规处置进入观察，处置后 30 天内不可调整为正常或优选。' }
  return null
})
const RANK: Record<SellerGradeCode, number> = { preferred: 1, normal: 2, watch: 3, suspended: 4 }
const liveOverride = computed(() => d.value?.overrides.find((o) => o.status === 'pending' || o.status === 'active') ?? null)

/* ---------- 操作 ---------- */
const busy = ref(false)
function recompute() {
  if (!props.sellerId) return
  const id = props.sellerId
  Modal.confirm({
    title: '重新评定等级',
    content: '将按当前数据重新评定并覆盖今日结果，生效中的人工调整不受影响。',
    onOk: async () => {
      busy.value = true
      try {
        const r = await recomputeSellerGrade(id)
        Message.success(r.changed ? `已重新评定，等级变为「${GRADE_LABEL[r.grade.grade]}」` : '已重新评定，等级无变化')
        emit('changed')
        await load()
      } catch (e) {
        toastErr(e)
      } finally {
        busy.value = false
      }
    },
  })
}

const ovShow = ref(false)
const ov = reactive<{ target: SellerGradeCode; days: number; reason: string }>({ target: 'normal', days: 7, reason: '' })
function openOverride() {
  const opts = (['preferred', 'normal', 'watch'] as SellerGradeCode[]).filter((g) => g !== formula.value && (!hard.value || RANK[g] >= hard.value.floor))
  ov.target = opts[0] ?? 'normal'
  ov.days = 7
  ov.reason = ''
  ovShow.value = true
}
async function submitOverride() {
  if (!props.sellerId) return false
  const reason = ov.reason.trim()
  if (reason.length < 10) {
    Message.warning('理由至少 10 个字')
    return false
  }
  try {
    const o = await requestGradeOverride(props.sellerId, { target_grade: ov.target, days: ov.days, reason })
    emit('changed')
    await load()
    Message.success(o.status === 'active' ? '调整已生效' : '已提交，待超管审批')
    return true
  } catch (e) {
    toastErr(e)
    return false
  }
}

const noteShow = ref(false)
const noteAction = ref<'reject' | 'revoke' | 'cancel'>('reject')
const noteTarget = ref<GradeOverride | null>(null)
const NOTE_TITLE = { reject: '驳回调整', revoke: '撤销调整', cancel: '取消调整' }
function askNote(o: GradeOverride, act: 'reject' | 'revoke' | 'cancel') {
  noteTarget.value = o
  noteAction.value = act
  noteShow.value = true
}
async function submitNote(note: string) {
  if (!noteTarget.value) return
  try {
    await overrideAction(noteTarget.value.id, noteAction.value, note)
    Message.success('已处理')
    emit('changed')
    await load()
  } catch (e) {
    toastErr(e)
    throw e
  }
}
function approve(o: GradeOverride) {
  Modal.confirm({
    title: `审批：调整为「${GRADE_LABEL[o.target_grade]}」${o.days} 天`,
    content: '确认后立即生效并通知卖家，到期恢复系统评定等级。',
    onOk: async () => {
      try {
        await overrideAction(o.id, 'approve')
        Message.success('已通过，调整生效')
        emit('changed')
        await load()
      } catch (e) {
        toastErr(e)
      }
    },
  })
}

const t = (v: string | null | undefined) => (v ? formatTime(v, 'YYYY-MM-DD HH:mm') : '—')
const reasonText = (r: string) =>
  r === 'manual' ? '人工调整' : SUSPEND_REASON[r] ? `暂停：${SUSPEND_REASON[r]}` : `命中：${CRITERION_LABEL[r] ?? r}`
function openAppeal(id: string) {
  router.push({ path: '/admin/seller-grades', query: { tab: 'appeals', status: 'all', seller_id: props.sellerId ?? undefined, id } })
}
watch(
  () => [props.visible, props.sellerId],
  (_, __, cleanup) => {
    cleanup(() => pending?.abort())
    view.value = 'official'
    d.value = null
    loadError.value = false
    ovShow.value = noteShow.value = groupDrawer.value = false
    if (props.visible && props.sellerId) load()
  },
  { immediate: true },
)
</script>

<template>
  <a-drawer :mask-closable="false" :visible="visible" width="min(960px, 100vw)" :footer="false" unmount-on-close @cancel="emit('update:visible', false)">
    <template #title>卖家等级 · {{ d?.display_name || sellerId }}</template>
    <a-spin :loading="loading" class="gd-spin">
      <template v-if="d">
        <!-- 1 头部 -->
        <div class="gd-head">
          <GradeTag v-if="d.official" :badge="{ grade: d.official.grade, is_new: d.official.is_new, computed_at: d.official.computed_at, manual: !!d.official.override }" :tip="false" />
          <span v-if="d.official?.formula_grade && d.official.formula_grade !== d.official.grade">系统评定：{{ GRADE_LABEL[d.official.formula_grade] }}</span>
          <span v-if="d.live && d.official && d.live.grade !== (d.official.formula_grade ?? d.official.grade)" class="gd-warn">实时评定：{{ GRADE_LABEL[d.live.grade] }}</span>
          <span v-if="cur?.suspend_reason" class="gd-bad">{{ SUSPEND_REASON[cur.suspend_reason] ?? cur.suspend_reason }}</span>
          <CopyText :text="d.seller_id" />
          <span class="gd-spacer" />
          <a-button size="small" :loading="busy" @click="recompute">重新评定等级</a-button>
          <a-button size="small" type="primary" :disabled="!!liveOverride" @click="openOverride">人工调整</a-button>
        </div>
        <div v-if="d.storefront" class="gd-shop">
          <router-link v-if="d.storefront.visible" :to="{ name: 'seller-storefront', params: { sellerRef: d.storefront.seller_ref } }" target="_blank" rel="noopener noreferrer">
            查看公开店铺 ↗
          </router-link>
          <span v-else>店铺暂未展示</span>
          <span class="gd-muted">{{ d.storefront.picks.length ? '卖家推荐' : '卖家未设置推荐' }}</span>
          <span v-for="item in d.storefront.picks" :key="item.short_code" class="gd-pick">
            {{ item.model_code }}@{{ item.short_code }}<span v-if="!item.active" class="gd-warn"> · 未展示</span>
          </span>
        </div>
        <a-alert v-if="d.official?.override" type="warning" class="gd-block">
          人工调整为「{{ GRADE_LABEL[d.official.override.target_grade] }}」，至 {{ t(d.official.override.expires_at) }}（{{ d.official.override.override_no }}）；理由：{{ d.official.override.reason }}
        </a-alert>
        <div v-if="liveOverride && liveOverride.status === 'pending'" class="gd-warn gd-block">有一条调整待审批</div>

        <!-- 2 公式明细 -->
        <div class="gd-sec">
          评级明细
          <a-radio-group v-model="view" type="button" size="mini">
            <a-radio value="official" :disabled="!d.official">每日评定</a-radio>
            <a-radio value="live" :disabled="!d.live">实时评定</a-radio>
          </a-radio-group>
          <span class="gd-muted">{{ cur ? `${view === 'live' ? '实时' : cur.grade_day} · 计算于 ${t(cur.computed_at)} · 近 ${cur.window_days} 天` : '' }}</span>
        </div>
        <DisputeEvidence v-if="cur" :key="d.seller_id" :seller-id="d.seller_id" :grade="cur"
          :live="view === 'live'" :page="d.live_disputes" :min-disputes="d.rules.min_disputes"
          @live="view = 'live'" @page="load" />
        <CriteriaTable :criteria="cur?.criteria" />

        <!-- 3 曲线 -->
        <div class="gd-sec">每日得分曲线（近 90 天）</div>
        <GradeCurve :history="d.history" />

        <!-- 4 原因 -->
        <div class="gd-sec">等级变化与原因</div>
        <ul v-if="d.changes.length" class="gd-list">
          <li v-for="c in d.changes.slice().reverse()" :key="c.day">
            {{ c.day }}：{{ GRADE_LABEL[c.from] }} → {{ GRADE_LABEL[c.to] }}
            <span class="gd-muted">{{ c.reasons.length ? c.reasons.map(reasonText).join('、') : '各项指标恢复正常' }}</span>
          </li>
        </ul>
        <div v-else class="gd-muted">近 90 天无等级变化</div>

        <!-- 5 买家分散度 -->
        <div class="gd-sec">买家分散度（近 {{ d.buyers.window_days }} 天）</div>
        <div class="gd-muted gd-block">
          有效请求 {{ formatNumber(d.buyers.total_requests) }}，买家 {{ d.buyers.buyers }} 个；单一买家占比超过 {{ ppmPct(d.buyers.buyer_share_ppm, 0) }} 视为主导买家。
          <a-tooltip :content-style="{ maxWidth: '360px' }">
            <template #content>
              存在主导买家时，成功率与计量一致率取剔除该买家前后的较低值，有效请求中该买家最多按上述占比计入。同一关联账户组的多个账号合并为一个买家<template v-if="d.buyers.self_group_requests">；与卖家同组的买家视同自买，{{ formatNumber(d.buyers.self_group_requests) }} 次请求未计入</template>。
            </template>
            <IconQuestionCircle class="gd-help" />
          </a-tooltip>
        </div>
        <a-table :data="d.buyers.top" row-key="buyer_id" :pagination="false" size="small" :scroll="{ x: 520 }">
          <template #columns>
            <a-table-column title="买家">
              <template #cell="{ record }">
                <CopyText :text="record.buyer_id" />
                <div v-if="record.group_id" class="gd-muted"><a-link @click="openGroup(record.group_id)">关联账户组</a-link> · 合并 {{ record.members }} 个账号</div>
              </template>
            </a-table-column>
            <a-table-column title="有效请求" align="right"><template #cell="{ record }">{{ formatNumber(record.requests) }}</template></a-table-column>
            <a-table-column title="成功" align="right"><template #cell="{ record }">{{ formatNumber(record.success) }}</template></a-table-column>
            <a-table-column title="占比" align="right"><template #cell="{ record }">{{ ppmPct(record.share_ppm) }}</template></a-table-column>
            <a-table-column title="主导买家"><template #cell="{ record }"><span :class="{ 'gd-bad': record.dominant }">{{ record.dominant ? '是' : '—' }}</span></template></a-table-column>
          </template>
        </a-table>

        <!-- 6 调整记录 -->
        <div class="gd-sec">人工调整记录</div>
        <a-table :data="d.overrides" row-key="id" :pagination="false" size="small" :scroll="{ x: 900 }">
          <template #empty><span class="gd-muted">没有调整</span></template>
          <template #columns>
            <a-table-column title="编号 / 发起" :width="190">
              <template #cell="{ record }">
                <div class="gd-mono">{{ record.override_no }}</div>
                <div class="gd-muted">{{ record.requested_by_name }} · {{ t(record.created_at) }}</div>
              </template>
            </a-table-column>
            <a-table-column title="调整" :width="140">
              <template #cell="{ record }">{{ gradeLabel(record.from_grade) }} → {{ gradeLabel(record.target_grade) }}，{{ record.days }} 天</template>
            </a-table-column>
            <a-table-column title="理由"><template #cell="{ record }"><div class="gd-clip" :title="record.reason">{{ record.reason }}</div></template></a-table-column>
            <a-table-column title="状态" :width="200">
              <template #cell="{ record }">
                <span :class="`gd-st is-${OVERRIDE_STATUS[record.status]?.tone ?? 'info'}`">{{ OVERRIDE_STATUS[record.status]?.label ?? record.status }}</span>
                <span v-if="record.end_reason" class="gd-muted">（{{ OVERRIDE_END[record.end_reason] ?? record.end_reason }}）</span>
                <div v-if="record.approver_name" class="gd-muted">{{ record.status === 'rejected' ? '驳回' : '审批' }} {{ record.approver_name }} {{ t(record.approved_at) }}</div>
                <div v-if="record.expires_at" class="gd-muted">至 {{ t(record.expires_at) }}</div>
                <div v-if="record.ended_by_name && record.end_reason" class="gd-muted">{{ record.end_reason === 'canceled' ? '取消' : '撤销' }} {{ record.ended_by_name }} {{ t(record.ended_at) }}</div>
                <div v-if="record.approve_note || record.end_note" class="gd-muted">{{ record.approve_note || record.end_note }}</div>
              </template>
            </a-table-column>
            <a-table-column title="操作" :width="150">
              <template #cell="{ record }">
                <a-space v-if="record.status === 'pending'" wrap>
                  <a-tooltip v-if="isSuper" :content="session.blockedBySelf(record.requested_by) ? '发起人不能审批自己的调整' : ''" :disabled="!session.blockedBySelf(record.requested_by)">
                    <a-button size="mini" type="primary" :disabled="session.blockedBySelf(record.requested_by)" @click="approve(record)">通过</a-button>
                  </a-tooltip>
                  <a-button v-if="isSuper && record.requested_by !== myId" size="mini" status="danger" @click="askNote(record, 'reject')">驳回</a-button>
                  <a-button v-if="record.requested_by === myId" size="mini" @click="askNote(record, 'cancel')">取消</a-button>
                </a-space>
                <a-button v-else-if="record.status === 'active' && (isSuper || record.requested_by === myId)" size="mini" status="warning" @click="askNote(record, 'revoke')">撤销</a-button>
                <span v-else class="gd-muted">—</span>
              </template>
            </a-table-column>
          </template>
        </a-table>

        <!-- 7 申诉 -->
        <template v-if="d.appeals.length">
          <div class="gd-sec">该卖家的申诉</div>
          <ul class="gd-list">
            <li v-for="a in d.appeals" :key="a.id">
              <a-link @click="openAppeal(a.id)">{{ a.appeal_no }}</a-link>
              · {{ APPEAL_TARGET_LABEL[a.target] ?? a.target }}{{ a.short_code ? ` ${a.short_code}` : '' }} · {{ ADMIN_APPEAL_STATUS[a.status]?.label ?? a.status }}
              <span class="gd-muted">{{ t(a.created_at) }}</span>
            </li>
          </ul>
        </template>
      </template>
      <EmptyState v-if="!d && loadError && !loading" title="加载失败"><a-button @click="load()">重试</a-button></EmptyState>
    </a-spin>

    <a-modal :mask-closable="false" v-model:visible="ovShow" title="人工调整等级" :on-before-ok="submitOverride" :ok-text="oneStep ? '确认生效' : '提交审批'" width="min(520px, calc(100vw - 32px))" unmount-on-close>
      <a-alert type="info" class="gd-block">{{ oneStep ? '确认后立即生效，有效期自确认起计算，到期恢复系统评定等级，期间对外标注「人工调整」。' : '提交后须经超管审批，有效期自审批通过起计算，到期恢复系统评定等级，期间对外标注「人工调整」。' }}</a-alert>
      <a-alert v-if="hard" type="warning" class="gd-block">{{ hard.why }}</a-alert>
      <a-form :model="ov" layout="vertical">
        <a-form-item label="目标等级" required>
          <a-radio-group v-model="ov.target" type="button">
            <a-radio v-for="g in ['preferred', 'normal', 'watch'] as SellerGradeCode[]" :key="g" :value="g" :disabled="g === formula || (!!hard && RANK[g] < hard.floor)">
              {{ GRADE_LABEL[g] }}
            </a-radio>
          </a-radio-group>
          <div class="gd-muted">系统评定：{{ GRADE_LABEL[formula] }}。暂停等级不可人工设置。</div>
        </a-form-item>
        <a-form-item label="有效期（天）" required>
          <a-input-number v-model="ov.days" :min="1" :max="30" :step="1" style="width: 140px" />
        </a-form-item>
        <a-form-item label="调整理由" extra="10～500 字，卖家可见" required>
          <a-textarea v-model="ov.reason" :max-length="500" show-word-limit :auto-size="{ minRows: 3, maxRows: 6 }" />
        </a-form-item>
      </a-form>
    </a-modal>
    <ReasonModal
      v-model:visible="noteShow"
      :title="NOTE_TITLE[noteAction]"
      :label="noteAction === 'cancel' ? '备注' : '理由'"
      :required="noteAction !== 'cancel'"
      :danger="noteAction !== 'cancel'"
      :tip="noteAction === 'revoke' ? '撤销后立即恢复系统评定等级，并通知卖家。' : undefined"
      :submit="submitNote"
    />
    <GroupDrawer v-model:visible="groupDrawer" :group-id="groupId" />
  </a-drawer>
</template>

<style scoped>
.gd-spin { display: block; min-height: 200px; }
.gd-head { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 12px; margin-bottom: 12px; font-size: 13px; }
.gd-spacer { flex: 1; }
.gd-shop { display: flex; align-items: center; flex-wrap: wrap; gap: 6px 12px; font-size: 13px; margin-bottom: 16px; }
.gd-shop a { color: var(--st-primary-fill); }
.gd-pick { font-size: 12px; background: var(--color-fill-2); padding: 3px 6px; border-radius: 4px; overflow-wrap: anywhere; }
.gd-block { margin-bottom: 12px; }
.gd-sec { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 12px; font-weight: 600; margin: 18px 0 8px; font-size: 14px; }
.gd-muted { font-size: 12px; color: var(--st-text-3); font-weight: normal; }
.gd-warn { color: var(--st-warning); font-size: 13px; }
.gd-bad { color: var(--st-danger); }
.gd-mono { font-family: var(--st-mono); font-size: 12px; }
.gd-list { margin: 0; padding-left: 18px; font-size: 13px; line-height: 22px; }
.gd-clip { display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; word-break: break-all; }
.gd-st.is-warning { color: var(--st-warning); }
.gd-st.is-success { color: var(--st-success); }
.gd-st.is-danger { color: var(--st-danger); }
.gd-st.is-info { color: var(--st-text-2); }
.gd-help { color: var(--st-text-3); cursor: help; margin-left: 4px; vertical-align: -2px; }
</style>
