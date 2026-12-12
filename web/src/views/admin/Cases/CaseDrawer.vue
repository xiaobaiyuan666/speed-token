<script setup lang="ts">
/**
 * 违约认定详情抽屉。按状态与后端给的 can 显示操作：
 * - 草稿：编辑证据包（结构化样本：请求摘要、卖家接口响应摘要、对照基线、差异说明、时间 + 对照基线版本、运营说明、附件）、披露、撤销（必填原因，解除暂挂）。
 * - 已披露 / 已申诉：看卖家申诉；卖家要求复测的先登记复测结果；运营出结论（成立 / 不成立 + 依据，成立可把冲正时段收窄）。
 *   申诉期内卖家没申诉不能出结论（conclude_blocker 给原因）。
 * - 超管出结论或单管理员模式下，出结论即结案（成立的对结论时段内明细全额冲正，investigation）。
 * - 待复核（只剩多名员工时运营出的结论）：超管复核通过 / 退回（复核人不能是出结论的人，can.review 已排除）。
 * 证据包披露后不能再改。L4 清退照旧在用户管理里人工处理，这里只给提示和入口。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import StatusTag from '@/components/StatusTag.vue'
import CopyText from '@/components/CopyText.vue'
import {
  cancelCase,
  concludeCase,
  discloseCase,
  getAdminCase,
  retestCase,
  reviewCase,
  updateCaseEvidence,
  type CaseDTO,
  type CaseFile,
  type CaseResult,
  type CaseSample,
  type RetestResult,
} from '@/api/admin/cases'
import type { AdminUploadedFile } from '@/api/admin/files'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import { PAUSE_REASON } from '@/utils/status'
import {
  CASE_RESULT_LABEL,
  CASE_STATUS,
  CASE_STEPS,
  RETEST_RESULT_LABEL,
  SAMPLE_MAX,
  caseStep,
  cleanSample,
  deadlineText,
  emptySample,
  narrowError,
  sampleError,
} from '@/utils/cases'
import { fourEyesText, toastErr, up } from '../admin2/helpers'
import AdminUpload from '../admin2/AdminUpload.vue'
import LabelTag from '../admin2/LabelTag.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import UserDrawer from '../Users/UserDrawer.vue'

const props = defineProps<{ visible: boolean; caseId: string | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; changed: [CaseDTO] }>()

const session = useAdminSessionStore()
const sellerDrawer = ref(false)
const isSuper = computed(() => session.role === 'super')
/** 出结论即结案：超管出结论或单管理员模式 */
const oneStep = computed(() => isSuper.value || session.singleAdmin)

const c = ref<CaseDTO | null>(null)
const loading = ref(false)

async function load() {
  if (!props.caseId) return
  loading.value = true
  try {
    set(await getAdminCase(props.caseId))
  } catch {
    c.value = null
  } finally {
    loading.value = false
  }
}
watch(
  () => [props.visible, props.caseId],
  () => {
    if (props.visible && props.caseId) load()
  },
  { immediate: true },
)

function set(v: CaseDTO, notify = false) {
  c.value = v
  resetForms(v)
  if (notify) emit('changed', v)
}

/* ---------------- 证据包（草稿期） ---------------- */

interface EditSample extends CaseSample {
  _k: number
  atTs?: number
}
let seq = 0
const toEdit = (s: CaseSample): EditSample => ({ ...emptySample(), ...s, request_id: s.request_id ?? '', _k: ++seq, atTs: s.at ? new Date(s.at).getTime() : undefined })
const toUpload = (f: CaseFile): AdminUploadedFile => ({ ...f, purpose: 'case_evidence', created_at: '' })

const ev = reactive({ summary: '', baseline_version: '', note: '', samples: [] as EditSample[], files: [] as AdminUploadedFile[] })
const evErr = ref('')
const saving = ref(false)
let evSnapshot = ''
const evPayload = () => ({
  summary: ev.summary.trim(),
  baseline_version: ev.baseline_version.trim(),
  note: ev.note.trim(),
  samples: ev.samples.map((s) => cleanSample({ ...s, at: s.atTs ? new Date(s.atTs).toISOString() : undefined })),
  file_keys: ev.files.map((f) => f.key),
})
const evDirty = computed(() => !!c.value?.can?.edit_evidence && JSON.stringify(evPayload()) !== evSnapshot)

