<script setup lang="ts">
/**
 * 「项目」（轻量团队管控）：一个账号下建多个项目，每个项目有自己的 Key、周期预算与策略，
 * 用量与账单可按项目查看、导出。不做多登录身份（完整组织、角色、SSO 留到第 4 期）。
 * 接口：GET/POST /api/console/buy/projects、GET/PATCH /{id}、POST /{id}/archive|unarchive、POST /{id}/keys、PUT /api/console/buy/keys/{id}/project。
 * 规则：项目策略与 Key / 账号级设置同时生效，取最严；预算按北京时间周期，已用 = 记在项目名下的已入账费用（请求当时 Key 所属的项目）。
 * 归档前要先把启用中的 Key 移到其他项目或停用（后端 409）。
 */
import { computed, onMounted, reactive, ref } from 'vue'
import { useRouter } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import {
  addProjectKeys, archiveProject, createProject, getProject, listProjects, setKeyProject, unarchiveProject, updateProject,
  type Project, type ProjectDetail, type ProjectList,
} from '@/api/console/projects'
import { listKeys, type ApiKey } from '@/api/console/keys'
import { formatNumber } from '@/utils/format'
import { PERIOD_OPTIONS, periodLabel, periodSuffix, resetText, thresholdOptions as mkThresholdOptions } from '@/utils/keyBudget'
import {
  NAME_MAX, NOTE_MAX, archiveBlocker, blankProjectForm, budgetProgress, formFromProject, policyText, projectPatch, projectPayload, usageLink, validateProject,
  type ProjectForm,
} from '@/utils/projects'
import { errMsg, loadModelOptions, type ModelOption } from './Usage/util'

const router = useRouter()

/* ---------------- 列表 ---------------- */

const data = ref<ProjectList | null>(null)
const loading = ref(false)
const loadError = ref('')
const showArchived = ref(false)
const keys = ref<ApiKey[]>([])

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    // 项目与 Key 分开容错，Key 列表失败不挡住项目列表；项目列表失败时不显示「还没有项目」的空状态
    const [pl, kl] = await Promise.allSettled([listProjects(showArchived.value, { silent: true }), listKeys({ page: 1, page_size: 100 }, { silent: true })])
    if (pl.status === 'fulfilled') data.value = pl.value
    else loadError.value = errMsg(pl.reason, '加载失败，请重试')
    if (kl.status === 'fulfilled') keys.value = (kl.value.items ?? []).filter((k) => k.created_via !== 'playground')
    else if (!loadError.value) loadError.value = errMsg(kl.reason, 'API Key 列表加载失败，移动 Key 暂不可用，请重试')
  } finally {
    loading.value = false
  }
}
onMounted(() => {
  load()
  loadModelOptions().then((o) => (modelOptions.value = o))
})

const items = computed(() => data.value?.items ?? [])
const activeCount = computed(() => items.value.filter((p) => !p.archived).length)

function goUsage(id: string | null) {
  router.push(usageLink(id))
}

/* ---------------- 新建 / 编辑 ---------------- */

const formVisible = ref(false)
const editing = ref<Project | null>(null)
const form = reactive<ProjectForm>(blankProjectForm())
const errors = ref<Record<string, string>>({})
const saving = ref(false)
const modelOptions = ref<ModelOption[]>([])
const thresholdOpts = computed(() => mkThresholdOptions(form.thresholds))

function openCreate() {
  editing.value = null
  Object.assign(form, blankProjectForm())
  errors.value = {}
  formVisible.value = true
}
function openEdit(p: Project) {
  editing.value = p
  Object.assign(form, formFromProject(p))
  errors.value = {}
  formVisible.value = true
}
async function save(): Promise<boolean> {
  errors.value = validateProject(form)
  if (Object.keys(errors.value).length) return false
  saving.value = true
  try {
    if (editing.value) {
      // 只提交改动的字段（范围里有模型下架时，不改模型范围也能改名、调预算）
      const patch = projectPatch(form, formFromProject(editing.value))
      if (Object.keys(patch).length) await updateProject(editing.value.id, patch)
      Message.success('已保存')
    } else {
      await createProject(projectPayload(form))
      Message.success('项目已创建')
    }
    load()
    return true
  } catch (e) {
    Message.error(errMsg(e, '保存失败'))
    return false
  } finally {
    saving.value = false
  }
}

