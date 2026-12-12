<script setup lang="ts">
/**
 * API Key：列表（名称搜索、状态筛选）、创建 / 编辑弹窗、只显示一次的明文 Key、
 * 启用 / 禁用开关（禁用二次确认）、重置（二次确认）、删除（输入 Key 名称确认）、「高级：自定义路由」抽屉；弹窗含 IP 白名单与单 Key 并发上限。
 * 接口：GET/POST /api/console/buy/keys、PATCH/DELETE …/{id}、POST …/{id}/disable|enable|rotate。
 * 地址带 ?edit=<Key ID>（推理接口「只用官方直连」等 Key 级设置的报错 help 指到这里）时直接打开这把 Key 的编辑框。
 */
import { computed, onMounted, reactive, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import Term from '@/components/Term.vue'
import { Message, Modal } from '@arco-design/web-vue'
import { IconPlus, IconSearch } from '@arco-design/web-vue/es/icon'
import dayjs from 'dayjs'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import CopyText from '@/components/CopyText.vue'
import Money from '@/components/Money.vue'
import {
  deleteKey,
  disableKey,
  enableKey,
  listKeys,
  rotateKey,
  type ApiKey,
  type ApiKeyCreated,
  type KeyStatus,
  type RouteSummary,
} from '@/api/console/keys'
import { formatDate, formatFromNow, formatTime } from '@/utils/format'
import { periodLabel, rateText, resetText, usageProgress } from '@/utils/keyBudget'
import KeyFormModal from './ApiKeys/KeyFormModal.vue'
import KeySecretModal from './ApiKeys/KeySecretModal.vue'
import KeyRoutesDrawer from './ApiKeys/KeyRoutesDrawer.vue'
import { errMsg, loadBaseUrl, loadModelOptions, type ModelOption } from './Usage/util'
import { getRouting } from '@/api/console/routing'
import { listProjects, setKeyProject, type Project } from '@/api/console/projects' // Key 所属项目
import { projectName } from '@/utils/projects'
import { useSessionStore } from '@/stores/session'
import { openContact } from '@/composables/contact'

const PAGE_SIZE = 20

const filters = reactive({ name: '', status: '' as '' | KeyStatus })
const applied = reactive({ name: '', status: '' as '' | KeyStatus })
const page = ref(1)
const rows = ref<ApiKey[]>([])
const total = ref(0)
const keyLimit = ref(20)
const session = useSessionStore()
const keyCount = ref(0)
const platformRpm = ref<number | null>(null) // 平台单 Key 默认 RPM（表单提示与校验用）
const loading = ref(false)
const loaded = ref(false)
const loadError = ref('')

const accountOfficialOnly = ref(false)
const baseUrl = ref('')
const modelOptions = ref<ModelOption[]>([])
const modelsLoading = ref(false)

const atLimit = computed(() => keyCount.value >= keyLimit.value)
const filtered = computed(() => !!applied.name || !!applied.status)

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    const r = await listKeys(
      { page: page.value, page_size: PAGE_SIZE, name: applied.name || undefined, status: applied.status || undefined },
      { silent: true },
    )
    rows.value = r.items ?? []
    total.value = r.total
    keyLimit.value = r.key_limit || 20
    keyCount.value = r.key_count
    platformRpm.value = r.platform_rpm ?? null
    if (r.items?.[0]) accountOfficialOnly.value = r.items[0].account_route_source === 'official_only'
    loaded.value = true
  } catch (e) {
    loadError.value = errMsg(e, '加载失败，请重试')
  } finally {
    loading.value = false
  }
}

function search() {
  applied.name = filters.name.trim()
  applied.status = filters.status
  page.value = 1
  load()
}
function resetFilters() {
  filters.name = ''
  filters.status = ''
  search()
}
function onPage(p: number) {
  page.value = p
  load()
}

/* ---------------- 所属项目（一把 Key 只属于一个项目；null = 未分组） ---------------- */