function addSample() {
  if (ev.samples.length >= SAMPLE_MAX) return Message.warning(`样本最多 ${SAMPLE_MAX} 条`)
  ev.samples.push(toEdit(emptySample()))
}
function removeSample(i: number) {
  ev.samples.splice(i, 1)
}

function evValidate(): boolean {
  evErr.value = ''
  if ([...ev.summary.trim()].length < 5) evErr.value = '立案摘要至少 5 个字'
  for (let i = 0; i < ev.samples.length && !evErr.value; i++) evErr.value = sampleError(ev.samples[i], i)
  return !evErr.value
}

async function saveEvidence(quiet = false): Promise<boolean> {
  const cur = c.value
  if (!cur || !evValidate()) return false
  saving.value = true
  try {
    set(await updateCaseEvidence(cur.id, evPayload(), { silent: true }), true)
    if (!quiet) Message.success('证据包已保存（卖家还看不到）')
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    saving.value = false
  }
}

function confirmDisclose() {
  const cur = c.value
  if (!cur) return
  if (!ev.samples.length) {
    evErr.value = '证据包至少要有一条样本才能披露'
    return
  }
  if (!evValidate()) return
  Modal.confirm({
    title: '披露证据包给卖家？',
    content: `披露后卖家可查看全部证据（${ev.samples.length} 条样本、${ev.files.length} 个附件），证据包不可修改；卖家有 5 个工作日申诉期，系统将通知卖家。`,
    okText: '保存并披露',
    onBeforeOk: async () => {
      if (evDirty.value && !(await saveEvidence(true))) return false
      try {
        set(await discloseCase(cur.id, { silent: true }), true)
        Message.success('已披露，卖家已收到通知')
        return true
      } catch (e) {
        toastErr(e)
        return false
      }
    },
  })
}

const cancelVisible = ref(false)
async function doCancel(reason: string) {
  const cur = c.value
  if (!cur) return
  try {
    set(await cancelCase(cur.id, { reason }, { silent: true }), true)
    Message.success('已撤销，涉事明细的暂挂已解除')
  } catch (e) {
    toastErr(e)
    throw e
  }
}

/* ---------------- 复测登记 ---------------- */

const rt = reactive({ result: 'confirmed' as RetestResult, note: '', files: [] as AdminUploadedFile[], performedTs: undefined as number | undefined })
const rtErr = ref('')
const rtSaving = ref(false)
async function submitRetest() {
  const cur = c.value
  if (!cur) return
  rtErr.value = [...rt.note.trim()].length < 5 ? '复测说明至少 5 个字：写明复测方式、样本数、结果' : ''
  if (rtErr.value) return
  rtSaving.value = true
  try {
    set(
      await retestCase(
        cur.id,
        { result: rt.result, note: rt.note.trim(), file_keys: rt.files.map((f) => f.key), performed_at: rt.performedTs ? new Date(rt.performedTs).toISOString() : undefined },
        { silent: true },
      ),
      true,
    )
    Message.success('复测结果已登记')
  } catch (e) {
    toastErr(e)
  } finally {
    rtSaving.value = false
  }
}

/* ---------------- 出结论 ---------------- */

const cl = reactive({ result: 'upheld' as CaseResult, basis: '', narrow: false, range: [] as number[] })
const clErr = reactive<Record<string, string>>({})
const clSaving = ref(false)
function submitConclude() {
  const cur = c.value
  if (!cur) return
  Object.keys(clErr).forEach((k) => delete clErr[k])
  if ([...cl.basis.trim()].length < 10) clErr.basis = '结论依据至少 10 个字：引用哪几条样本、复测结果、卖家申诉为什么成立或不成立'
  let from: string | undefined
  let to: string | undefined
  if (cl.result === 'upheld' && cl.narrow) {
    from = cl.range[0] ? new Date(cl.range[0]).toISOString() : undefined
    to = cl.range[1] ? new Date(cl.range[1]).toISOString() : undefined
    const ne = narrowError(cur.period_from, cur.period_to, from, to)
    if (ne) clErr.range = ne
  }
  if (Object.keys(clErr).length) return
  Modal.confirm({
    title: `出结论：${CASE_RESULT_LABEL[cl.result]}`,
    content:
      cl.result === 'upheld'
        ? `${oneStep.value ? '确认后即结案，' : fourEyesText('提交后等超管复核（不能是出结论的人）；复核通过才', '确认后才')}对${cl.narrow ? '收窄后时段' : '涉事时段'}内该挂牌的成交明细全额冲正（买家按原来源退回，已结算或已转余额的记卖家欠款），操作不可撤销。`
        : (oneStep.value ? '确认后即结案' : fourEyesText('提交后等超管复核；复核通过即结案', '确认后即结案')) + '并解除这些明细的暂挂。',
    okText: oneStep.value ? '确认并结案' : '提交结论',
    okButtonProps: oneStep.value && cl.result === 'upheld' ? { status: 'danger' } : undefined,
    onBeforeOk: async () => {
      clSaving.value = true
      try {
        const done = await concludeCase(cur.id, { result: cl.result, basis: cl.basis.trim(), period_from: from, period_to: to }, { silent: true })
        set(done, true)
        Message.success(done.status === 'closed' ? '已结案' : fourEyesText('结论已提交，等超管复核', '结论已提交'))
        return true
      } catch (e) {
        toastErr(e)
        return false
      } finally {
        clSaving.value = false
      }
    },
  })
}

