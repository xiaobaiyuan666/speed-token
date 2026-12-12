<script setup lang="ts">
/**
 * 卖家中心「我的等级」（路由 /sell/grade）。
 * 页签「等级与指标」：GET /api/console/sell/grade —— official（每天计算、对外展示的那次）与 live（按现在数据实时重算，只给自己看）可切换；
 *   每项指标显示当前值、样本、观察线、优选线，以及「离观察线还有多少 / 距优选线还差多少」（直接用后端 watch_margin、preferred_gap）；近 30 天等级色条。
 * 页签「我的申诉」：GET/POST /api/console/sell/trust-appeals、POST …/{id}/withdraw。提交即由系统受理；平台故障导致的由系统直接更正，
 *   其余由运营一次出结论（更正 / 维持 / 驳回）；旧版「初审 → 另一人复核」已合并（历史记录仍按原动作显示）。
 *   展开行显示进度条与时间线（后端已去掉经办人与内部退回意见）；出结论前都可以撤回。人工调整等级时在等级色块下说明。从报告页「对报告申诉」进来时带 ?tab=appeals&listing=lst_…&short=短码，自动打开发起框。
 *   不带挂牌时填短码，用公开报告接口换成挂牌 ID（只能申诉自己的挂牌，后端校验）。
 * 平台自营：不显示「发起申诉」与「我的申诉」页签；旧地址 ?tab=appeals 照常打开，说明「自营身份不适用」。
 */
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import GradeTag from '@/components/GradeTag.vue'
import EvidenceUpload from './Disputes/EvidenceUpload.vue'
import type { UploadedFile } from '@/api/console/files'
import {
  createAppeal,
  getMyGrade,
  getTrustReport,
  listMyAppeals,
  withdrawAppeal,
  type AppealTarget,
  type GradeCriterion,
  type MyGrade,
  type TrustAppeal,
} from '@/api/trust'
import { isApiError } from '@/api/errors'
import { useSessionStore } from '@/stores/session'
import { isSelfOperated, SELF_OP_HINT, SELF_OP_NA } from '@/utils/self-operated'
import { formatNumber, formatTime } from '@/utils/format'
import {
  APPEAL_EVENT,
  APPEAL_STAGES,
  APPEAL_STATUS,
  APPEAL_TARGET_LABEL,
  appealStageIndex,
  CRITERION_LABEL,
  GRADE_HELP,
  GRADE_LABEL,
  GRADE_TONE,
  INSUFFICIENT,
  NEW_HELP,
  SUSPEND_REASON,
  criterionView,
  unitValue,
} from '@/utils/trust'

const route = useRoute()
const router = useRouter()
const tab = ref<'grade' | 'appeals'>(route.query.tab === 'appeals' ? 'appeals' : 'grade')
/** 平台自营：不参与等级申诉 */
const selfOp = computed(() => isSelfOperated(useSessionStore().account))

/* ---------------- 等级 ---------------- */
const g = ref<MyGrade | null>(null)
const gLoading = ref(true)
const gErr = ref('')
const gNotSeller = ref(false)
const view = ref<'official' | 'live'>('official')

async function loadGrade() {
  gLoading.value = true
  gErr.value = ''
  try {
    g.value = await getMyGrade({ silent: true })
    if (!g.value.official) view.value = 'live'
  } catch (e) {
    if (isApiError(e) && e.status === 404) gNotSeller.value = true
    else gErr.value = isApiError(e) ? e.display : '加载失败'
  } finally {
    gLoading.value = false
  }
}

const cur = computed(() => (view.value === 'live' ? g.value?.live : g.value?.official) ?? null)
// 在售挂牌数按「个」、有成交的买家数按「位买家」显示；违规、上架天数、有效请求、在售挂牌这几项后端的 sample_n 只是占位（1），样本列不显示
const NO_SAMPLE_COL = new Set(['violations', 'listed_days', 'requests', 'listed_now', 'buyers', 'pending_risk'])
const criteria = computed<GradeCriterion[]>(() =>
  (cur.value?.criteria ?? []).map((c) =>
    c.key === 'listed_now'
      ? { ...c, unit: 'listings' as GradeCriterion['unit'] }
      : c.key === 'buyers'
        ? { ...c, unit: 'buyers' as GradeCriterion['unit'] } // 后端给 count，按「位买家」显示，不写「1 次」
        : c,
  ),
)
const liveDiffers = computed(() => !!(g.value?.official && g.value?.live && (g.value.official.grade !== g.value.live.grade || g.value.official.is_new !== g.value.live.is_new)))