const projects = ref<Project[]>([])
const projectNames = computed(() => new Map(projects.value.map((p) => [p.id, p.name])))
const projectOptions = computed(() => [
  { value: '', label: '未分组' },
  ...projects.value.filter((p) => !p.archived).map((p) => ({ value: p.id, label: p.name })),
])
function loadProjects() {
  listProjects(true, { silent: true })
    .then((r) => (projects.value = r.items ?? []))
    .catch(() => {})
}
const archivedProject = (id: string | null | undefined) => !!id && !!projects.value.find((p) => p.id === id)?.archived
const movingKey = ref('')
async function moveKey(k: ApiKey, v: unknown) {
  const to = typeof v === 'string' && v ? v : null
  if ((k.project_id ?? null) === to) return
  movingKey.value = k.id
  try {
    await setKeyProject(k.id, to)
    k.project_id = to
    Message.success(to ? `已移到项目「${projectName(to, projectNames.value)}」` : '已移出项目（未分组）')
  } catch (e) {
    Message.error(errMsg(e, '移动失败'))
  } finally {
    movingKey.value = ''
  }
}

const route = useRoute()
const router = useRouter()

/** ?edit=<Key ID>：打开这把 Key 的编辑框（先在当前页找，找不到按 ID 在全部 Key 里找；没有就提示）。打开后从地址上去掉，关掉弹窗再刷新不会重开 */
async function openEditFromQuery() {
  const id = typeof route.query.edit === 'string' ? route.query.edit : ''
  if (!id) return
  let k = rows.value.find((r) => r.id === id)
  if (!k) {
    try {
      k = (await listKeys({ page: 1, page_size: 100 }, { silent: true })).items?.find((r) => r.id === id)
    } catch {
      k = undefined
    }
  }
  const rest = { ...route.query }
  delete rest.edit
  void router.replace({ query: rest })
  if (k) openEdit(k)
  else Message.warning('未找到该 API Key，可能已删除')
}

onMounted(async () => {
  load().then(openEditFromQuery)
  loadProjects()
  getRouting({ silent: true })
    .then((r) => (accountOfficialOnly.value = r.route_source === 'official_only'))
    .catch(() => {})
  loadBaseUrl().then((u) => (baseUrl.value = u))
  modelsLoading.value = true
  loadModelOptions()
    .then((o) => (modelOptions.value = o))
    .finally(() => (modelsLoading.value = false))
})

/* ---------------- 创建 / 编辑 ---------------- */

const formVisible = ref(false)
const editing = ref<ApiKey | null>(null)
const secretVisible = ref(false)
const created = ref<ApiKeyCreated | null>(null)
const rotated = ref(false)

function openCreate() {
  if (atLimit.value) return
  editing.value = null
  formVisible.value = true
}
function openEdit(k: ApiKey) {
  editing.value = k
  formVisible.value = true
}
/** 是否需要隐私披露确认：以会话的 disclosure_acked 为准（确认一次即可，删光 Key 后再建不用再确认）；没有该字段时按「还没有 Key」 */
const ackedNow = ref(false)
const needDisclosure = computed(() => {
  if (ackedNow.value) return false
  const acked = session.account?.disclosure_acked
  return acked === undefined ? keyCount.value === 0 : !acked
})
function onCreated(k: ApiKeyCreated) {
  ackedNow.value = true
  created.value = k
  rotated.value = false
  secretVisible.value = true
  page.value = 1
  load()
}
function onUpdated(k: ApiKey) {
  const i = rows.value.findIndex((r) => r.id === k.id)
  if (i >= 0) rows.value[i] = k
}

/* ---------------- 高级：自定义路由 ---------------- */

const routesVisible = ref(false)
const routesKey = ref<ApiKey | null>(null)
function openRoutes(k: ApiKey) {
  routesKey.value = k
  routesVisible.value = true
}
function onRoutesSaved(id: string, models: string[]) {
  const i = rows.value.findIndex((r) => r.id === id)
  if (i >= 0) rows.value[i] = { ...rows.value[i], custom_route_models: models }
  void load() // 「生效路由」摘要由后端叠加，改完重新取
}

