<script setup lang="ts">
/**
 * 风控 › 内容安全（草图、2.1 成本开关）。运营、超管；财务看不到。
 * 顶部：阿里云 AI 安全护栏模式（关闭 / 抽检 x% / 全量）与送检次数、估算费用。
 * 页签（地址栏 ?tab=）：命中记录 hits / 查看申请 views（待我审批的正文查看申请）/ 词库 words。
 * 命中记录只给元数据和标签；查看正文要另一位运营批准（详情抽屉里申请、审批、查看）。
 */
import TabCount from '@/components/TabCount.vue'
import LabelTag from './admin2/LabelTag.vue'
import { computed, onMounted, reactive, ref } from 'vue'
import { useRoute } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import CopyText from '@/components/CopyText.vue'
import { listContentHits, listHitViewRequests, type HitDirection, type HitItem, type HitStatus, type ViewRequest } from '@/api/admin/content-safety'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import { queryStr, useQueryTab } from '@/utils/route-query'
import { useDrawerId } from '@/utils/drawer-id'
import { HIT_ACTION, HIT_ACTION_HINT, HIT_DIRECTION, HIT_STATUS, RISK_LEVEL, hitLabelText } from '@/utils/content-safety'
import { dateRangeQuery, fourEyesText, waited } from './admin2/helpers'
import { countOf, usePaged } from './admin2/usePaged'
import GuardPanel from './ContentSafety/GuardPanel.vue'
import HitDrawer from './ContentSafety/HitDrawer.vue'
import WordsTab from './ContentSafety/WordsTab.vue'
import UserDrawer from './Users/UserDrawer.vue'
import { useRowClick } from '@/composables/row-click'
import { useAutoQuery } from '@/composables/auto-query'

const session = useAdminSessionStore()
const canEdit = computed(() => session.hasRole(['ops']))
const route = useRoute()

const tab = useQueryTab<'hits' | 'views' | 'words'>(['hits', 'views', 'words'] as const, 'hits', { clear: ['id'] })
// 单管理员模式下没有「他人的查看申请」，查看申请在命中详情里处理；旧地址 ?tab=views 落到命中记录
const showViews = computed(() => !session.singleAdmin)
if (tab.value === 'views' && !showViews.value) tab.value = 'hits'
const counts = reactive<{ pending: number | null; views: number | null }>({ pending: null, views: null })

// ---- 命中记录 ----
const statusQ = queryStr(route.query.status)
const filters = reactive<{ status: HitStatus | ''; direction: HitDirection | ''; range: string[]; q: string; hold: boolean }>({
  status: (['pending', 'confirmed', 'false_positive', ''].includes(statusQ) ? statusQ || 'pending' : 'pending') as HitStatus,
  direction: '',
  range: [],
  q: queryStr(route.query.q),
  hold: false,
})
const hits = usePaged<HitItem>((pq) =>
  listContentHits({
    ...pq,
    status: filters.status || undefined,
    direction: filters.direction || undefined,
    q: filters.q.trim() || undefined,
    hold: filters.hold ? 1 : undefined,
    ...dateRangeQuery(filters.range),
  }),
)
function resetHits() {
  Object.assign(filters, { status: 'pending', direction: '', range: [], q: '', hold: false })
  hits.reload()
  hitsQuery.sync()
}

// ---- 待我审批的查看申请 ----
const views = usePaged<ViewRequest>((pq) => listHitViewRequests({ ...pq, status: 'pending', reviewable: 1 }))

async function loadCounts() {
  const [p, v] = await Promise.all([
    countOf(() => listContentHits({ status: 'pending', page_size: 1 }, { silent: true })),
    countOf(() => listHitViewRequests({ status: 'pending', reviewable: 1, page_size: 1 }, { silent: true })),
  ])
  Object.assign(counts, { pending: p, views: v })
}

const drawer = ref(false)
const currentId = ref<string | null>(null)
function open(id: string) {
  currentId.value = id
  drawer.value = true
}
// 链接直达 ?id=csh_…（员工通知用它），?open= 为旧别名：打开时写进地址栏、关闭时去掉
useDrawerId({ visible: () => drawer.value, id: () => currentId.value, open, prefixes: ['csh_'] })
function onChanged() {
  hits.load()
  views.load()
  loadCounts()
}
const userDrawer = ref(false)
const userId = ref<string | null>(null)
function openUser(id: string) {
  userId.value = id
  userDrawer.value = true
}