/* ---------------- 归档 ---------------- */

function archive(p: Project) {
  const why = archiveBlocker(p)
  if (why) {
    Message.warning(why)
    return
  }
  Modal.confirm({
    title: `归档项目「${p.name}」？`,
    content: '归档后项目不再显示在列表中，且不可移入 Key；历史用量仍可按项目查询，可随时取消归档。',
    okText: '归档',
    onOk: async () => {
      try {
        await archiveProject(p.id)
        Message.success('已归档')
        load()
      } catch (e) {
        Message.error(errMsg(e, '归档失败'))
      }
    },
  })
}
async function unarchive(p: Project) {
  try {
    await unarchiveProject(p.id)
    Message.success('已取消归档')
    load()
  } catch (e) {
    Message.error(errMsg(e, '取消归档失败'))
  }
}

/* ---------------- 管理项目里的 Key ---------------- */

const keysVisible = ref(false)
const detail = ref<ProjectDetail | null>(null)
const detailLoading = ref(false)
const toAdd = ref<string[]>([])
const moving = ref(false)
const projectNames = computed(() => new Map(items.value.map((p) => [p.id, p.name])))
const addable = computed(() =>
  keys.value
    .filter((k) => k.project_id !== detail.value?.id)
    .map((k) => ({ value: k.id, label: `${k.name}（${k.key_masked}）${k.project_id ? ` · 现在在「${projectNames.value.get(k.project_id) ?? '其他项目'}」` : ''}` })),
)

async function openKeys(p: Project) {
  keysVisible.value = true
  toAdd.value = []
  await refreshDetail(p.id)
}
async function refreshDetail(id: string) {
  detailLoading.value = true
  try {
    detail.value = await getProject(id, { silent: true })
  } catch (e) {
    Message.error(errMsg(e, '加载项目失败'))
  } finally {
    detailLoading.value = false
  }
}
async function addKeys() {
  if (!detail.value || !toAdd.value.length) return
  moving.value = true
  try {
    const r = await addProjectKeys(detail.value.id, toAdd.value)
    Message.success(`已移入 ${r.moved} 个 Key`)
    toAdd.value = []
    await Promise.all([refreshDetail(detail.value.id), load()])
  } catch (e) {
    Message.error(errMsg(e, '移入失败'))
  } finally {
    moving.value = false
  }
}
async function removeKey(keyId: string) {
  if (!detail.value) return
  try {
    await setKeyProject(keyId, null)
    Message.success('已移出')
    await Promise.all([refreshDetail(detail.value.id), load()])
  } catch (e) {
    Message.error(errMsg(e, '移出失败'))
  }
}

function budgetText(p: Project): string {
  const b = p.budget
  if (b.period === 'none' || b.limit_micros == null) return '不设预算'
  return `${periodLabel(b.period)}预算`
}
</script>