/** 生效路由摘要（旧接口没有 route_summary 时按已有字段兜底） */
function routeOf(k: ApiKey): RouteSummary {
  if (k.route_summary) return k.route_summary
  const official = k.effective_route_source === 'official_only'
  return {
    source: official ? 'official_only' : 'any',
    source_from: !official ? 'none' : k.account_route_source === 'official_only' ? (k.route_source === 'official_only' ? 'both' : 'account') : 'key',
    self_only: false,
    allow_overhead: false,
    custom_models: k.custom_route_models?.length ?? 0,
    text: official ? '只用官方直连' : '不限来源',
  }
}

/* ---------------- 启停 / 重置 / 删除 ---------------- */

const busy = reactive<Record<string, boolean>>({})

function replaceRow(k: ApiKey) {
  const i = rows.value.findIndex((r) => r.id === k.id)
  if (i >= 0) rows.value[i] = k
}

async function setEnabled(k: ApiKey, on: boolean): Promise<boolean> {
  busy[k.id] = true
  try {
    const nk = on ? await enableKey(k.id, { silent: true }) : await disableKey(k.id, { silent: true })
    replaceRow(nk)
    Message.success(on ? '已启用' : '已禁用')
    return true
  } catch (e) {
    const m = errMsg(e)
    if (m) Message.error(m)
    return false
  } finally {
    busy[k.id] = false
  }
}

function beforeSwitch(k: ApiKey) {
  return (next: string | number | boolean) =>
    new Promise<boolean>((resolve) => {
      if (next) {
        setEnabled(k, true).then(resolve)
        return
      }
      Modal.warning({
        title: `禁用「${k.name}」？`,
        content: '禁用后使用该 Key 的请求会立即失败。之后可以随时重新启用。',
        hideCancel: false,
        okText: '禁用',
        cancelText: '取消',
        onOk: () => setEnabled(k, false).then(resolve),
        onCancel: () => resolve(false),
      })
    })
}

function confirmRotate(k: ApiKey) {
  Modal.warning({
    title: `重置「${k.name}」？`,
    content: '旧 Key 立即失效，已用额度保留。重置后会显示一次新的完整 Key。',
    hideCancel: false,
    okText: '重置',
    cancelText: '取消',
    onBeforeOk: async () => {
      try {
        const nk = await rotateKey(k.id, { silent: true })
        replaceRow(nk)
        created.value = nk
        rotated.value = true
        secretVisible.value = true
        return true
      } catch (e) {
        const m = errMsg(e, '重置失败，请重试')
        if (m) Message.error(m)
        return false
      }
    },
  })
}

const delVisible = ref(false)
const delTarget = ref<ApiKey | null>(null)
const delInput = ref('')
const deleting = ref(false)
function openDelete(k: ApiKey) {
  delTarget.value = k
  delInput.value = ''
  delVisible.value = true
}
async function doDelete(): Promise<boolean> {
  const k = delTarget.value
  if (!k || delInput.value.trim() !== k.name) return false
  deleting.value = true
  try {
    await deleteKey(k.id, { silent: true })
    Message.success('已删除')
    delVisible.value = false
    if (rows.value.length === 1 && page.value > 1) page.value -= 1
    load()
    return true
  } catch (e) {
    const m = errMsg(e, '删除失败，请重试')
    if (m) Message.error(m)
    return false
  } finally {
    deleting.value = false
  }
}

/* ---------------- 展示 ---------------- */

