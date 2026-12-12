<script setup lang="ts">
/**
 * 状态页事故公告（运营、超管）：发布、修改、追加进展、标记恢复、下线。
 * 前台：/status 显示进行中与近 14 天恢复的公告；有进行中的公告时模型列表顶部显示横幅。
 * 每个写操作后端同事务写审计（status_incident.*）。下线后前台不再显示，这里仍保留。
 * 作为「公告与协议」页（/admin/content?tab=incidents）的页签嵌入（embedded：不显示页头，按钮放在工具栏）。
 */
import { computed, onMounted, reactive, ref } from 'vue'

defineProps<{ embedded?: boolean }>()
import { Message, Modal } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import type { Incident, IncidentImpact } from '@/api/market'
import { listModels } from '@/api/admin/models'
import { addIncidentUpdate, createIncident, hideIncident, listIncidents, resolveIncident, updateIncident } from '@/api/admin/status-incidents'
import { formatTime } from '@/utils/format'
import { IMPACT_COLOR, IMPACT_OPTIONS, IMPACT_TEXT } from '@/utils/status-page'

const items = ref<Incident[]>([])
const loading = ref(false)
const modelOptions = ref<{ value: string; label: string }[]>([])

async function load() {
  loading.value = true
  try {
    items.value = (await listIncidents()).items
  } catch {
    /* 已弹出错误提示 */
  } finally {
    loading.value = false
  }
}
// 后台模型列表每页最多 100 条，逐页取完；取不到时提示（否则只能发全站公告却不知道为什么）
async function loadModelOptions() {
  const out: { value: string; label: string }[] = []
  try {
    for (let page = 1; page <= 50; page++) {
      const r = await listModels({ page, page_size: 100 }, { silent: true })
      out.push(...r.items.map((m) => ({ value: m.model_code, label: `${m.model_code} · ${m.vendor}` })))
      if (r.items.length < 100 || out.length >= r.total) break
    }
    modelOptions.value = out
  } catch {
    modelOptions.value = out
    Message.warning('模型列表加载失败，请刷新重试')
  }
}
onMounted(() => {
  load()
  void loadModelOptions()
})

const stateText = (x: Incident) => (x.hidden ? '已下线' : x.active ? '进行中' : '已恢复')
const stateColor = (x: Incident) => (x.hidden ? 'gray' : x.active ? 'red' : 'green')

/* ---- 发布 / 修改 ---- */
const editOpen = ref(false)
const editing = ref<Incident | null>(null)
const form = reactive<{ title: string; impact: IncidentImpact; models: string[]; body: string; started_at: string }>({
  title: '',
  impact: 'minor',
  models: [],
  body: '',
  started_at: '',
})
const saving = ref(false)
function openCreate() {
  editing.value = null
  Object.assign(form, { title: '', impact: 'minor', models: [], body: '', started_at: '' })
  editOpen.value = true
}
function openEdit(x: Incident) {
  editing.value = x
  Object.assign(form, { title: x.title, impact: x.impact, models: [...x.models], body: x.body, started_at: x.started_at })
  editOpen.value = true
}
async function save() {
  if (!form.title.trim()) {
    Message.warning('请填写标题')
    return false
  }
  saving.value = true
  try {
    const body = {
      title: form.title.trim(),
      impact: form.impact,
      models: form.models,
      body: form.body.trim(),
      started_at: form.started_at ? new Date(form.started_at).toISOString() : undefined,
    }
    if (editing.value) await updateIncident(editing.value.id, body)
    else await createIncident(body)
    Message.success(editing.value ? '已修改' : '已发布')
    load()
    return true
  } catch {
    return false
  } finally {
    saving.value = false
  }
}

/* ---- 进展 / 恢复 ---- */
const upOpen = ref(false)
const upTarget = ref<Incident | null>(null)
const upForm = reactive({ body: '', resolve: false })
/** 从「标记恢复」进来（不显示「同时标记恢复」勾选） */
const resolveMode = ref(false)
function openUpdate(x: Incident, resolve = false) {
  upTarget.value = x
  resolveMode.value = resolve
  Object.assign(upForm, { body: resolve ? '已恢复。' : '', resolve })
  upOpen.value = true
}
async function saveUpdate() {
  const x = upTarget.value
  if (!x) return false
  if (!upForm.body.trim()) {
    Message.warning('请填写进展')
    return false
  }
  try {
    if (resolveMode.value) await resolveIncident(x.id, upForm.body.trim())
    else if (upForm.resolve) await addIncidentUpdate(x.id, upForm.body.trim(), true)
    else await addIncidentUpdate(x.id, upForm.body.trim())
    Message.success(upForm.resolve ? '已标记恢复' : '已追加进展')
    load()
    return true
  } catch {
    return false
  }
}

function onHide(x: Incident) {
  Modal.confirm({
    title: '下线这条公告？',
    content: '下线后状态页与横幅不再显示，记录保留。事故已恢复请使用「标记恢复」。',
    okText: '下线',
    onOk: async () => {
      try {
        await hideIncident(x.id)
        Message.success('已下线')
        load()
      } catch {
        /* 已提示 */
      }
    },
  })
}
const scope = (x: Incident) => (x.models.length ? x.models.join('、') : '全站')
const modalTitle = computed(() => (editing.value ? '修改公告' : '发布事故公告'))
</script>