const shortId = (s: string) => (s.length > 14 ? `${s.slice(0, 12)}…` : s)

onMounted(() => {
  hits.reload()
  views.reload()
  loadCounts()
})
/** 整行点开详情 */
const rowClick = useRowClick((r: any) => open(r.id))
/** 整行点开详情 */
const approvalRowClick = useRowClick((r: any) => open(r.hit_id))
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const hitsQuery = useAutoQuery({ instant: () => [filters.status, filters.direction, filters.range, filters.hold], text: () => [filters.q], run: () => hits.reload() })
</script>

<template>
  <div class="st-page">
    <PageHeader description="内容安全检查未通过时的处置记录：复核是否违规、申请查看正文、设法律保全。" :help="fourEyesText('模型调用的输入或输出未通过内容安全检查时生成记录。查看正文须经其他管理员批准，每次查看均留存记录。', '模型调用的输入或输出未通过内容安全检查时生成记录。查看正文须先申请，每次查看均留存记录。')">
      <template #extra>
        <span v-if="counts.pending" class="cs-badge">待复核 {{ counts.pending }}</span>
      </template>
    </PageHeader>

    <GuardPanel :can-edit="canEdit" />

    <div class="st-card">
      <a-tabs v-model:active-key="tab" lazy-load>
        <a-tab-pane key="hits">
          <template #title>命中记录<TabCount :count="counts.pending" /></template>
          <a-form :model="filters" layout="inline" class="cs-filter" @submit="hitsQuery.flush()" @keydown.enter="hitsQuery.flush()">
            <a-form-item label="状态">
              <a-select v-model="filters.status" allow-clear placeholder="全部" style="width: 120px">
                <a-option value="pending">待复核</a-option>
                <a-option value="confirmed">确认违规</a-option>
                <a-option value="false_positive">误判</a-option>
              </a-select>
            </a-form-item>
            <a-form-item label="方向">
              <a-select v-model="filters.direction" allow-clear placeholder="全部" style="width: 100px">
                <a-option value="input">输入</a-option>
                <a-option value="output">输出</a-option>
              </a-select>
            </a-form-item>
            <a-form-item label="时间"><a-range-picker v-model="filters.range" style="width: 240px" /></a-form-item>
            <a-form-item label="用户 / 请求 ID"><a-input v-model="filters.q" allow-clear placeholder="usr_… / key_… / 请求 ID / 手机号" style="width: 220px" /></a-form-item>
            <a-form-item><a-checkbox v-model="filters.hold">只看法律保全</a-checkbox></a-form-item>
            <a-form-item>
              <a-space>
                <a-button @click="resetHits">重置</a-button>
              </a-space>
            </a-form-item>
          </a-form>
          <a-table :row-class="rowClick.rowClass" @row-click="rowClick.onRowClick" size="small"
            row-key="id"
            :data="hits.items.value"
            :loading="hits.loading.value"
            :pagination="hits.pager"
            :scroll="{ x: 1100 }"
            @page-change="hits.onPageChange"
            @page-size-change="hits.onPageSizeChange"
          >
            <template #columns>
              <a-table-column title="时间" :width="160"><template #cell="{ record }">{{ formatTime(record.created_at, 'MM-DD HH:mm:ss') }}</template></a-table-column>
              <a-table-column title="用户" :width="150">
                <template #cell="{ record }"><a-link @click="openUser(record.user_id)">{{ record.user_label || shortId(record.user_id) }}</a-link></template>
              </a-table-column>
              <a-table-column title="请求 ID" :width="160"><template #cell="{ record }"><CopyText :text="record.request_id" :display="shortId(record.request_id)" /></template></a-table-column>
              <a-table-column title="方向" :width="70"><template #cell="{ record }">{{ HIT_DIRECTION[record.direction as HitDirection] ?? record.direction }}</template></a-table-column>
              <a-table-column title="模型" :width="140" data-index="model_code" />
              <a-table-column title="标签">
                <template #cell="{ record }">
                  <a-space wrap :size="4">
                    <a-tag v-for="l in record.labels" :key="l" size="small" class="st-tag st-tag--red" :title="l">{{ hitLabelText(l) }}</a-tag>
                    <span v-if="record.risk_level && record.risk_level !== 'none'" class="cs-sub">等级 {{ RISK_LEVEL[record.risk_level] ?? record.risk_level }}</span>
                  </a-space>
                </template>
              </a-table-column>
              <a-table-column title="处置" :width="100">
                <template #cell="{ record }">
                  <a-tooltip :content="HIT_ACTION_HINT[record.action as keyof typeof HIT_ACTION_HINT]"><span>{{ HIT_ACTION[record.action as keyof typeof HIT_ACTION] ?? record.action }}</span></a-tooltip>
                </template>
              </a-table-column>
              <a-table-column title="状态" :width="130">
                <template #cell="{ record }">
                  <LabelTag :map="HIT_STATUS" :value="record.status" />
                  <a-tag v-if="record.legal_hold" size="small" class="st-tag st-tag--blue cs-tag">法律保全</a-tag>
                </template>
              </a-table-column>
              <a-table-column title="操作" :width="80" fixed="right">
                <template #cell="{ record }"><a-button type="text" size="small" @click="open(record.id)">{{ record.status === 'pending' && canEdit ? '复核' : '查看' }}</a-button></template>
              </a-table-column>
            </template>
            <template #empty>
              <EmptyState v-if="hits.error.value" title="加载失败"><a-button @click="hits.load()">重试</a-button></EmptyState>
              <EmptyState v-else title="没有符合条件的命中记录" compact />
            </template>
          </a-table>
        </a-tab-pane>

        <a-tab-pane v-if="showViews" key="views">
          <template #title>查看申请<TabCount :count="counts.views" /></template>
          <div class="cs-tip">待审批的正文查看申请，批准后申请人可在有效期内查看一次。</div>
          <a-table :row-class="approvalRowClick.rowClass" @row-click="approvalRowClick.onRowClick" size="small"
            row-key="id"
            :data="views.items.value"
            :loading="views.loading.value"
            :pagination="views.pager"
            :scroll="{ x: 800 }"
            @page-change="views.onPageChange"
            @page-size-change="views.onPageSizeChange"
          >
            <template #columns>
              <a-table-column title="命中记录" :width="170"><template #cell="{ record }"><a-link @click="open(record.hit_id)">{{ record.hit_id }}</a-link></template></a-table-column>
              <a-table-column title="申请人" :width="120" data-index="applicant" />
              <a-table-column title="理由"><template #cell="{ record }"><div class="cs-pre">{{ record.reason }}</div></template></a-table-column>
              <a-table-column title="已等待" :width="110"><template #cell="{ record }">{{ waited(record.created_at) }}</template></a-table-column>
              <a-table-column title="操作" :width="90" fixed="right">
                <template #cell="{ record }"><a-button type="text" size="small" @click="open(record.hit_id)">审批</a-button></template>
              </a-table-column>
            </template>
            <template #empty>
              <EmptyState v-if="views.error.value" title="加载失败"><a-button @click="views.load()">重试</a-button></EmptyState>
              <EmptyState v-else title="没有待审批的查看申请" compact />
            </template>
          </a-table>
        </a-tab-pane>

        <a-tab-pane key="words" title="词库">
          <WordsTab :can-edit="canEdit" />
        </a-tab-pane>
      </a-tabs>
    </div>

    <HitDrawer v-model:visible="drawer" :hit-id="currentId" :can-edit="canEdit" @changed="onChanged" @user="openUser" />
    <UserDrawer v-model:visible="userDrawer" :user-id="userId" />
  </div>
</template>

<style scoped>
.cs-filter { margin-bottom: 12px; row-gap: 8px; }
.cs-sub { font-size: 12px; color: var(--st-text-3); }
.cs-tip { font-size: 12px; color: var(--st-text-3); margin-bottom: 12px; }
.cs-tag { margin-left: 4px; }
.cs-pre { white-space: pre-wrap; word-break: break-word; }
.cs-badge { font-size: 13px; color: var(--st-warning); font-weight: 600; }
</style>