<template>
  <div class="st-page">
    <PageHeader description="按团队或业务分组管理 API Key，设置项目预算与访问策略。">
      <template #extra>
        <a-checkbox v-model="showArchived" @change="load">显示已归档</a-checkbox>
        <a-button type="primary" :disabled="!!data && activeCount >= data.limit" @click="openCreate">新建项目</a-button>
      </template>
    </PageHeader>

    <a-alert v-if="loadError" type="error" class="pj__gap">
      {{ loadError }}
      <template #action><a-button size="mini" @click="load">重试</a-button></template>
    </a-alert>

    <div class="st-card">
      <!-- 列宽合计 990：1280 宽时「近 7 天」不再被横向滚动藏住，Key 数不折行 -->
      <a-table :data="items" :loading="loading" row-key="id" :pagination="false" :bordered="false" :scroll="{ x: 990 }">
        <template #empty>
          <div v-if="loadError || !data" class="pj__muted">{{ loadError ? '项目列表加载失败' : '' }}</div>
          <EmptyState v-else compact title="暂无项目">
            <a-button type="primary" size="small" @click="openCreate">新建项目</a-button>
          </EmptyState>
        </template>
        <template #columns>
          <a-table-column title="项目" :width="160">
            <template #cell="{ record }">
              <div class="pj__name">
                {{ record.name }}
                <a-tag v-if="record.archived" size="small" class="st-tag st-tag--gray">已归档</a-tag>
              </div>
              <div v-if="record.note" class="pj__muted pj__note">{{ record.note }}</div>
            </template>
          </a-table-column>
          <a-table-column title="预算（本周期）" :width="210">
            <template #cell="{ record }">
              <template v-if="budgetProgress(record.budget)">
                <div class="pj__budget">
                  <Money :value="record.budget.used_micros" /> / <Money :value="record.budget.limit_micros ?? 0" />
                  <span class="pj__muted">{{ budgetText(record) }}</span>
                </div>
                <a-progress
                  :percent="budgetProgress(record.budget)!.percent / 100"
                  :status="budgetProgress(record.budget)!.status === 'danger' ? 'danger' : budgetProgress(record.budget)!.status === 'warning' ? 'warning' : 'normal'"
                  :show-text="false"
                  size="small"
                />
                <div v-if="record.budget.reset_at" class="pj__muted">{{ resetText(record.budget.reset_at) }}<template v-if="budgetProgress(record.budget)!.status === 'danger'"> · 已用满，项目下的请求会被拒绝</template></div>
              </template>
              <span v-else class="pj__muted">不设预算</span>
            </template>
          </a-table-column>
          <a-table-column title="策略" :width="150">
            <template #cell="{ record }"><span :class="{ pj__muted: policyText(record) === '不限' }">{{ policyText(record) }}</span></template>
          </a-table-column>
          <a-table-column title="Key" :width="110" align="right">
            <template #cell="{ record }"><span class="st-num">{{ record.key_count }}</span><span class="pj__muted">（启用 {{ record.enabled_key_count }}）</span></template>
          </a-table-column>
          <a-table-column title="近 7 天" :width="140" align="right">
            <template #cell="{ record }">
              <div><Money :value="record.usage_7d.cost_micros" /></div>
              <div class="pj__muted">{{ formatNumber(record.usage_7d.requests) }} 次请求</div>
            </template>
          </a-table-column>
          <a-table-column title="操作" :width="220" fixed="right">
            <template #cell="{ record }">
              <a-space size="mini" wrap>
                <a-button type="text" size="small" @click="goUsage(record.id)">查看用量</a-button>
                <template v-if="!record.archived">
                  <a-button type="text" size="small" @click="openKeys(record)">管理 Key</a-button>
                  <a-button type="text" size="small" @click="openEdit(record)">编辑</a-button>
                  <a-button type="text" size="small" status="warning" @click="archive(record)">归档</a-button>
                </template>
                <a-button v-else type="text" size="small" @click="unarchive(record)">取消归档</a-button>
              </a-space>
            </template>
          </a-table-column>
        </template>
      </a-table>
      <div v-if="data" class="pj__unassigned">
        未分组：{{ data.unassigned.key_count }} 个 Key，近 7 天 <Money :value="data.unassigned.usage_7d.cost_micros" />（{{ formatNumber(data.unassigned.usage_7d.requests) }} 次请求）
        <a-button type="text" size="mini" @click="goUsage(null)">查看用量</a-button>
        <span class="pj__muted">· 每个账户最多 {{ data.limit }} 个项目</span>
      </div>
    </div>

    <!-- 新建 / 编辑 -->
    <a-modal v-model:visible="formVisible" :title="editing ? '编辑项目' : '新建项目'" :width="560" :ok-loading="saving" :on-before-ok="save" unmount-on-close>
      <a-form :model="form" layout="vertical">
        <a-form-item label="项目名称" required :validate-status="errors.name ? 'error' : undefined" :help="errors.name">
          <a-input v-model="form.name" :max-length="NAME_MAX" show-word-limit placeholder="如：研发、客服机器人、市场部" />
        </a-form-item>
        <a-form-item label="备注" :validate-status="errors.note ? 'error' : undefined" :help="errors.note">
          <a-input v-model="form.note" :max-length="NOTE_MAX" placeholder="选填" />
        </a-form-item>
        <a-form-item label="周期预算" :validate-status="errors.limit ? 'error' : undefined" :help="errors.limit"
          extra="按自然日 / 周（周一起）/ 月重置（北京时间）。达到预算后项目内所有 Key 暂停调用，下一周期自动恢复。">
          <a-space>
            <a-select v-model="form.period" :options="PERIOD_OPTIONS" style="width: 110px" />
            <a-input v-if="form.period !== 'none'" v-model="form.limitYuan" placeholder="预算金额" style="width: 180px">
              <template #suffix>{{ periodSuffix(form.period) }}</template>
            </a-input>
          </a-space>
        </a-form-item>
        <a-form-item v-if="form.period !== 'none'" label="预警阈值" :validate-status="errors.thresholds ? 'error' : undefined" :help="errors.thresholds"
          extra="达到阈值时发送站内信、邮件和 Webhook 通知，同一阈值每个周期仅提醒一次。">
          <a-select v-model="form.thresholds" :options="thresholdOpts" multiple placeholder="不预警" style="width: 300px" />
        </a-form-item>
        <a-form-item label="路由策略" extra="与账户及 Key 的设置同时生效，取最严格的限制；无符合条件的挂牌时请求将返回错误。">
          <a-space direction="vertical">
            <a-checkbox v-model="form.officialOnly">只用官方直连挂牌</a-checkbox>
            <a-checkbox v-model="form.selfOnly">只用自营挂牌</a-checkbox>
          </a-space>
        </a-form-item>
        <a-form-item label="允许的模型" extra="留空表示不限，与 Key 的可用模型取交集。">
          <a-select v-model="form.models" :options="modelOptions" multiple allow-search allow-clear placeholder="不限" :max-tag-count="6" />
        </a-form-item>
      </a-form>
    </a-modal>

    <!-- 管理项目里的 Key -->
    <a-drawer v-model:visible="keysVisible" :width="560" :title="detail ? `项目「${detail.name}」的 Key` : '项目的 Key'" :footer="false" unmount-on-close>
      <a-spin :loading="detailLoading" style="width: 100%">
        <div class="pj__add">
          <a-select v-model="toAdd" :options="addable" multiple allow-search placeholder="选择要移进来的 Key（会从原项目移出）" style="flex: 1" />
          <a-button type="primary" :loading="moving" :disabled="!toAdd.length" @click="addKeys">移入</a-button>
        </div>
        <div class="pj__muted pj__gap">每个 Key 只能属于一个项目，移动后不影响历史用量归属。</div>
        <a-table v-if="detail" :data="detail.keys" row-key="id" :pagination="false" size="small" :bordered="false">
          <template #empty><div class="pj__muted">项目内暂无 Key</div></template>
          <template #columns>
            <a-table-column title="名称"><template #cell="{ record }">{{ record.name }}</template></a-table-column>
            <a-table-column title="Key" :width="170"><template #cell="{ record }"><span class="st-num">{{ record.key_masked }}</span></template></a-table-column>
            <a-table-column title="状态" :width="70">
              <template #cell="{ record }">
                <a-tag size="small" :class="['st-tag', record.status === 'enabled' ? 'st-tag--green' : 'st-tag--gray']">{{ record.status === 'enabled' ? '启用' : '停用' }}</a-tag>
              </template>
            </a-table-column>
            <a-table-column title="" :width="70"><template #cell="{ record }"><a-button type="text" size="mini" @click="removeKey(record.id)">移出</a-button></template></a-table-column>
          </template>
        </a-table>
      </a-spin>
    </a-drawer>
  </div>
</template>

<style scoped>
.pj__gap { margin-bottom: 12px; }
.pj__name { font-weight: 600; display: flex; align-items: center; gap: 6px; }
.pj__note { max-width: 180px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.pj__muted { color: var(--st-text-3); font-size: 12px; }
.pj__budget { display: flex; align-items: baseline; gap: 4px; flex-wrap: wrap; font-size: 13px; }
.pj__unassigned { margin-top: 12px; font-size: 13px; color: var(--st-text-2); display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.pj__add { display: flex; gap: 8px; margin-bottom: 8px; }
</style>
