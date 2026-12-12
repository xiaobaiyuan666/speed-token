<script setup lang="ts">
/**
 * 「运行与对账」页签：调用服务、挂牌配置、用量记录、对账进度、对账差异、对外访问（明细放进悬停提示；
 * 没有橙色、红色项时状态表收成一行「运行与对账正常」，可展开查看明细；行与颜色的判定在 ./egress.ts statusRows）；
 * 差异表「处理」（财务，处理结论必填、写审计；运营、超管只读）。同步任务表「重试」与「重新同步全部配置」（仅超管、二次确认）
 * 收在页面底部默认折叠的「技术运维」区。
 * 权限：引擎状态、同步任务是运营、财务（财务只读），重试是运营、超管；出站拒绝记录是运营、超管；
 * 对账是运营、财务（处理仅财务，超管恒可）。
 * 用量不一致的差异只标记并等待人工处理，不自动更正。
 * 同步任务「最近错误」与出站拒绝「原因」显示一句中文（./error-text.ts），后端原文放悬停。
 */
import LabelTag from '../admin2/LabelTag.vue'
import type { LabelMap } from '../admin2/helpers'
import { computed, onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import {
  getEngineStatus,
  listEgressDenied,
  listReconcile,
  listSyncTasks,
  rebuildEngine,
  resolveReconcile,
  retrySyncTask,
  type EgressDenied,
  type EngineStatus,
  type ReconcileAction,
  type ReconcileDiff,
  type ReconcilePage,
  type SyncTask,
  type SyncTaskStatus,
} from '@/api/admin/overview'
import { useAdminSessionStore } from '@/stores/admin-session'
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import AutoTag from '@/components/AutoTag.vue'
import { formatClock, formatFromNow, formatMoney, formatNumber, formatTime } from '@/utils/format'
import ReasonModal from '@/components/ReasonModal.vue'
import { statusAllFine, statusRows } from './egress'
import { egressReasonText, syncErrorText } from './error-text'

const admin = useAdminSessionStore()
const canEngine = computed(() => admin.hasRole(['ops', 'finance']))
/** 重试同步任务、看出站拒绝记录只给运营、超管（财务只读） */
const canOps = computed(() => admin.hasRole(['ops']))
const canResolve = computed(() => admin.hasRole(['finance']))
const isSuper = computed(() => admin.role === 'super')

const status = ref<EngineStatus | null>(null)
const statusErr = ref('')
const rec = ref<ReconcilePage | null>(null)
const recErr = ref('')
const recFilter = ref<'open' | 'resolved' | ''>('open')
const recPage = reactive({ current: 1, pageSize: 10 })
const recLoading = ref(false)
const tasks = ref<SyncTask[]>([])
const taskTotal = ref(0)
const taskFilter = ref<SyncTaskStatus | ''>('')
const taskPage = reactive({ current: 1, pageSize: 10 })
const taskLoading = ref(false)
const loading = ref(false)

/** fresh：页面上的「刷新」按钮，带 ?fresh=1 让后端重新探活（进页与其他自动刷新复用 15 秒内的结果） */
async function loadStatus(fresh = false) {
  if (!canEngine.value) return
  statusErr.value = ''
  try {
    status.value = await getEngineStatus({ silent: true }, fresh)
  } catch (e) {
    statusErr.value = (e as { display?: string }).display ?? '引擎状态加载失败'
  }
}
async function loadReconcile() {
  recLoading.value = true
  recErr.value = ''
  try {
    rec.value = await listReconcile({ status: recFilter.value || undefined, page: recPage.current, page_size: recPage.pageSize }, { silent: true })
  } catch (e) {
    recErr.value = (e as { display?: string }).display ?? '对账数据加载失败'
  } finally {
    recLoading.value = false
  }
}
async function loadTasks() {
  if (!canEngine.value) return
  taskLoading.value = true
  try {
    const r = await listSyncTasks({ status: taskFilter.value || undefined, page: taskPage.current, page_size: taskPage.pageSize }, { silent: true })
    tasks.value = r.items ?? []
    taskTotal.value = r.total
  } catch {
    tasks.value = []
  } finally {
    taskLoading.value = false
  }
}
async function refresh(fresh = false) {
  loading.value = true
  await Promise.all([loadStatus(fresh), loadReconcile(), loadTasks()])
  loading.value = false
}
onMounted(() => refresh())
defineExpose({ refresh })

/* ---------------- 状态项 ---------------- */
const rows = computed(() =>
  statusRows(status.value, rec.value, Date.now(), {
    clock: (v) => formatClock(v),
    day: (v) => formatTime(v, 'MM-DD HH:mm'),
    number: (n) => formatNumber(n),
    fromNow: (v) => formatFromNow(v),
  }, canOps.value),
)
/** 全部正常时收成一行；点「查看明细」展开 */
const allFine = computed(() => statusAllFine(rows.value, !!status.value))
const showDetail = ref(false)

/* ---------------- 对账差异处理 ---------------- */
const DIFF_KIND: Record<string, string> = { token_mismatch: '用量不一致', amount_mismatch: '金额不一致', unpriced: '未定价', listing_sum: '挂牌汇总不一致' }
const ACTION_LABEL: Record<string, string> = { note: '仅登记结论', keep_hold: '维持暂挂', release_hold: '解除暂挂' }
const resolveVisible = ref(false)
const resolving = ref<ReconcileDiff | null>(null)
const resolveAction = ref<ReconcileAction>('note')
function openResolve(d: ReconcileDiff) {
  resolving.value = d
  resolveAction.value = d.kind === 'token_mismatch' ? 'keep_hold' : 'note'
  resolveVisible.value = true
}
async function doResolve(resolution: string) {
  if (!resolving.value) return
  await resolveReconcile(resolving.value.id, { action: resolveAction.value, resolution })
  Message.success('已处理')
  loadReconcile()
}
/** 差异详情：已知键翻成中文（金额按元），未知键不显示 */
const DETAIL_LABEL: Record<string, string> = {
  day: '日期', model_code: '模型', started_at: '开始时间',
  business_engine_cost_micros: '业务记账成本', spendlogs_spend_micros: '引擎消费金额', buyer_cost_micros: '买家费用', engine_cost_micros: '引擎成本',
  upstream_in_tokens: '上游输入 token', upstream_out_tokens: '上游输出 token', input_tokens: '输入 token', output_tokens: '输出 token',
  cache_read_tokens: '缓存读取 token', cache_write_tokens: '缓存写入 token',
}
const DETAIL_GROUP: Record<string, string> = { booked: '已记账', other: '上报' }
function detailPairs(o: Record<string, unknown>): string {
  return Object.entries(o)
    .filter(([k, v]) => DETAIL_LABEL[k] && v !== null && v !== undefined && typeof v !== 'object')
    .map(([k, v]) => {
      const val = k.endsWith('_micros') && typeof v === 'number' ? formatMoney(v) : k.endsWith('_at') && typeof v === 'string' ? formatTime(v, 'MM-DD HH:mm:ss') : String(v)
      return `${DETAIL_LABEL[k]} ${val}`
    })
    .join('，')
}
function detailText(d: ReconcileDiff) {
  if (!d.detail) return '—'
  const parts: string[] = []
  const top = detailPairs(d.detail as Record<string, unknown>)
  if (top) parts.push(top)
  for (const [g, label] of Object.entries(DETAIL_GROUP)) {
    const v = (d.detail as Record<string, unknown>)[g]
    if (v && typeof v === 'object') {
      const t = detailPairs(v as Record<string, unknown>)
      if (t) parts.push(`${label}：${t}`)
    }
  }
  return parts.join('；') || '—'
}

/* ---------------- 同步任务重试 ---------------- */
const retrying = ref('')
async function onRetry(t: SyncTask) {
  retrying.value = t.id
  try {
    await retrySyncTask(t.id)
    Message.success('已重新排队')
    loadTasks()
    loadStatus()
  } catch {
    /* 已提示 */
  } finally {
    retrying.value = ''
  }
}
/** 同步任务类型（outbox.Kind*） */
const SYNC_KIND: Record<string, string> = {
  'deployment.upsert': '挂牌配置', 'deployment.block': '暂停挂牌', 'deployment.unblock': '恢复挂牌', 'deployment.delete': '删除挂牌',
  'user.create': '用户开通', 'user.budget': '用户预算', 'key.create': '用户密钥', 'key.block': '停用密钥', 'key.delete': '删除密钥',
}
const syncKind = (k: string) => SYNC_KIND[k] ?? SYNC_KIND[k.replace('_', '.')] ?? k
const SYNC_STATUS: LabelMap = {
  pending: { label: '待执行', color: 'orange' },
  running: { label: '执行中', color: 'blue' },
  succeeded: { label: '已完成', color: 'green' },
  failed: { label: '失败', color: 'red' },
  abandoned: { label: '已放弃', color: 'gray' },
}

/* ---------------- 全量重建 ---------------- */
const rebuildVisible = ref(false)
async function doRebuild(reason: string) {
  const r = await rebuildEngine({ reason })
  Message.success(`已开始重新同步，共 ${r.total} 项`)
  refresh()
}

/* ---------------- 出站拒绝记录 ---------------- */
const egressVisible = ref(false)
const egress = ref<EgressDenied[]>([])
const egressTotal = ref(0)
const egressPage = ref(1)
const egressLoading = ref(false)
async function loadEgress() {
  egressLoading.value = true
  try {
    const r = await listEgressDenied({ page: egressPage.value, page_size: 20 })
    egress.value = r.items ?? []
    egressTotal.value = r.total
  } catch {
    egress.value = []
  } finally {
    egressLoading.value = false
  }
}
function openEgress() {
  egressVisible.value = true
  egressPage.value = 1
  loadEgress()
}
</script>

<template>
  <div class="et">
    <div class="st-card">
      <div class="st-section-title et-head">
        <span>运行与对账状态</span>
        <span class="et-head__ops">
          <span v-if="status" class="et-muted">检查于 {{ formatClock(status.checked_at) }}</span>
          <a-button size="small" :loading="loading" @click="refresh(true)">刷新</a-button>
        </span>
      </div>
      <a-alert v-if="statusErr" type="error" class="et-alert">{{ statusErr }}</a-alert>
      <a-alert v-if="!canEngine" type="info" class="et-alert">当前角色仅可查看对账信息。</a-alert>
      <a-alert v-else-if="!canOps" type="info" class="et-alert">当前角色仅可查看，重试由运营处理。</a-alert>
      <div v-if="allFine && !showDetail" class="et-fine">
        <span class="et-dot et-dot--green" />运行与对账正常
        <a-link class="et-link" @click="showDetail = true">查看明细</a-link>
      </div>
      <template v-else>
      <table class="et-table">
        <thead><tr><th style="width: 120px">项</th><th style="width: 220px">状态</th><th>说明</th></tr></thead>
        <tbody>
          <tr v-for="r in rows" :key="r.key">
            <td class="et-item">{{ r.item }}</td>
            <td><span :class="['et-dot', `et-dot--${r.tone}`]" />{{ r.state }}</td>
            <td class="et-muted">
              <a-tooltip v-if="r.tip" :content="r.tip" position="top"><span class="et-tip">{{ r.note }}</span></a-tooltip>
              <template v-else>{{ r.note }}</template>
              <a-link v-if="r.link === 'egress'" class="et-link" @click="openEgress">查看拒绝记录</a-link>
            </td>
          </tr>
        </tbody>
      </table>
      <a-link v-if="allFine" class="et-collapse" @click="showDetail = false">收起明细</a-link>
      </template>
    </div>

    <div class="st-card">
      <div class="st-section-title et-head">
        <span>对账差异</span>
        <a-radio-group v-model="recFilter" type="button" size="small" @change="() => { recPage.current = 1; loadReconcile() }">
          <a-radio value="open">待处理</a-radio>
          <a-radio value="resolved">已处理</a-radio>
          <a-radio value="">全部</a-radio>
        </a-radio-group>
      </div>
      <a-alert v-if="recErr" type="error" class="et-alert">{{ recErr }}</a-alert>
      <a-table
        :data="rec?.items ?? []"
        :loading="recLoading"
        row-key="id"
        size="small"
        :pagination="{ current: recPage.current, pageSize: recPage.pageSize, total: rec?.total ?? 0, showTotal: true }"
        @page-change="(p: number) => { recPage.current = p; loadReconcile() }"
      >
        <template #empty><EmptyState compact :title="recFilter === 'open' ? '没有待处理的对账差异' : '没有对账差异'" /></template>
        <template #columns>
          <a-table-column title="发现时间" :width="140"><template #cell="{ record }"><span class="st-num">{{ formatTime(record.created_at, 'MM-DD HH:mm:ss') }}</span></template></a-table-column>
          <a-table-column title="类型" :width="120"><template #cell="{ record }">{{ DIFF_KIND[record.kind] ?? record.kind }}</template></a-table-column>
          <a-table-column title="请求 ID" :width="190"><template #cell="{ record }"><span class="st-num et-ellipsis">{{ record.request_id }}</span></template></a-table-column>
          <a-table-column title="挂牌" :width="160"><template #cell="{ record }"><span class="st-num et-ellipsis">{{ record.listing_id ?? '—' }}</span></template></a-table-column>
          <a-table-column title="详情"><template #cell="{ record }"><span class="et-muted et-ellipsis" :title="detailText(record)">{{ detailText(record) }}</span></template></a-table-column>
          <a-table-column title="状态 / 结论" :width="180">
            <template #cell="{ record }">
              <a-tag size="small" :class="['st-tag', record.status === 'open' ? 'st-tag--orange' : 'st-tag--green']">{{ record.status === 'open' ? '待处理' : '已处理' }}</a-tag>
              <AutoTag v-if="record.auto_rule" :rule="record.auto_rule" :label="record.auto_rule === 'reconcile_diff.backfilled' ? '之后已补录一致自动关闭' : '金额差 ≤ 1 分且 token 差 ≤ 1，容差关闭'" />
              <div v-if="record.resolution" class="et-muted et-small">{{ ACTION_LABEL[record.resolve_action ?? ''] ?? '' }}：{{ record.resolution }}</div>
            </template>
          </a-table-column>
          <a-table-column title="操作" :width="80">
            <template #cell="{ record }">
              <a-tooltip v-if="record.status === 'open' && !canResolve" content="差异由财务处理，运营只读"><a-button type="text" size="small" disabled>处理</a-button></a-tooltip>
              <a-button v-else-if="record.status === 'open'" type="text" size="small" @click="openResolve(record)">处理</a-button>
            </template>
          </a-table-column>
        </template>
      </a-table>
      <div v-if="rec?.runs?.length" class="et-muted et-small et-runs">
        最近一次对账：{{ rec.runs[0].kind === 'daily' ? '日对账' : '增量' }}，窗口 {{ formatTime(rec.runs[0].window_start, 'HH:mm') }}–{{ formatTime(rec.runs[0].window_end, 'HH:mm') }}，
        扫描 {{ rec.runs[0].scanned }} 条、补录 {{ rec.runs[0].backfilled }}、不一致 {{ rec.runs[0].mismatched }}、金额差 <Money :value="rec.runs[0].amount_diff_micros" trim />
      </div>
    </div>

    <a-collapse v-if="canEngine" :bordered="false" class="st-card et-ops">
      <a-collapse-item key="ops" header="技术运维">
      <div class="st-section-title et-head">
        <span>同步任务</span>
        <a-space :size="8">
        <a-select v-model="taskFilter" size="small" allow-clear placeholder="全部状态" style="width: 130px" @change="() => { taskPage.current = 1; loadTasks() }">
          <a-option v-for="(v, k) in SYNC_STATUS" :key="k" :value="k">{{ v.label }}</a-option>
        </a-select>
        <a-button v-if="isSuper" size="small" status="danger" @click="rebuildVisible = true">重新同步全部配置</a-button>
        </a-space>
      </div>
      <a-table
        :data="tasks"
        :loading="taskLoading"
        row-key="id"
        size="small"
        :pagination="{ current: taskPage.current, pageSize: taskPage.pageSize, total: taskTotal, showTotal: true }"
        @page-change="(p: number) => { taskPage.current = p; loadTasks() }"
      >
        <template #empty><EmptyState compact title="没有同步任务" /></template>
        <template #columns>
          <a-table-column title="任务" :width="150"><template #cell="{ record }">{{ syncKind(record.kind) }}</template></a-table-column>
          <a-table-column title="对象" :width="200"><template #cell="{ record }"><span class="st-num">{{ record.object_id }}</span></template></a-table-column>
          <a-table-column title="状态" :width="90">
            <template #cell="{ record }"><LabelTag :map="SYNC_STATUS" :value="record.status" /></template>
          </a-table-column>
          <a-table-column title="重试次数" :width="80" align="right"><template #cell="{ record }"><span class="st-num">{{ record.attempts }}</span></template></a-table-column>
          <a-table-column title="最近错误"><template #cell="{ record }"><span class="et-ellipsis et-err" :title="record.last_error ?? ''">{{ syncErrorText(record.last_error) }}</span></template></a-table-column>
          <a-table-column title="更新时间" :width="130"><template #cell="{ record }"><span class="st-num">{{ formatTime(record.updated_at, 'MM-DD HH:mm:ss') }}</span></template></a-table-column>
          <a-table-column title="操作" :width="70">
            <template #cell="{ record }">
              <a-button v-if="canOps && (record.status === 'failed' || record.status === 'abandoned')" type="text" size="small" :loading="retrying === record.id" @click="onRetry(record)">重试</a-button>
            </template>
          </a-table-column>
        </template>
      </a-table>
      </a-collapse-item>
    </a-collapse>

    <!-- 处理对账差异 -->
    <ReasonModal :min-length="2" audit v-model:visible="resolveVisible" title="处理对账差异" label="处理结论" ok-text="提交" :max-length="1000"
      tip="用量不一致的差异不会自动更正；如需冲正或退款，请通过争议处理或调账办理。" :action="doResolve">
      <div v-if="resolving" class="et-resolve">
        <div class="et-muted et-small">请求 <span class="st-num">{{ resolving.request_id }}</span> · {{ DIFF_KIND[resolving.kind] }}</div>
        <a-radio-group v-model="resolveAction" class="et-resolve__acts">
          <a-radio value="note">仅登记结论</a-radio>
          <a-radio value="keep_hold" :disabled="resolving.kind !== 'token_mismatch'">维持暂挂</a-radio>
          <a-radio value="release_hold" :disabled="resolving.kind !== 'token_mismatch' || !resolving.usage_record_id">解除暂挂（恢复结算）</a-radio>
        </a-radio-group>
      </div>
    </ReasonModal>

    <!-- 重新同步全部配置 -->
    <ReasonModal :min-length="2" audit v-model:visible="rebuildVisible" title="重新同步全部配置" ok-text="确认同步" danger :action="doRebuild"
      tip="将全部挂牌与用户密钥重新同步到网关，执行期间网关负载升高，仅在配置不一致时使用。" />

    <!-- 出站代理拒绝记录 -->
    <a-drawer v-model:visible="egressVisible" title="出站代理拒绝记录" width="min(760px, 100vw)" :footer="false">
      <a-table :data="egress" :loading="egressLoading" row-key="id" size="small"
        :pagination="{ current: egressPage, pageSize: 20, total: egressTotal, showTotal: true }" @page-change="(p: number) => { egressPage = p; loadEgress() }">
        <template #empty><EmptyState compact title="没有拒绝记录" description="出站代理拦截访问内网、回环、保留地址等请求时记录" /></template>
        <template #columns>
          <a-table-column title="时间" :width="150"><template #cell="{ record }"><span class="st-num">{{ formatTime(record.created_at, 'MM-DD HH:mm:ss') }}</span></template></a-table-column>
          <a-table-column title="目的主机"><template #cell="{ record }"><span class="st-num">{{ record.host }}{{ record.port ? ':' + record.port : '' }}</span></template></a-table-column>
          <a-table-column title="解析 IP" :width="130"><template #cell="{ record }"><span class="st-num">{{ record.ip ?? '—' }}</span></template></a-table-column>
          <a-table-column title="原因" :width="160"><template #cell="{ record }"><span :title="record.reason ?? ''">{{ egressReasonText(record.reason) }}</span></template></a-table-column>
          <a-table-column title="挂牌" :width="150"><template #cell="{ record }"><span class="st-num">{{ record.listing_id ?? '—' }}</span></template></a-table-column>
        </template>
      </a-table>
    </a-drawer>
  </div>
</template>

<style scoped>
.et { display: flex; flex-direction: column; gap: 16px; }
.et-head { display: flex; justify-content: space-between; align-items: center; }
.et-head__ops { display: inline-flex; gap: 8px; align-items: center; font-weight: 400; }
.et-alert { margin-bottom: 12px; }
.et-table { width: 100%; border-collapse: collapse; font-size: 13px; }
.et-table th { text-align: left; font-weight: 600; padding: 7px 16px; border-bottom: 1px solid var(--st-table-line); }
.et-table td { padding: 9px 16px; border-bottom: 1px solid var(--st-table-line); vertical-align: top; }
.et-item { font-weight: 600; }
.et-muted { color: var(--st-text-3); }
.et-small { font-size: 12px; }
.et-link { margin-left: 8px; }
.et-fine { display: flex; align-items: center; font-size: 13px; padding: 4px 0; }
.et-tip { cursor: help; border-bottom: 1px dashed var(--st-text-4); }
.et-collapse { margin-top: 8px; font-size: 12px; }
.et-dot { display: inline-block; width: 8px; height: 8px; border-radius: 50%; margin-right: 8px; vertical-align: middle; }
.et-dot--green { background: var(--st-success); }
.et-dot--orange { background: var(--st-warning); }
.et-dot--red { background: var(--st-danger); }
.et-dot--gray { background: var(--st-text-4); }
.et-ellipsis { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; display: block; max-width: 100%; }
.et-err { color: var(--st-danger); font-size: 12px; }
.et-runs { margin-top: 8px; }
.et-resolve { margin-bottom: 12px; }
.et-ops :deep(.arco-collapse-item-header) { font-weight: 600; }
.et-resolve__acts { margin-top: 8px; }
</style>