function valText(c: GradeCriterion) {
  const notes: string[] = []
  if (c.excluded_listings) notes.push(`已剔除 ${c.excluded_listings} 个申诉成立的挂牌`)
  if (c.excluded_periods) notes.push(`申诉更正剔除了 ${c.excluded_periods} 段时间的样本`)
  if (c.dominant_adjusted) notes.push('已剔除主要买家的影响')
  const tail = notes.length ? `（${notes.join('；')}）` : ''
  if (c.insufficient) return INSUFFICIENT + tail
  return unitValue(c.value, c.unit) + tail
}
function thText(v: number | null, c: GradeCriterion, side: 'watch' | 'preferred') {
  if (v === null || v === undefined) return '—'
  const op = side === 'watch' ? (c.better === 'higher' ? '低于' : '高于') : c.better === 'higher' ? '≥' : '≤'
  return `${op} ${unitValue(v, c.unit)}`
}

const history = computed(() => g.value?.history ?? [])
const override = computed(() => (view.value === 'official' ? g.value?.official?.override ?? null : null))
const formulaGrade = computed(() => g.value?.official?.formula_grade ?? null)
const UNRESOLVED = new Set(['open', 'processing', 'reviewing'])
const expanded = ref<string[]>([])
function eventText(e: { action: string; data?: Record<string, unknown> | null }) {
  if (e.action === 'propose') return '初审完成' // 历史记录中的历史记录
  if (e.action === 'conclude') {
    const st = typeof e.data?.status === 'string' ? e.data.status : ''
    return `出结论：${APPEAL_STATUS[st]?.label ?? st}`
  }
  if (e.action === 'recompute') return '已按更正后的数据重算你的等级'
  return APPEAL_EVENT[e.action] ?? e.action
}

/* ---------------- 申诉 ---------------- */
const appeals = ref<TrustAppeal[]>([])
const aTotal = ref(0)
const aPage = ref(1)
const aLoading = ref(false)

async function loadAppeals() {
  aLoading.value = true
  try {
    const r = await listMyAppeals(aPage.value, { silent: true })
    appeals.value = r.items ?? []
    aTotal.value = r.total
  } catch (e) {
    if (!(isApiError(e) && e.status === 404)) Message.error(isApiError(e) ? e.display : '申诉列表加载失败')
  } finally {
    aLoading.value = false
  }
}

const TARGETS: AppealTarget[] = ['authenticity', 'metering', 'stability', 'capacity', 'overhead', 'dispute', 'grade']
const show = ref(false)
const submitting = ref(false)
const form = reactive<{ target: AppealTarget; listingId: string; short: string; statement: string; files: UploadedFile[] }>({
  target: 'stability',
  listingId: '',
  short: '',
  statement: '',
  files: [],
})
const needListing = computed(() => form.target !== 'grade')

function openCreate(listingId = '', short = '') {
  form.target = listingId ? 'stability' : 'grade'
  form.listingId = listingId
  form.short = short
  form.statement = ''
  form.files = []
  show.value = true
}

async function submit() {
  const st = form.statement.trim()
  if (st.length < 10 || st.length > 2000) {
    Message.warning('申诉说明 10～2000 字')
    return false
  }
  submitting.value = true
  try {
    let listingId = ''
    if (needListing.value) {
      listingId = form.listingId
      if (!listingId) {
        const s = form.short.trim()
        if (!s) {
          Message.warning('请填写挂牌短码')
          return false
        }
        try {
          listingId = (await getTrustReport(s, { silent: true })).listing_id
        } catch {
          Message.error('没有找到这个短码的在售或暂停挂牌')
          return false
        }
      }
    }
    await createAppeal({
      target: form.target,
      listing_id: needListing.value ? listingId : undefined,
      statement: st,
      evidence_keys: form.files.map((f) => f.key),
    })
    Message.success('申诉已提交，平台会在 5 个工作日内给出结论')
    show.value = false
    aPage.value = 1
    loadAppeals()
    return true
  } catch {
    return false
  } finally {
    submitting.value = false
  }
}