<template>
  <div class="st-page">
    <PageHeader v-if="!embedded" title="状态公告" description="在服务状态页发布事故公告：开始、影响、进展与恢复。进行中的公告会在模型列表顶部显示横幅。">
      <template #extra>
        <a-button @click="$router.push('/status')">查看状态页</a-button>
        <a-button type="primary" @click="openCreate">发布公告</a-button>
      </template>
    </PageHeader>
    <div v-else class="si-bar">
      <span class="si-bar__desc">在服务状态页发布事故公告：开始、影响、进展与恢复。进行中的公告会在模型列表顶部显示横幅。</span>
      <a-space>
        <a-button @click="$router.push('/status')">查看状态页</a-button>
        <a-button type="primary" @click="openCreate">发布公告</a-button>
      </a-space>
    </div>

    <div class="st-card">
      <a-table size="small" :data="items" :loading="loading" row-key="id" :pagination="false" :scroll="{ x: 1000 }">
        <template #empty><EmptyState compact title="还没有公告" /></template>
        <template #columns>
          <a-table-column title="状态" :width="90">
            <template #cell="{ record }">
              <a-tag size="small" :class="`st-tag st-tag--${stateColor(record)}`">{{ stateText(record) }}</a-tag>
            </template>
          </a-table-column>
          <a-table-column title="标题" :width="260">
            <template #cell="{ record }">
              <div class="si__title">{{ record.title }}</div>
              <div v-if="record.updates.length" class="si__sub">最新进展：{{ record.updates[0].body }}</div>
            </template>
          </a-table-column>
          <a-table-column title="影响" :width="140">
            <template #cell="{ record }">
              <a-tag size="small" :class="`st-tag st-tag--${IMPACT_COLOR[record.impact as IncidentImpact]}`">{{ IMPACT_TEXT[record.impact as IncidentImpact] }}</a-tag>
            </template>
          </a-table-column>
          <a-table-column title="模型" :width="180">
            <template #cell="{ record }">{{ scope(record) }}</template>
          </a-table-column>
          <a-table-column title="开始 / 恢复" :width="180">
            <template #cell="{ record }">
              <div>{{ formatTime(record.started_at, 'MM-DD HH:mm') }}</div>
              <div class="si__sub">{{ record.resolved_at ? formatTime(record.resolved_at, 'MM-DD HH:mm') : '—' }}</div>
            </template>
          </a-table-column>
          <a-table-column title="操作" :width="240" fixed="right">
            <template #cell="{ record }">
              <a-space v-if="!record.hidden" :size="4">
                <a-button size="mini" @click="openEdit(record)">修改</a-button>
                <a-button v-if="record.active" size="mini" @click="openUpdate(record)">追加进展</a-button>
                <a-button v-if="record.active" size="mini" type="primary" @click="openUpdate(record, true)">标记恢复</a-button>
                <a-button size="mini" status="danger" @click="onHide(record)">下线</a-button>
              </a-space>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </div>

    <a-modal :mask-closable="false" v-model:visible="editOpen" :title="modalTitle" :ok-loading="saving" :on-before-ok="save" unmount-on-close>
      <a-form :model="form" layout="vertical">
        <a-form-item label="标题" required>
          <a-input v-model="form.title" :max-length="100" show-word-limit placeholder="如：gpt-4o 部分请求超时" />
        </a-form-item>
        <a-form-item label="影响程度" required>
          <a-radio-group v-model="form.impact" :options="IMPACT_OPTIONS" type="button" />
        </a-form-item>
        <a-form-item label="受影响模型" extra="不选 = 影响全站">
          <a-select v-model="form.models" :options="modelOptions" multiple allow-search allow-clear :max-tag-count="4" placeholder="全站" />
        </a-form-item>
        <a-form-item label="开始时间" extra="不填为现在；不能早于 30 天前">
          <a-date-picker v-model="form.started_at" show-time style="width: 100%" value-format="YYYY-MM-DDTHH:mm:ssZ" />
        </a-form-item>
        <a-form-item label="说明">
          <a-textarea v-model="form.body" :max-length="2000" show-word-limit :auto-size="{ minRows: 3 }" placeholder="对买家说明现象、影响与处理情况" />
        </a-form-item>
      </a-form>
    </a-modal>

    <a-modal :mask-closable="false" v-model:visible="upOpen" :title="resolveMode ? '标记恢复' : '追加进展'" :on-before-ok="saveUpdate" unmount-on-close>
      <a-form :model="upForm" layout="vertical">
        <a-form-item :label="resolveMode ? '恢复说明' : '进展'" required>
          <a-textarea v-model="upForm.body" :max-length="1000" show-word-limit :auto-size="{ minRows: 3 }" />
        </a-form-item>
        <a-checkbox v-if="!resolveMode" v-model="upForm.resolve">同时标记恢复（恢复时间取现在）</a-checkbox>
      </a-form>
    </a-modal>
  </div>
</template>

<style scoped>
.si-bar { display: flex; align-items: center; justify-content: space-between; gap: 12px; flex-wrap: wrap; }
.si-bar__desc { font-size: 13px; color: var(--st-text-2); }
.si__title { font-weight: 600; color: var(--st-text-1); }
.si__sub { font-size: 12px; color: var(--st-text-3); }
</style>