// 总额度进度条与周期额度一样按这把 Key 的预警阈值变色（达到最低阈值变黄、用满变红）
function quotaProgress(k: ApiKey) {
  return usageProgress(k.quota_used_micros, k.quota_limit_micros, k.alert_thresholds_ppm)
}
// 周期额度进度（达到最低预警阈值变黄、用满变红）
function periodProgress(k: ApiKey) {
  return k.period_usage ? usageProgress(k.period_usage.used_micros, k.period_usage.limit_micros, k.alert_thresholds_ppm) : null
}
function progressColor(st?: 'normal' | 'warning' | 'danger') {
  return st === 'danger' ? 'var(--st-danger)' : st === 'warning' ? 'var(--st-warning)' : 'var(--st-primary-fill)'
}
type ExpiryTone = 'expired' | 'soon' | ''
function expiryTone(k: ApiKey): ExpiryTone {
  if (!k.expires_at) return ''
  if (k.expired || dayjs(k.expires_at).isBefore(dayjs())) return 'expired'
  if (dayjs(k.expires_at).diff(dayjs(), 'day', true) <= 7) return 'soon'
  return ''
}
</script>

<template>
  <div class="st-page">
    <PageHeader description="管理调用凭证，可设置额度、可用模型与有效期。">
      <template #extra>
        <a-tooltip v-if="atLimit" :content="`每个账号最多 ${keyLimit} 个 Key，请先删除不用的 Key`">
          <a-button type="primary" disabled>
            <template #icon><IconPlus /></template>创建 Key
          </a-button>
        </a-tooltip>
        <a-button v-else type="primary" @click="openCreate">
          <template #icon><IconPlus /></template>创建 Key
        </a-button>
      </template>
    </PageHeader>

    <a-alert type="info" class="keys__tip">
      Key 只在创建时完整显示一次，请妥善保存。接入地址
      <CopyText v-if="baseUrl" :text="baseUrl" success-text="已复制接入地址" />
      <span v-else class="st-num">…</span>
      <span class="keys__tip-sub">（Anthropic 兼容接口地址不含 /v1）</span>
      <router-link to="/docs/quickstart" class="keys__tip-link">接入文档</router-link>
      <router-link to="/docs/query-api#credits" class="keys__tip-link">余额与用量查询接口</router-link>
      <div class="keys__tip-sub">用 Claude Code、Codex、OpenCode 等？创建或重置 Key 后，在弹窗里选应用点「导入」，一键加到 CC Switch，不用手动填配置。</div>
    </a-alert>

    <div class="st-card">
      <div class="keys__filters">
        <a-input v-model="filters.name" placeholder="名称搜索" allow-clear style="width: 220px" @press-enter="search">
          <template #prefix><IconSearch /></template>
        </a-input>
        <a-select v-model="filters.status" placeholder="状态" allow-clear style="width: 140px">
          <a-option value="enabled">启用</a-option>
          <a-option value="disabled">禁用</a-option>
        </a-select>
        <div class="keys__filters-right">
          <a-button type="primary" @click="search">查询</a-button>
          <a-button @click="resetFilters">重置</a-button>
        </div>
      </div>

      <a-alert v-if="loadError" type="error" class="keys__err">
        {{ loadError }}
        <template #action><a-button size="mini" @click="load">重试</a-button></template>
      </a-alert>

      <EmptyState
        v-else-if="loaded && !loading && rows.length === 0 && !filtered && keyCount === 0"
        title="暂无 API Key"
        description="创建 API Key 后即可通过 OpenAI 或 Anthropic 兼容接口调用模型。"
      >
        <a-button type="primary" @click="openCreate">
          <template #icon><IconPlus /></template>创建 Key
        </a-button>
        <router-link to="/hall"><a-button>浏览模型</a-button></router-link>
      </EmptyState>

      <a-table
        v-else
        :data="rows"
        :loading="loading"
        row-key="id"
        :bordered="false"
        :scroll="{ x: 1354 }"
        :pagination="total > PAGE_SIZE ? { current: page, pageSize: PAGE_SIZE, total, showTotal: true } : false"
        @page-change="onPage"
      >
        <template #empty>
          <EmptyState compact title="无匹配结果" />
        </template>
        <template #columns>
          <a-table-column title="名称" :width="154">
            <template #cell="{ record }">
              <div class="keys__name">{{ record.name }}</div>
              <div v-if="record.remark" class="keys__remark">{{ record.remark }}</div>
              <div v-if="record.created_via === 'quick_buy' && !record.remark" class="keys__remark">一键创建</div>
              <!-- Playground 专用 Key（平台在服务端使用，没有可复制的明文，不能重置） -->
              <div v-if="record.created_via === 'playground'" class="keys__remark">在线体验专用</div>
            </template>
          </a-table-column>
          <a-table-column title="Key" :width="170">
            <template #cell="{ record }">
              <a-tooltip content="完整 Key 仅创建时可见">
                <span class="st-num keys__masked">{{ record.key_masked }}</span>
              </a-tooltip>
            </template>
          </a-table-column>
          <!-- 所属项目（项目的预算与策略与这把 Key 的设置同时生效，取最严） -->
          <a-table-column title="项目" :width="140">
            <template #cell="{ record }">
              <a-select
                v-if="!archivedProject(record.project_id)"
                :model-value="record.project_id ?? ''"
                :options="projectOptions"
                :loading="movingKey === record.id"
                size="small"
                :bordered="false"
                aria-label="所属项目"
                @change="(v: unknown) => moveKey(record, v)"
              />
              <template v-else>
                <a-tooltip content="所属项目已归档，该 Key 无法调用，请移至其他项目">
                  <a-tag size="small" class="st-tag st-tag--gray">{{ projectName(record.project_id, projectNames) }}（已归档）</a-tag>
                </a-tooltip>
                <a-select :options="projectOptions" size="mini" placeholder="移动到项目" aria-label="移动到项目" @change="(v: unknown) => moveKey(record, v)" />
              </template>
            </template>
          </a-table-column>
          <a-table-column title="额度（已用 / 上限）" :width="170">
            <template #cell="{ record }">
              <div class="keys__quota">
                <span class="keys__muted">总额度</span>
                <Money :value="record.quota_used_micros" />
                <span class="keys__sep">/</span>
                <Money v-if="record.quota_limit_micros != null" :value="record.quota_limit_micros" />
                <span v-else class="keys__muted">不限</span>
              </div>
              <a-progress
                v-if="record.quota_limit_micros != null"
                :percent="(quotaProgress(record)?.percent ?? 0) / 100"
                :color="progressColor(quotaProgress(record)?.status)"
                :show-text="false"
                size="small"
                class="keys__bar"
              />
              <!-- 周期额度（本周期已用 / 上限、重置时间）与 RPM / TPM -->
              <template v-if="record.period_usage">
                <div class="keys__quota keys__period">
                  <span class="keys__muted">{{ periodLabel(record.quota_period) }}</span>
                  <Money :value="record.period_usage.used_micros" />
                  <span class="keys__sep">/</span>
                  <Money v-if="record.period_usage.limit_micros != null" :value="record.period_usage.limit_micros" />
                </div>
                <a-progress
                  v-if="periodProgress(record)"
                  :percent="(periodProgress(record)?.percent ?? 0) / 100"
                  :color="progressColor(periodProgress(record)?.status)"
                  :show-text="false"
                  size="small"
                  class="keys__bar"
                />
                <div class="keys__remark">{{ resetText(record.period_usage.reset_at) }}</div>
              </template>
              <div v-if="rateText(record.rpm_limit, record.tpm_limit)" class="keys__remark">{{ rateText(record.rpm_limit, record.tpm_limit) }}</div>
            </template>
          </a-table-column>
          <a-table-column title="可用模型" :width="110">
            <template #cell="{ record }">
              <span v-if="!record.model_scope" class="keys__muted">全部</span>
              <a-popover v-else position="bottom">
                <span class="keys__link">{{ record.model_scope.length }} 个模型</span>
                <template #content>
                  <div v-for="m in record.model_scope" :key="m" class="st-num keys__pop">{{ m }}</div>
                </template>
              </a-popover>
              <div v-if="record.ip_allowlist?.length || record.max_concurrency != null" class="keys__remark">
                <a-tooltip v-if="record.ip_allowlist?.length" :content="record.ip_allowlist.join('，')">
                  <span>IP 白名单 {{ record.ip_allowlist.length }} 条</span>
                </a-tooltip>
                <template v-if="record.ip_allowlist?.length && record.max_concurrency != null"> · </template>
                <span v-if="record.max_concurrency != null">并发 ≤ {{ record.max_concurrency }}</span>
              </div>
            </template>
          </a-table-column>
          <!-- 账号级偏好 + Key 级偏好 + 自定义路由叠加后实际生效的路由 -->
          <a-table-column title="生效路由" :width="160">
            <template #cell="{ record }">
              <a-popover position="bottom">
                <div class="keys__route">
                  <a-tag v-if="routeOf(record).source === 'official_only'" size="small" class="st-tag st-tag--blue keys__src">
                    只用官方直连<template v-if="routeOf(record).source_from === 'account'">·账号</template><template v-else-if="routeOf(record).source_from === 'key'">·本 Key</template>
                  </a-tag>
                  <span v-else class="keys__muted">不限来源</span>
                  <a-tag v-if="routeOf(record).self_only" size="small" class="st-tag st-tag--green keys__src">只用自营·账号</a-tag>
                  <div class="keys__remark">
                    <template v-if="routeOf(record).custom_models">{{ routeOf(record).custom_models }} 个模型自定义路由</template>
                    <Term v-else k="智能路由">自动选卖家（智能路由）</Term>
                  </div>
                </div>
                <template #content>
                  <div class="keys__route-pop">
                    <div class="keys__route-text">{{ routeOf(record).text }}</div>
                    <div v-if="record.custom_route_models?.length" class="keys__route-models">
                      自定义路由的模型：<span v-for="m in record.custom_route_models" :key="m" class="st-num keys__pop">{{ m }} </span>
                    </div>
                    <router-link to="/buy/routing" class="keys__link">路由配置</router-link>
                  </div>
                </template>
              </a-popover>
            </template>
          </a-table-column>
          <a-table-column title="过期时间" :width="110">
            <template #cell="{ record }">
              <span v-if="!record.expires_at" class="keys__muted">永不过期</span>
              <a-tooltip v-else :content="formatTime(record.expires_at)">
                <span :class="`keys__exp--${expiryTone(record)}`">
                  {{ formatDate(record.expires_at) }}<template v-if="expiryTone(record) === 'expired'"> 已过期</template>
                </span>
              </a-tooltip>
            </template>
          </a-table-column>
          <a-table-column title="最近使用" :width="110">
            <template #cell="{ record }">
              <a-tooltip v-if="record.last_used_at" :content="formatTime(record.last_used_at)">
                <span>{{ formatFromNow(record.last_used_at) }}</span>
              </a-tooltip>
              <span v-else class="keys__muted">从未使用</span>
            </template>
          </a-table-column>
          <a-table-column title="状态" :width="100">
            <template #cell="{ record }">
              <!-- 内容安全处置停用的 Key 不能自行重新启用 -->
              <template v-if="record.platform_locked">
                <a-tooltip content="该 Key 因违反内容安全规范已被平台停用，无法自行启用。如有异议，请联系平台申请复核。">
                  <a-tag size="small" class="st-tag st-tag--red">平台停用</a-tag>
                </a-tooltip>
                <!-- 提示处直接给按钮 -->
                <a-link class="keys__mini" @click="openContact({ topic: 'complaint', objectRef: record.id, draft: '申请复核这把 Key 的停用：' })">申请复核</a-link>
              </template>
              <a-switch
                v-else
                :model-value="record.status === 'enabled'"
                :loading="busy[record.id]"
                :before-change="beforeSwitch(record)"
                size="small"
                checked-text="启用"
                unchecked-text="禁用"
              />
            </template>
          </a-table-column>
          <a-table-column title="操作" :width="290" fixed="right">
            <template #cell="{ record }">
              <a-space :size="0">
                <a-button type="text" size="small" @click="openEdit(record)">编辑</a-button>
                <a-button type="text" size="small" @click="openRoutes(record)">此 Key 的路由</a-button>
                <a-button v-if="record.created_via !== 'playground'" type="text" size="small" @click="confirmRotate(record)">重置</a-button>
                <a-button type="text" size="small" status="danger" @click="openDelete(record)">删除</a-button>
              </a-space>
            </template>
          </a-table-column>
        </template>
      </a-table>
      <div v-if="loaded && rows.length && total <= PAGE_SIZE" class="keys__count">共 {{ total }} 条 · 已创建 {{ keyCount }} / {{ keyLimit }} 个</div>
    </div>

    <KeyFormModal
      v-model:visible="formVisible"
      :editing="editing"
      :model-options="modelOptions"
      :models-loading="modelsLoading"
      :account-official-only="accountOfficialOnly"
      :first-key="needDisclosure"
      :platform-rpm="platformRpm"
      @created="onCreated"
      @updated="onUpdated"
    />
    <KeyRoutesDrawer v-model:visible="routesVisible" :api-key="routesKey" :model-options="modelOptions" @saved="onRoutesSaved" />
    <KeySecretModal v-model:visible="secretVisible" :created="created" :rotated="rotated" :base-url="baseUrl" />

    <a-modal
      v-model:visible="delVisible"
      title="删除 Key"
      :width="480"
      :ok-loading="deleting"
      ok-text="删除"
      :ok-button-props="{ status: 'danger', disabled: !delTarget || delInput.trim() !== delTarget.name }"
      unmount-on-close
      :on-before-ok="doDelete"
    >
      <div v-if="delTarget" class="keys__del">
        <p>删除后使用该 Key 的请求会立即失败，且无法恢复。已产生的用量明细保留。</p>
        <p>请输入 Key 名称「<b>{{ delTarget.name }}</b>」确认：</p>
        <a-input v-model="delInput" :placeholder="delTarget.name" @press-enter="doDelete" />
      </div>
    </a-modal>
  </div>