/* ---------------- 超管复核 ---------------- */

const returnVisible = ref(false)
function confirmApprove() {
  const cur = c.value
  if (!cur?.conclusion) return
  const upheld = cur.conclusion.result === 'upheld'
  const st = cur.concluded_entries ?? cur.entries
  Modal.confirm({
    title: `复核通过：${CASE_RESULT_LABEL[cur.conclusion.result]}`,
    content: upheld
      ? `确认后将对结论时段内 ${st.count} 条成交明细（成交额约 ¥${(st.gross_micros / 1e6).toFixed(2)}）全额冲正，款项退回买家，已结算部分记为卖家欠款。结案后通知卖家，操作不可撤销。`
      : '结案并解除相关暂挂，通知卖家结论，操作不可撤销。',
    okText: '通过并结案',
    okButtonProps: upheld ? { status: 'danger' } : undefined,
    onBeforeOk: async () => {
      try {
        set(await reviewCase(cur.id, { decision: 'approve' }, { silent: true }), true)
        Message.success('已结案')
        return true
      } catch (e) {
        toastErr(e)
        return false
      }
    },
  })
}
async function doReturn(note: string) {
  const cur = c.value
  if (!cur) return
  try {
    set(await reviewCase(cur.id, { decision: 'return', note }, { silent: true }), true)
    Message.success('已退回，运营改结论')
  } catch (e) {
    toastErr(e)
    throw e
  }
}

function resetForms(v: CaseDTO) {
  ev.summary = v.summary
  ev.baseline_version = v.evidence?.baseline_version ?? ''
  ev.note = v.evidence?.note ?? ''
  ev.samples = (v.evidence?.samples ?? []).map(toEdit)
  ev.files = (v.evidence?.files ?? []).map(toUpload)
  evErr.value = ''
  evSnapshot = JSON.stringify(evPayload())
  Object.assign(rt, { result: v.retest?.result ?? 'confirmed', note: v.retest?.note ?? '', files: (v.retest?.files ?? []).map(toUpload), performedTs: v.retest?.performed_at ? new Date(v.retest.performed_at).getTime() : undefined })
  rtErr.value = ''
  Object.assign(cl, { result: 'upheld', basis: '', narrow: false, range: [new Date(v.period_from).getTime(), new Date(v.period_to).getTime()] })
  Object.keys(clErr).forEach((k) => delete clErr[k])
}

function close() {
  if (evDirty.value) {
    Modal.confirm({ title: '证据包有改动还没保存', content: '关闭会丢掉这些改动。', okText: '仍然关闭', onOk: () => emit('update:visible', false) })
    return
  }
  emit('update:visible', false)
}

const pauseLabel = (x?: string) => (x ? ((PAUSE_REASON as Record<string, string>)[x] ?? x) : '—')
const periodText = (f: string | null | undefined, t: string | null | undefined) => (f && t ? `${formatTime(f, 'YYYY-MM-DD HH:mm')} ~ ${formatTime(t, 'YYYY-MM-DD HH:mm')}` : '—')
const disabledFuture = (d?: Date) => !!d && d.getTime() > Date.now()
const sampleRows = computed(() => (c.value?.evidence?.samples ?? []).map((s, i) => ({ ...s, _i: i })))
const step = computed(() => (c.value ? caseStep(c.value.status, !!c.value.appeal) : 1))
const outcomeUpheld = computed(() => c.value?.status === 'closed' && c.value.conclusion?.result === 'upheld')
</script>