async function withdraw(a: TrustAppeal) {
  try {
    await withdrawAppeal(a.id)
    Message.success('已撤回')
    loadAppeals()
  } catch {
    /* http 层已提示 */
  }
}

function onPage(p: number) {
  aPage.value = p
  loadAppeals()
}

onMounted(() => {
  loadGrade()
  if (!selfOp.value) loadAppeals()
  if (!selfOp.value && route.query.tab === 'appeals' && typeof route.query.listing === 'string') {
    openCreate(route.query.listing, typeof route.query.short === 'string' ? route.query.short : '')
    router.replace({ query: { tab: 'appeals' } })
  }
})

/**
 * 页签写进地址栏（?tab=appeals），「我的申诉」属于侧栏「争议与申诉 › 质量申诉」、「等级与指标」属于「质量与等级 › 我的等级」，
 * 切页签时侧栏高亮与顶部分栏跟着变；从分栏点进来（地址变了、页面不重建）时页签也跟着变。
 */
watch(tab, (v) => {
  if ((route.query.tab === 'appeals') === (v === 'appeals')) return
  const { tab: _t, ...rest } = route.query
  void _t
  void router.replace({ query: v === 'appeals' ? { ...rest, tab: 'appeals' } : rest })
})
watch(
  () => route.query.tab,
  (q) => {
    tab.value = q === 'appeals' ? 'appeals' : 'grade'
  },
)

const t = (v: string | null | undefined) => (v ? formatTime(v, 'YYYY-MM-DD HH:mm') : '—')
</script>