</template>

<style scoped>
.keys__tip :deep(.arco-alert-content) { display: flex; align-items: center; flex-wrap: wrap; gap: 4px; font-size: 13px; }
.keys__tip-sub { color: var(--st-text-3); font-size: 12px; }
.keys__tip-link { margin-left: 10px; font-size: 12px; }
.keys__filters { display: flex; gap: 12px; align-items: center; margin-bottom: 16px; flex-wrap: wrap; }
.keys__filters-right { margin-left: auto; display: flex; gap: 8px; }
.keys__err { margin-bottom: 12px; }
.keys__name { font-weight: 500; color: var(--st-text-1); }
.keys__remark { font-size: 12px; color: var(--st-text-3); margin-top: 2px; }
.keys__masked { font-size: 13px; color: var(--st-text-2); }
.keys__quota { display: flex; align-items: center; gap: 4px; font-size: 13px; }
.keys__sep { color: var(--st-text-4); }
.keys__bar { margin-top: 4px; width: 160px; }
.keys__period { margin-top: 6px; }
.keys__muted { color: var(--st-text-3); }
.keys__mini { margin-left: 6px; font-size: 12px; }
.keys__link { color: var(--st-primary-active); cursor: default; border-bottom: 1px dashed currentColor; }
.keys__link-sub { cursor: default; border-bottom: 1px dashed currentColor; display: inline-block; }
.keys__pop { font-size: 12px; line-height: 20px; }
.keys__route { display: flex; flex-wrap: wrap; align-items: center; gap: 4px; cursor: default; }
.keys__route .keys__remark { width: 100%; margin-top: 0; }
.keys__route-pop { max-width: 320px; display: flex; flex-direction: column; gap: 6px; font-size: 12px; line-height: 18px; }
.keys__route-text { color: var(--st-text-1); }
.keys__route-models { color: var(--st-text-2); }
.keys__src { margin-left: 6px; }
.keys__exp--soon { color: var(--st-warning); }
.keys__exp--expired { color: var(--st-danger); }
.keys__count { margin-top: 12px; text-align: right; font-size: 12px; color: var(--st-text-3); }
.keys__del p { margin: 0 0 10px; font-size: 13px; color: var(--st-text-2); }
</style>