<template>
  <a-drawer :mask-closable="false" :visible="visible" width="min(760px, 100vw)" :footer="false" unmount-on-close @cancel="close">
    <template #title>
      <div class="cd-title">
        违约认定 <span v-if="c" class="st-num">{{ c.id }}</span>
        <LabelTag v-if="c" :map="CASE_STATUS" :value="c.status" />
        <a-tag v-if="c" size="small" class="st-tag st-tag--red">{{ c.kind_label }}</a-tag>
      </div>
    </template>
    <a-spin :loading="loading" class="cd-spin">
      <template v-if="c">
        <a-steps v-if="c.status !== 'cancelled'" :current="step" size="small" class="cd-steps" label-placement="vertical">
          <a-step v-for="s in CASE_STEPS" :key="s">{{ s }}</a-step>
        </a-steps>

        <a-alert v-if="c.status === 'cancelled' && c.cancel" type="info" class="cd-alert">
          已撤销（{{ formatTime(c.cancel.at) }}<template v-if="!session.singleAdmin">，{{ c.cancel.by_name || '—' }}</template>）：{{ c.cancel.reason }}。相关暂挂已解除。
        </a-alert>
        <a-alert v-else-if="c.status === 'draft'" type="warning" class="cd-alert">
          草稿（卖家不可见）。涉事时段内 {{ c.entries.held_count }} 条明细已暂挂，证据包至少包含一条样本后方可披露；撤销后暂挂解除。
        </a-alert>
        <a-alert v-else-if="c.conclude_blocker && (c.status === 'disclosed' || c.status === 'appealed')" type="info" class="cd-alert">
          {{ c.conclude_blocker }}
        </a-alert>

        <a-descriptions :column="2" size="small" bordered>
          <a-descriptions-item label="挂牌">
            <div>{{ c.listing.name }} / <span class="st-num">{{ c.listing.model_code }}</span><span v-if="c.listing.short_code" class="cd-sub"> · {{ c.listing.short_code }}</span></div>
            <div class="cd-sub"><CopyText :text="c.listing.id" /> <StatusTag kind="listing" :value="up(c.listing.status)" /></div>
          </a-descriptions-item>
          <a-descriptions-item label="卖家">
            <div>{{ c.seller_name || '—' }}</div>
            <CopyText :text="c.seller_id" />
          </a-descriptions-item>
          <a-descriptions-item label="涉事时段" :span="2">{{ periodText(c.period_from, c.period_to) }}</a-descriptions-item>
          <a-descriptions-item label="涉事明细">
            {{ c.entries.count }} 条 · <Money :value="c.entries.gross_micros" />
          </a-descriptions-item>
          <a-descriptions-item label="暂挂中">
            {{ c.entries.held_count }} 条 · <Money :value="c.entries.held_gross_micros" />
          </a-descriptions-item>
          <a-descriptions-item label="立案">{{ formatTime(c.opened_at) }}<span class="cd-sub"> · {{ c.opened_by }}</span></a-descriptions-item>
          <a-descriptions-item label="披露 / 申诉截止">
            <template v-if="c.disclosed_at">{{ formatTime(c.disclosed_at, 'MM-DD HH:mm') }}<div class="cd-sub">{{ deadlineText(c.appeal_deadline) }}</div></template>
            <span v-else class="cd-sub">未披露</span>
          </a-descriptions-item>
          <a-descriptions-item v-if="c.pause_ref?.paused_at" label="立案时的暂停" :span="2">
            {{ pauseLabel(c.pause_ref.pause_reason) }}（{{ formatTime(c.pause_ref.paused_at, 'MM-DD HH:mm') }}）<span v-if="c.pause_ref.pause_note">：{{ c.pause_ref.pause_note }}</span>
            <div v-if="c.pause_ref.seller_note" class="cd-sub">卖家当时的说明：{{ c.pause_ref.seller_note }}</div>
          </a-descriptions-item>
        </a-descriptions>

        <!-- 证据包：草稿期可编辑 -->
        <div class="st-section-title">证据包</div>
        <template v-if="c.can?.edit_evidence">
          <a-form layout="vertical" :model="ev" class="cd-form">
            <a-form-item label="立案摘要" required>
              <a-textarea v-model="ev.summary" :max-length="2000" show-word-limit :auto-size="{ minRows: 2, maxRows: 6 }" />
            </a-form-item>
            <div class="cd-grid st-m-cols-1">
              <a-form-item label="对照版本" help="如官方接口、对照模型版本与采集日期">
                <a-input v-model="ev.baseline_version" :max-length="200" />
              </a-form-item>
              <a-form-item label="附件" help="验真、抽检报告截图等；披露后卖家可见">
                <AdminUpload v-model="ev.files" purpose="case_evidence" :max="20" />
              </a-form-item>
            </div>
            <a-form-item label="运营说明" help="证据怎么来的（验真报告、抽检、争议样本）、怎么对照；题目可脱敏，但要足以让卖家复核">
              <a-textarea v-model="ev.note" :max-length="5000" show-word-limit :auto-size="{ minRows: 2, maxRows: 8 }" />
            </a-form-item>

            <div class="cd-samples__head">
              <b>样本（{{ ev.samples.length }} 条）</b>
              <a-button size="small" @click="addSample"><template #icon><icon-plus /></template>加一条样本</a-button>
            </div>
            <div v-if="!ev.samples.length" class="cd-empty">暂无样本，披露前至少添加一条。</div>
            <div v-for="(s, i) in ev.samples" :key="s._k" class="cd-sample">
              <div class="cd-sample__head">
                <b>样本 {{ i + 1 }}</b>
                <a-input v-model="s.request_id" size="small" placeholder="请求 ID（可选，req_…）" :max-length="64" class="cd-sample__rid" />
                <a-date-picker v-model="s.atTs" size="small" show-time value-format="timestamp" placeholder="请求时间（可选）" :disabled-date="disabledFuture" class="cd-sample__at" />
                <a-link status="danger" class="cd-sample__del" @click="removeSample(i)">删除</a-link>
              </div>
              <div class="cd-grid st-m-cols-1">
                <a-textarea v-model="s.request_summary" placeholder="请求摘要（可脱敏）" :max-length="4000" :auto-size="{ minRows: 2, maxRows: 6 }" />
                <a-textarea v-model="s.response_summary" placeholder="卖家接口响应摘要" :max-length="4000" :auto-size="{ minRows: 2, maxRows: 6 }" />
                <a-textarea v-model="s.baseline" placeholder="对照结果（官方接口返回）" :max-length="4000" :auto-size="{ minRows: 2, maxRows: 6 }" />
                <a-textarea v-model="s.diff" placeholder="差异说明" :max-length="4000" :auto-size="{ minRows: 2, maxRows: 6 }" />
              </div>
            </div>
            <a-alert v-if="evErr" type="error" class="cd-alert">{{ evErr }}</a-alert>
            <div class="cd-btns">
              <a-button v-if="c.can?.cancel" status="danger" @click="cancelVisible = true">撤销立案</a-button>
              <a-button :loading="saving" :disabled="!evDirty" @click="saveEvidence()">保存证据包</a-button>
              <a-button v-if="c.can?.disclose || (c.can?.edit_evidence && ev.samples.length > 0)" type="primary" @click="confirmDisclose">{{ evDirty ? '保存并披露' : '披露给卖家' }}</a-button>
            </div>
          </a-form>
        </template>
        <template v-else>
          <div class="cd-block">
            <div class="cd-pre">{{ c.summary }}</div>
            <div v-if="c.evidence?.baseline_version" class="cd-sub">对照版本：{{ c.evidence.baseline_version }}</div>
            <div v-if="c.evidence?.note" class="cd-pre cd-gap">{{ c.evidence.note }}</div>
            <div v-if="c.evidence?.files?.length" class="cd-files">
              附件：<a v-for="f in c.evidence.files" :key="f.key" :href="f.preview_url" target="_blank" rel="noopener"><icon-file /> {{ f.name }}</a>
            </div>
          </div>
          <a-table :data="sampleRows" row-key="_i" size="small" :pagination="false" :scroll="{ x: 900 }">
            <template #columns>
              <a-table-column title="#" :width="44"><template #cell="{ rowIndex }">{{ rowIndex + 1 }}</template></a-table-column>
              <a-table-column title="请求 / 时间" :width="150">
                <template #cell="{ record }">
                  <div class="st-num cd-sub">{{ record.request_id || '—' }}</div>
                  <div class="cd-sub">{{ record.at ? formatTime(record.at, 'MM-DD HH:mm') : '' }}</div>
                </template>
              </a-table-column>
              <a-table-column title="请求摘要"><template #cell="{ record }"><div class="cd-pre">{{ record.request_summary }}</div></template></a-table-column>
              <a-table-column title="卖家响应摘要"><template #cell="{ record }"><div class="cd-pre">{{ record.response_summary }}</div></template></a-table-column>
              <a-table-column title="对照结果"><template #cell="{ record }"><div class="cd-pre">{{ record.baseline }}</div></template></a-table-column>
              <a-table-column title="差异说明"><template #cell="{ record }"><div class="cd-pre">{{ record.diff }}</div></template></a-table-column>
            </template>
          </a-table>
        </template>

        <!-- 卖家申诉 -->
        <template v-if="c.status !== 'draft' && c.status !== 'cancelled'">
          <div class="st-section-title">卖家申诉</div>
          <div v-if="c.appeal" class="cd-block">
            <div class="cd-sub">
              {{ formatTime(c.appeal.appealed_at) }}
              <a-tag v-if="c.appeal.request_retest" size="small" class="st-tag st-tag--orange">要求复测</a-tag>
              <span v-if="c.appeal_open">（截止前卖家还可修改）</span>
            </div>
            <div class="cd-pre">{{ c.appeal.text }}</div>
            <div v-if="c.appeal.files.length" class="cd-files">
              附件：<a v-for="f in c.appeal.files" :key="f.key" :href="f.preview_url" target="_blank" rel="noopener"><icon-file /> {{ f.name }}</a>
            </div>
          </div>
          <div v-else class="cd-empty">{{ c.appeal_open ? `卖家还没申诉，${deadlineText(c.appeal_deadline)}` : '卖家在申诉期内没有申诉' }}</div>
        </template>

        <!-- 复测 -->
        <template v-if="c.appeal?.request_retest || c.retest">
          <div class="st-section-title">复测{{ c.retest_pending ? '（待登记，出结论前必须登记）' : '' }}</div>
          <div v-if="c.retest" class="cd-block">
            <div><b>{{ RETEST_RESULT_LABEL[c.retest.result] ?? c.retest.result }}</b>
              <span class="cd-sub">　复测 {{ c.retest.performed_at ? formatTime(c.retest.performed_at, 'MM-DD HH:mm') : '时间未填' }} · 登记 {{ formatTime(c.retest.registered_at, 'MM-DD HH:mm') }}<template v-if="!session.singleAdmin"> {{ c.retest.registered_by_name || '—' }}</template></span>
            </div>
            <div class="cd-pre">{{ c.retest.note }}</div>
            <div v-if="c.retest.files.length" class="cd-files">
              附件：<a v-for="f in c.retest.files" :key="f.key" :href="f.preview_url" target="_blank" rel="noopener"><icon-file /> {{ f.name }}</a>
            </div>
          </div>
          <a-form v-if="c.can?.retest" layout="vertical" :model="rt" class="cd-form">
            <a-form-item label="复测结果" required>
              <a-radio-group v-model="rt.result" type="button">
                <a-radio v-for="(label, k) in RETEST_RESULT_LABEL" :key="k" :value="k">{{ label }}</a-radio>
              </a-radio-group>
            </a-form-item>
            <div class="cd-grid st-m-cols-1">
              <a-form-item label="复测时间">
                <a-date-picker v-model="rt.performedTs" show-time value-format="timestamp" :disabled-date="disabledFuture" style="width: 100%" />
              </a-form-item>
              <a-form-item label="附件"><AdminUpload v-model="rt.files" purpose="case_evidence" :max="20" /></a-form-item>
            </div>
            <a-form-item label="复测说明" required :validate-status="rtErr ? 'error' : undefined" :help="rtErr || '方式按卖家协议约定，系统只记录过程与结果；披露给卖家'">
              <a-textarea v-model="rt.note" :max-length="5000" show-word-limit :auto-size="{ minRows: 2, maxRows: 6 }" />
            </a-form-item>
            <div class="cd-btns"><a-button type="primary" :loading="rtSaving" @click="submitRetest">{{ c.retest ? '重新登记' : '登记复测结果' }}</a-button></div>
          </a-form>
        </template>

        <!-- 结论 -->
        <template v-if="c.conclusion">
          <div class="st-section-title">运营结论{{ c.status === 'concluded' ? fourEyesText('（待超管复核）', '（待复核）') : '' }}</div>
          <div class="cd-block">
            <div>
              <a-tag size="small" class="st-tag" :class="c.conclusion.result === 'upheld' ? 'st-tag--red' : 'st-tag--green'">{{ CASE_RESULT_LABEL[c.conclusion.result] }}</a-tag>
              <span class="cd-sub">　{{ formatTime(c.conclusion.concluded_at) }}<template v-if="!session.singleAdmin"> · {{ c.conclusion.concluded_by_name || '—' }}</template></span>
            </div>
            <div v-if="c.conclusion.result === 'upheld'" class="cd-sub cd-gap">
              冲正时段：{{ periodText(c.conclusion.period_from, c.conclusion.period_to) }}
              <template v-if="c.concluded_entries">（{{ c.concluded_entries.count }} 条明细 · <Money :value="c.concluded_entries.gross_micros" />）</template>
            </div>
            <div class="cd-pre cd-gap">{{ c.conclusion.basis }}</div>
          </div>
        </template>

        <a-form v-if="c.can?.conclude" layout="vertical" :model="cl" class="cd-form">
          <div class="cd-form__title">出结论</div>
          <a-form-item label="结论" required>
            <a-radio-group v-model="cl.result" type="button">
              <a-radio value="upheld">认定成立</a-radio>
              <a-radio value="dismissed">认定不成立</a-radio>
            </a-radio-group>
          </a-form-item>
          <template v-if="cl.result === 'upheld'">
            <a-form-item>
              <a-checkbox v-model="cl.narrow">收窄冲正时段（证据只覆盖涉事时段的一部分时）</a-checkbox>
            </a-form-item>
            <a-form-item v-if="cl.narrow" label="冲正时段" :validate-status="clErr.range ? 'error' : undefined" :help="clErr.range || `只能在涉事时段 ${periodText(c.period_from, c.period_to)} 内收窄`">
              <a-range-picker v-model="cl.range" show-time value-format="timestamp" style="width: 100%" />
            </a-form-item>
          </template>
          <a-form-item label="依据" required :validate-status="clErr.basis ? 'error' : undefined" :help="clErr.basis || '结案后卖家可见'">
            <a-textarea v-model="cl.basis" :max-length="5000" show-word-limit :auto-size="{ minRows: 3, maxRows: 8 }" />
          </a-form-item>
          <div class="cd-btns"><a-button type="primary" :loading="clSaving" @click="submitConclude">提交结论</a-button></div>
        </a-form>

        <!-- 超管复核 -->
        <template v-if="c.status === 'concluded'">
          <div v-if="c.can?.review" class="cd-form">
            <div class="cd-form__title">{{ fourEyesText('超管复核', '复核') }}</div>
            <a-alert v-if="c.conclusion?.result === 'upheld'" type="warning" class="cd-alert">
              通过后对结论时段内 {{ (c.concluded_entries ?? c.entries).count }} 条明细全额冲正（<Money :value="(c.concluded_entries ?? c.entries).gross_micros" />），买家按原来源退回；已结算或已转余额的记卖家欠款。
            </a-alert>
            <div class="cd-btns">
              <a-button @click="returnVisible = true">退回改结论</a-button>
              <a-button type="primary" :status="c.conclusion?.result === 'upheld' ? 'danger' : 'normal'" @click="confirmApprove">通过并结案</a-button>
            </div>
          </div>
          <a-alert v-else-if="isSuper" type="info" class="cd-alert">{{ fourEyesText('须由其他管理员复核。', '结论已提交，待复核。') }}</a-alert>
          <a-alert v-else type="info" class="cd-alert">{{ fourEyesText('等超管复核。', '待复核。') }}</a-alert>
        </template>

        <!-- 结案结果 -->
        <template v-if="c.status === 'closed'">
          <div class="st-section-title">结案（{{ formatTime(c.closed_at) }}）</div>
          <a-descriptions v-if="c.outcome" :column="3" size="small" bordered>
            <a-descriptions-item label="冲正明细">{{ c.outcome.reversed_entries }} 条</a-descriptions-item>
            <a-descriptions-item label="冲正成交额"><Money :value="c.outcome.reversed_gross_micros" /></a-descriptions-item>
            <a-descriptions-item label="卖家收入冲回"><Money :value="c.outcome.reversed_income_micros" /></a-descriptions-item>
            <a-descriptions-item label="退回买家"><Money :value="c.outcome.refunded_micros" /></a-descriptions-item>
            <a-descriptions-item label="记成卖家欠款"><Money :value="c.outcome.debt_added_micros" /></a-descriptions-item>
            <a-descriptions-item label="解除暂挂">{{ c.outcome.released_holds }} 条</a-descriptions-item>
          </a-descriptions>
          <a-alert v-if="outcomeUpheld" type="info" class="cd-alert cd-gap">
            如需清退卖家，请在<a-link @click="sellerDrawer = true">用户详情</a-link>中冻结卖出能力。
          </a-alert>
        </template>

        <!-- 复核记录 -->
        <template v-if="c.reviews?.length">
          <div class="st-section-title">复核记录</div>
          <div v-for="(r, i) in c.reviews" :key="i" class="cd-block">
            <div>
              <a-tag size="small" class="st-tag" :class="r.decision === 'approve' ? 'st-tag--green' : 'st-tag--orange'">{{ r.decision === 'approve' ? '通过' : '退回' }}</a-tag>
              <span class="cd-sub">　{{ formatTime(r.created_at) }}<template v-if="!session.singleAdmin"> · {{ r.reviewer_name || '—' }}</template></span>
            </div>
            <div v-if="r.note" class="cd-pre">{{ r.note }}</div>
            <div v-if="r.conclusion" class="cd-sub">当时结论：{{ CASE_RESULT_LABEL[r.conclusion.result] ?? r.conclusion.result }} · {{ r.conclusion.basis }}</div>
          </div>
        </template>
      </template>
      <div v-else-if="!loading" class="cd-empty">违约认定记录不存在或加载失败</div>
    </a-spin>

    <ReasonModal
      v-model:visible="cancelVisible"
      title="撤销立案"
      tip="撤销后相关暂挂将解除，卖家不可见此记录，之后可重新立案。"
      label="撤销原因"
      ok-text="撤销"
      danger
      :max-length="1000"
      :submit="doCancel"
    />
    <ReasonModal
      v-model:visible="returnVisible"
      title="退回改结论"
      tip="退回后回到出结论前的状态，由运营改结论；申诉截止前卖家可以再改申诉。"
      label="退回原因"
      ok-text="退回"
      :max-length="2000"
      :submit="doReturn"
    />
    <UserDrawer v-model:visible="sellerDrawer" :user-id="c?.seller_id ?? null" />
  </a-drawer>