<template>
  <div class="st-page sg">
    <PageHeader description="平台每天按公开规则给卖家定等级：优选 / 正常 / 观察 / 暂停。这里看你的每项指标离观察线、优选线还有多远。">
      <template #extra>
        <a-button @click="router.push('/trust/methodology')">规则说明</a-button>
        <a-button v-if="!selfOp" type="primary" @click="tab = 'appeals'; openCreate()">发起申诉</a-button>
      </template>
    </PageHeader>

    <a-tabs v-model:active-key="tab" class="st-card sg__tabs" lazy-load>
      <a-tab-pane key="grade" title="等级与指标">
        <a-skeleton v-if="gLoading" animation><a-skeleton-line :rows="6" /></a-skeleton>
        <EmptyState v-else-if="gNotSeller" title="还没有等级" description="开通卖出并上架挂牌后，平台每天计算一次等级。" />
        <EmptyState v-else-if="gErr" title="加载失败" :description="gErr"><a-button type="primary" @click="loadGrade">重试</a-button></EmptyState>
        <template v-else-if="g">
          <div class="sg__summary">
            <div class="sg__big" :class="`is-${GRADE_TONE[cur?.grade ?? 'normal']}`">{{ GRADE_LABEL[cur?.grade ?? 'normal'] }}</div>
            <div class="sg__sum-text">
              <div class="sg__sum-line">
                <GradeTag :badge="cur ? { grade: cur.grade, is_new: cur.is_new, computed_at: cur.computed_at, manual: !!override } : null" :tip="false" />
                <span>{{ GRADE_HELP[cur?.grade ?? 'normal'] }}</span>
              </div>
              <div v-if="cur?.is_new" class="sg__muted">新上架：{{ NEW_HELP }}</div>
              <div v-if="cur?.suspend_reason" class="sg__warn">原因：{{ SUSPEND_REASON[cur.suspend_reason] ?? cur.suspend_reason }}</div>
              <div v-if="override" class="sg__warn">
                平台人工调整为「{{ GRADE_LABEL[override.target_grade] }}」，至 {{ t(override.expires_at) }}；理由：{{ override.reason }}。
                按公式计算的结果是「{{ GRADE_LABEL[formulaGrade ?? 'normal'] }}」，到期后自动回到公式结果。
              </div>
              <div class="sg__muted">
                {{ view === 'live' ? '按现在的数据实时重算（只有你能看到，对外仍显示每日结果）' : `对外展示的每日结果，${cur?.grade_day ?? ''} 计算于 ${t(cur?.computed_at)}` }}
                · 统计近 {{ cur?.window_days ?? 30 }} 天
              </div>
              <div v-if="!g.official" class="sg__muted">还没有每日结果，对外按「正常 · 新上架」显示。</div>
              <div v-if="liveDiffers" class="sg__warn">按现在数据重算的结果是「{{ GRADE_LABEL[g.live!.grade] }}」，明天每日重算后对外生效。</div>
            </div>
            <a-radio-group v-model="view" type="button" size="small" class="sg__view">
              <a-radio value="official" :disabled="!g.official">每日结果</a-radio>
              <a-radio value="live" :disabled="!g.live">实时重算</a-radio>
            </a-radio-group>
          </div>

          <div class="sg__scroll">
            <table class="sg__table">
              <thead>
                <tr><th>指标</th><th class="is-r">当前</th><th class="is-r">样本</th><th>观察线</th><th>离观察线</th><th>优选线</th><th>距优选线</th></tr>
              </thead>
              <tbody>
                <tr v-for="c in criteria" :key="c.key" :class="{ 'is-hit': criterionView(c).watchState === 'hit' }">
                  <td>{{ CRITERION_LABEL[c.key] ?? c.key }}</td>
                  <td class="is-r" :class="{ 'is-muted': c.insufficient || c.excluded }">{{ valText(c) }}</td>
                  <td class="is-r is-muted">{{ c.sample_n && !NO_SAMPLE_COL.has(c.key) ? formatNumber(c.sample_n) : '—' }}</td>
                  <td class="is-muted">{{ thText(c.watch_threshold, c, 'watch') }}</td>
                  <td :class="`is-${criterionView(c).watchState}`">{{ criterionView(c).watchText }}</td>
                  <td class="is-muted">{{ thText(c.preferred_threshold, c, 'preferred') }}</td>
                  <td :class="`is-${criterionView(c).preferredState}`">{{ criterionView(c).preferredText }}</td>
                </tr>
                <tr v-if="!criteria.length"><td colspan="7" class="is-muted">暂无指标</td></tr>
              </tbody>
            </table>
          </div>
          <p class="sg__muted">观察：任一项命中观察线（样本不足的项不判），平台智能路由降低你挂牌的权重。优选：不是新上架且全部达到优选线，只做展示。</p>

          <div v-if="history.length" class="sg__hist">
            <div class="sg__hist-title">近 30 天</div>
            <div class="sg__hist-bar">
              <a-tooltip v-for="h in history" :key="h.day" :content="`${h.day}：${GRADE_LABEL[h.grade]}${h.is_new ? ' · 新上架' : ''}`" mini>
                <i class="sg__hist-cell" :class="`is-${GRADE_TONE[h.grade]}`" />
              </a-tooltip>
            </div>
          </div>
        </template>
      </a-tab-pane>

      <a-tab-pane v-if="!selfOp || tab === 'appeals'" key="appeals" title="我的申诉">
        <a-result v-if="selfOp" status="info" :title="SELF_OP_NA" :subtitle="SELF_OP_HINT.appeal" />
        <template v-else>
        <div class="sg__a-bar">
          <span class="sg__muted">对可信报告或等级有异议可申诉，平台将在 5 个工作日内给出结论（更正 / 维持 / 驳回）。更正的在报告页公示说明，并可能把受影响时段的样本从等级计算中剔除。</span>
          <a-button type="primary" size="small" @click="openCreate()">发起申诉</a-button>
        </div>
        <a-table
          v-model:expanded-keys="expanded"
          :data="appeals"
          row-key="id"
          :loading="aLoading"
          :pagination="aTotal > 20 ? { total: aTotal, current: aPage, pageSize: 20, simple: true } : false"
          :scroll="{ x: 860 }"
          :expandable="{ width: 36 }"
          @page-change="onPage"
        >
          <template #expand-row="{ record }">
            <div class="sg__prog">
              <a-steps v-if="record.status !== 'withdrawn'" :current="appealStageIndex(record.stage) + 1" size="small" label-placement="vertical" class="sg__steps">
                <a-step v-for="st in APPEAL_STAGES" :key="st.key">{{ st.label }}</a-step>
              </a-steps>
              <ul class="sg__events">
                <li v-for="(e, i) in record.events ?? []" :key="i">
                  <span class="sg__muted">{{ t(e.at) }}</span>
                  <span>{{ eventText(e) }}</span>
                </li>
              </ul>
            </div>
          </template>
          <template #empty><EmptyState compact title="还没有申诉" /></template>
          <template #columns>
            <a-table-column title="编号" data-index="appeal_no" :width="150" />
            <a-table-column title="对象" :width="150">
              <template #cell="{ record }">
                {{ APPEAL_TARGET_LABEL[record.target] ?? record.target }}
                <router-link v-if="record.short_code" :to="`/trust/${encodeURIComponent(record.short_code)}`" class="sg__link">{{ record.short_code }}</router-link>
              </template>
            </a-table-column>
            <a-table-column title="说明">
              <template #cell="{ record }">
                <div class="sg__clip" :title="record.statement">{{ record.statement }}</div>
                <div v-if="record.decision_basis" class="sg__muted">结论理由：{{ record.decision_basis }}</div>
                <div v-if="record.public_note" class="sg__muted">{{ record.short_code ? '公示的更正说明' : '标注说明' }}：{{ record.public_note }}</div>
                <div v-if="record.exclude_from" class="sg__muted">已从等级计算中剔除 {{ t(record.exclude_from) }} ～ {{ t(record.exclude_to) }} 的样本</div>
                <div v-if="record.exclude_until" class="sg__muted">该项 {{ t(record.exclude_until) }} 前不计入等级</div>
              </template>
            </a-table-column>
            <a-table-column title="状态" :width="100">
              <template #cell="{ record }">
                <span :class="`sg__st is-${APPEAL_STATUS[record.status]?.tone ?? 'info'}`">{{ APPEAL_STATUS[record.status]?.label ?? record.status }}</span>
                <div v-if="record.overdue" class="sg__warn">已超过处理期限，平台仍会处理</div>
              </template>
            </a-table-column>
            <a-table-column title="时间" :width="170">
              <template #cell="{ record }">
                <div>提交 {{ t(record.created_at) }}</div>
                <div class="sg__muted">{{ record.decided_at ? `结论 ${t(record.decided_at)}` : `处理期限 ${t(record.reply_deadline)}` }}</div>
              </template>
            </a-table-column>
            <a-table-column title="操作" :width="80" align="center">
              <template #cell="{ record }">
                <a-popconfirm v-if="UNRESOLVED.has(record.status)" content="撤回后这条申诉结束，可以重新发起。确定撤回？" @ok="withdraw(record)">
                  <a-button size="mini">撤回</a-button>
                </a-popconfirm>
                <span v-else class="sg__muted">—</span>
              </template>
            </a-table-column>
          </template>
        </a-table>
        </template>
      </a-tab-pane>
    </a-tabs>

    <a-modal v-model:visible="show" title="发起申诉" :ok-loading="submitting" ok-text="提交" :on-before-ok="submit" width="min(560px, calc(100vw - 32px))" unmount-on-close>
      <a-form :model="form" layout="vertical">
        <a-form-item label="申诉对象" required>
          <a-select v-model="form.target">
            <a-option v-for="k in TARGETS" :key="k" :value="k">{{ APPEAL_TARGET_LABEL[k] }}{{ k === 'grade' ? '（不针对某个挂牌）' : '' }}</a-option>
          </a-select>
        </a-form-item>
        <a-form-item v-if="needListing" label="挂牌" required>
          <a-input v-if="!form.listingId" v-model="form.short" placeholder="挂牌短码（只能申诉自己的挂牌）" />
          <div v-else class="sg__fixed">
            {{ form.short || form.listingId }}
            <a-link @click="form.listingId = ''">换一个</a-link>
          </div>
        </a-form-item>
        <a-form-item label="说明" required :help="`${form.statement.trim().length} / 2000，至少 10 字。写清哪项数字有误、你的依据`">
          <a-textarea v-model="form.statement" :max-length="2000" :auto-size="{ minRows: 4, maxRows: 8 }" />
        </a-form-item>
        <a-form-item label="证据（选填，最多 10 个）">
          <EvidenceUpload v-model="form.files" :max="10" />
        </a-form-item>
      </a-form>
    </a-modal>
  </div>
