<script setup lang="ts">
/**
 * 卖家等级。运营、超管；调整的审批、驳回只限超管。
 * 顶部：最近一次全量重算、各等级人数、人工调整生效中、待审批；筛选生效等级、公式结果、新上架、人工调整中、待审批、关键词。
 * 作为「卖家等级与申诉」页（SellerTrust.vue，?tab=grades）的页签嵌入（embedded：不显示页头）。
 * 列表主要得分取每行 detail.criteria（存库的那次计算）；命中观察线的格子红字。
 */
import { computed, onActivated, onDeactivated, onMounted, reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { patchQuery, whenQuery } from '@/utils/route-query'
import { Message, Modal } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import GradeTag from '@/components/GradeTag.vue'
import { getGradeSummary, listAdminGrades, recomputeAllGrades, type AdminGradeRow, type GradeSummary } from '@/api/admin/trust'
import type { GradeCriterion, SellerGradeCode } from '@/api/trust'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import { GRADE_LABEL, GRADE_ORDER, INSUFFICIENT, gradeLabel, unitValue } from '@/utils/trust'
import { toastErr } from './admin2/helpers'
import { usePaged } from './admin2/usePaged'
import GradeDrawer from './SellerGrades/GradeDrawer.vue'
import { useRowClick } from '@/composables/row-click'
import { useAutoQuery } from '@/composables/auto-query'

const props = defineProps<{ embedded?: boolean }>()
const route = useRoute()
const router = useRouter()
const session = useAdminSessionStore()
const isSuper = computed(() => session.role === 'super')
const filters = reactive<{ grade: SellerGradeCode | ''; formula: SellerGradeCode | ''; isNew: boolean; manual: boolean; pending: boolean; keyword: string }>({
  grade: '',
  formula: '',
  isNew: false,
  manual: false,
  pending: route.query.pending === 'true',
  keyword: typeof route.query.keyword === 'string' ? route.query.keyword : '',
})
const summary = ref<GradeSummary | null>(null)
const list = usePaged<AdminGradeRow>((pq) =>
  listAdminGrades({
    ...pq,
    grade: filters.grade || undefined,
    formula_grade: filters.formula || undefined,
    is_new: filters.isNew ? 'true' : undefined,
    manual: filters.manual ? 'true' : undefined,
    pending: filters.pending ? 'true' : undefined,
    keyword: filters.keyword.trim() || undefined,
  }),
)
const gradeOpts = GRADE_ORDER.map((g) => ({ value: g, label: GRADE_LABEL[g] }))
async function loadSummary() {
  try {
    summary.value = await getGradeSummary({ silent: true })
  } catch {
    summary.value = null
  }
}
function reset() {
  Object.assign(filters, { grade: '', formula: '', isNew: false, manual: false, pending: false, keyword: '' })
  list.reload()
  listQuery.sync()
}
const busy = ref(false)
function recomputeAll() {
  Modal.confirm({
    title: '全部重新评定',
    content: '将按当前数据重新评定全部卖家等级，并覆盖今日结果，人工调整不受影响。是否继续？',
    onOk: async () => {
      busy.value = true
      try {
        const r = await recomputeAllGrades()
        Message.success(`已重新评定 ${r.sellers} 个卖家，${r.changed} 个等级有变化`)
        list.load()
        loadSummary()
      } catch (e) {
        toastErr(e)
      } finally {
        busy.value = false
      }
    },
  })
}

const SCORE_KEYS = ['success_rate', 'meter_consistency', 'sampling_pass', 'dispute_upheld', 'violations', 'requests', 'buyers'] as const
function crit(r: AdminGradeRow, key: string): GradeCriterion | undefined {
  return r.detail?.criteria?.find((c) => c.key === key)
}
function score(r: AdminGradeRow, key: string) {
  const c = crit(r, key)
  if (!c) return '—'
  return c.insufficient ? INSUFFICIENT : key === 'buyers' ? `${c.value ?? 0} 个` : unitValue(c.value, c.unit)
}
const hit = (r: AdminGradeRow, key: string) => !!crit(r, key)?.watch_hit

const drawer = ref(false)
const currentId = ref<string | null>(null)
function open(r: AdminGradeRow) {
  currentId.value = r.seller_id
  drawer.value = true
}
function onChanged() {
  list.load()
  loadSummary()
}
const t = (v: string | null | undefined) => (v ? formatTime(v, 'MM-DD HH:mm') : '—')

onMounted(() => {
  list.reload()
  loadSummary()
})
/** 整行点开详情 */
const rowClick = useRowClick((r: any) => open(r))
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
// 嵌在「卖家等级与申诉」的 KeepAlive 里，外层切页签会清掉 ?pending=、?keyword=；切回来时按保留的筛选写回地址栏
let away = false
onDeactivated(() => (away = true))
onActivated(() => {
  if (!away) return
  away = false
  if (!props.embedded) return
  whenQuery(route, 'tab', 'grades', () => {
    const q = patchQuery(route.query, { pending: filters.pending ? 'true' : undefined, keyword: filters.keyword.trim() || undefined })
    if (q) void router.replace({ query: q as Record<string, string> })
  })
})
const listQuery = useAutoQuery({ instant: () => [filters.grade, filters.formula, filters.isNew, filters.manual, filters.pending], text: () => [filters.keyword], run: () => list.reload() })
</script>

<template>
  <div class="st-page">
    <PageHeader v-if="!embedded" description="卖家等级按公开规则每日评定，可查看各项得分与评级明细，必要时临时人工调整。" help="样本不足的指标不参与评级。人工调整到期后恢复系统评定等级。" />

    <div class="sgr-cards">
      <div class="st-card sgr-card">
        <div class="sgr-card__label">最近评定时间</div>
        <div class="sgr-card__v">{{ summary?.last_run ? summary.last_run.grade_day : '暂无' }}</div>
        <div class="sgr-card__foot">
          <template v-if="summary?.last_run">完成于 {{ formatTime(summary.last_run.finished_at) }} · {{ summary.last_run.sellers }} 个卖家，{{ summary.last_run.changed }} 个有变化</template>
          <a-button size="mini" :loading="busy" class="sgr-card__btn" @click="recomputeAll">全部重新评定</a-button>
        </div>
      </div>
      <div class="st-card sgr-card">
        <div class="sgr-card__label">各等级人数</div>
        <div class="sgr-card__grades">
          <span v-for="g in GRADE_ORDER" :key="g"><GradeTag :badge="{ grade: g, is_new: false, computed_at: null }" :tip="false" /> {{ summary?.counts?.[g] ?? '—' }}</span>
        </div>
      </div>
      <div class="st-card sgr-card">
        <div class="sgr-card__label">人工调整生效中</div>
        <div class="sgr-card__v">{{ summary?.manual_active ?? '—' }}</div>
        <a-link class="sgr-card__foot" @click="filters.manual = true; list.reload()">查看</a-link>
      </div>
      <div class="st-card sgr-card">
        <div class="sgr-card__label">调整待审批</div>
        <div class="sgr-card__v" :class="{ 'is-warn': (summary?.pending_approval ?? 0) > 0 }">{{ summary?.pending_approval ?? '—' }}</div>
        <a-link class="sgr-card__foot" @click="filters.pending = true; list.reload()">{{ isSuper ? '去审批' : '查看' }}</a-link>
      </div>
    </div>

    <div class="st-card">
      <a-form :model="filters" layout="inline" class="sgr-filter" @submit="listQuery.flush()" @keydown.enter="listQuery.flush()">
        <a-form-item label="生效等级"><a-select v-model="filters.grade" :options="gradeOpts" allow-clear placeholder="全部" style="width: 110px" /></a-form-item>
        <a-form-item label="系统评定"><a-select v-model="filters.formula" :options="gradeOpts" allow-clear placeholder="全部" style="width: 110px" /></a-form-item>
        <a-form-item><a-checkbox v-model="filters.isNew">只看新上架</a-checkbox></a-form-item>
        <a-form-item><a-checkbox v-model="filters.manual">人工调整中</a-checkbox></a-form-item>
        <a-form-item><a-checkbox v-model="filters.pending">调整待审批</a-checkbox></a-form-item>
        <a-form-item label="关键词"><a-input v-model="filters.keyword" allow-clear placeholder="用户 ID / 昵称" style="width: 170px" /></a-form-item>
        <a-form-item>
          <a-space>
            <a-button @click="reset">重置</a-button>
          </a-space>
        </a-form-item>
      </a-form>

      <a-table :row-class="rowClick.rowClass" @row-click="rowClick.onRowClick" size="small"
        row-key="seller_id"
        :data="list.items.value"
        :loading="list.loading.value"
        :pagination="list.pager"
        :scroll="{ x: 1360 }"
        @page-change="list.onPageChange"
        @page-size-change="list.onPageSizeChange"
      >
        <template #columns>
          <a-table-column title="卖家" :width="180" fixed="left">
            <template #cell="{ record }">
              <div>{{ record.display_name || record.seller_id }}</div>
              <div v-if="record.display_name && record.display_name !== record.seller_id" class="sgr-sub">{{ record.seller_id }}</div>
            </template>
          </a-table-column>
          <a-table-column title="生效等级" :width="150">
            <template #cell="{ record }">
              <GradeTag :badge="{ grade: record.grade, is_new: record.is_new, computed_at: record.computed_at, manual: !!record.override }" :tip="false" />
              <div v-if="record.override" class="sgr-warn">人工调整至 {{ t(record.override.expires_at) }}</div>
              <div v-if="record.pending_override" class="sgr-warn">有调整待审批</div>
            </template>
          </a-table-column>
          <a-table-column title="系统评定" :width="90">
            <template #cell="{ record }">
              <span v-if="record.formula_grade !== record.grade">{{ gradeLabel(record.formula_grade) }}</span>
              <span v-else class="sgr-sub">—</span>
            </template>
          </a-table-column>
          <a-table-column v-for="k in SCORE_KEYS" :key="k" :title="{ success_rate: '成功率', meter_consistency: '计量一致率', sampling_pass: '抽检通过率', dispute_upheld: '争议成立', violations: '违规', requests: '有效请求', buyers: '买家数' }[k]" :width="110" align="right">
            <template #cell="{ record }">
              <span :class="{ 'sgr-hit': hit(record, k), 'sgr-sub': crit(record, k)?.insufficient }">{{ score(record, k) }}</span>
            </template>
          </a-table-column>
          <a-table-column title="计算时间" :width="120">
            <template #cell="{ record }">{{ t(record.computed_at) }}</template>
          </a-table-column>
          <a-table-column title="操作" :width="80" fixed="right">
            <template #cell="{ record }"><a-button type="text" size="small" @click="open(record)">详情</a-button></template>
          </a-table-column>
        </template>
        <template #empty>
          <EmptyState v-if="list.error.value" title="加载失败"><a-button @click="list.load()">重试</a-button></EmptyState>
          <EmptyState v-else title="没有符合条件的卖家" compact />
        </template>
      </a-table>
    </div>
    <GradeDrawer v-model:visible="drawer" :seller-id="currentId" @changed="onChanged" />
  </div>
</template>

<style scoped>
.sgr-cards { display: grid; grid-template-columns: repeat(auto-fit, minmax(220px, 1fr)); gap: 12px; }
.sgr-card { display: flex; flex-direction: column; gap: 6px; }
.sgr-card__label { font-size: 13px; color: var(--st-text-2); }
.sgr-card__v { font-size: 22px; font-weight: 600; }
.sgr-card__v.is-warn { color: var(--st-warning); }
.sgr-card__foot { font-size: 12px; color: var(--st-text-3); display: flex; flex-wrap: wrap; gap: 6px; align-items: center; }
.sgr-card__btn { margin-left: auto; }
.sgr-card__grades { display: flex; flex-wrap: wrap; gap: 8px 14px; font-size: 13px; }
.sgr-filter { margin-bottom: 12px; row-gap: 8px; }
.sgr-sub { font-size: 12px; color: var(--st-text-3); }
.sgr-warn { font-size: 12px; color: var(--st-warning); }
.sgr-hit { color: var(--st-danger); font-weight: 600; }
</style>