</template>

<style scoped>
.cd-title { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.cd-spin { display: block; min-height: 200px; }
.cd-steps { margin-bottom: 16px; }
.cd-alert { margin-bottom: 12px; }
.cd-sub { font-size: 12px; color: var(--st-text-3); }
.cd-gap { margin-top: 6px; }
.cd-pre { white-space: pre-wrap; word-break: break-word; line-height: 1.6; }
.cd-block { background: var(--st-bg-page); border-radius: 6px; padding: 10px 12px; margin-bottom: 8px; }
.cd-files { display: flex; flex-wrap: wrap; gap: 4px 12px; font-size: 13px; margin-top: 6px; }
.cd-files a { color: var(--st-primary); text-decoration: none; }
.cd-form { border: 1px solid var(--st-table-line); border-radius: 8px; padding: 12px 16px; margin-top: 12px; }
.cd-form__title { font-weight: 600; margin-bottom: 8px; }
.cd-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px 16px; }
.cd-btns { display: flex; justify-content: flex-end; gap: 8px; flex-wrap: wrap; margin-top: 8px; }
.cd-empty { color: var(--st-text-3); text-align: center; padding: 16px 0; }
.cd-samples__head { display: flex; align-items: center; justify-content: space-between; margin: 4px 0 8px; }
.cd-sample { border: 1px dashed var(--st-border); border-radius: 6px; padding: 8px 10px; margin-bottom: 8px; }
.cd-sample__head { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; margin-bottom: 8px; }
.cd-sample__rid { width: 200px; }
.cd-sample__at { width: 200px; }
.cd-sample__del { margin-left: auto; }
.st-section-title { margin-top: 16px; }
</style>