</template>

<style scoped>
.sg { min-width: 0; }
.sg__tabs { min-width: 0; }
.sg__summary { display: flex; flex-wrap: wrap; align-items: flex-start; gap: 12px 20px; margin-bottom: 16px; }
.sg__big { font-size: 28px; font-weight: 600; line-height: 40px; padding: 0 14px; border-radius: 6px; }
.sg__big.is-success { color: var(--st-success); background: var(--st-success-light); }
.sg__big.is-info { color: var(--st-text-2); background: var(--st-info-light); }
.sg__big.is-warning { color: var(--st-warning); background: var(--st-warning-light); }
.sg__big.is-danger { color: var(--st-danger); background: var(--st-danger-light); }
.sg__sum-text { flex: 1 1 280px; min-width: 0; display: flex; flex-direction: column; gap: 4px; font-size: 13px; }
.sg__sum-line { display: flex; flex-wrap: wrap; gap: 6px; align-items: center; }
.sg__view { flex: none; }
.sg__muted { font-size: 12px; color: var(--st-text-3); }
.sg__warn { font-size: 12px; color: var(--st-warning); }
.sg__scroll { overflow-x: auto; -webkit-overflow-scrolling: touch; }
.sg__table { width: 100%; min-width: 820px; border-collapse: collapse; font-size: 13px; line-height: 20px; }
.sg__table th, .sg__table td { border-bottom: 1px solid var(--st-table-line); padding: 8px 10px; text-align: left; vertical-align: top; }
.sg__table th { background: var(--st-bg-page); color: var(--st-text-2); font-weight: 600; white-space: nowrap; }
.sg__table .is-r { text-align: right; white-space: nowrap; }
.sg__table .is-muted { color: var(--st-text-3); }
.sg__table .is-safe, .sg__table .is-met { color: var(--st-success); }
.sg__table .is-hit { color: var(--st-danger); }
.sg__table .is-gap { color: var(--st-warning); }
.sg__table .is-none { color: var(--st-text-3); }
.sg__table tr.is-hit td:first-child { color: var(--st-danger); font-weight: 600; }
.sg__hist { margin-top: 16px; }
.sg__hist-title { font-size: 13px; color: var(--st-text-2); margin-bottom: 6px; }
.sg__hist-bar { display: flex; gap: 2px; flex-wrap: wrap; }
.sg__hist-cell { display: inline-block; width: 10px; height: 18px; border-radius: 2px; }
.sg__hist-cell.is-success { background: var(--st-success); }
.sg__hist-cell.is-info { background: var(--st-info); opacity: 0.5; }
.sg__hist-cell.is-warning { background: var(--st-warning); }
.sg__hist-cell.is-danger { background: var(--st-danger); }
.sg__a-bar { display: flex; flex-wrap: wrap; gap: 8px; justify-content: space-between; align-items: center; margin-bottom: 12px; }
.sg__link { margin-left: 6px; font-family: var(--st-mono); font-size: 12px; color: var(--st-primary-fill); }
.sg__clip { display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; word-break: break-all; }
.sg__st.is-warning { color: var(--st-warning); }
.sg__st.is-success { color: var(--st-success); }
.sg__st.is-danger { color: var(--st-danger); }
.sg__st.is-info { color: var(--st-text-3); }
.sg__prog { padding: 4px 8px 8px; display: flex; flex-direction: column; gap: 10px; }
.sg__steps { max-width: 560px; }
.sg__events { margin: 0; padding: 0; list-style: none; display: flex; flex-direction: column; gap: 4px; font-size: 13px; }
.sg__events li { display: flex; gap: 10px; flex-wrap: wrap; }
.sg__fixed { font-family: var(--st-mono); display: flex; gap: 12px; align-items: center; }
</style>
