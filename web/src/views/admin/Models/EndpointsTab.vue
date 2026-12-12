<script setup lang="ts">
/**
 * 「官方端点」页签：卖家接口地址的主机名与官方端点一致时，挂牌标注「官方直连」；不影响上架。
 * 运营发起新增 / 修改 / 启停（写入待复核），超管复核；复核人不能是发起人（双人复核）。
 * 单管理员模式下发起即生效，不再有复核这一步。
 * 新增待复核期间不参与官方直连判定。
 */
import LabelTag from '../admin2/LabelTag.vue'
import { computed, onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import { createEndpoint, listEndpoints, listModels, patchEndpoint, reviewEndpoint, type EndpointInput, type OfficialEndpoint } from '@/api/admin/models'
import { useAdminSessionStore } from '@/stores/admin-session'
import { fourEyesText, type LabelMap } from '../admin2/helpers'
import EmptyState from '@/components/EmptyState.vue'
import { formatTime } from '@/utils/format'
import ReasonModal from '@/components/ReasonModal.vue'
import { useAutoQuery } from '@/composables/auto-query'

const admin = useAdminSessionStore()
const isSuper = computed(() => admin.role === 'super')

const filter = reactive({ q: '', status: '' as '' | 'pending_review' | 'enabled' | 'disabled', pending: false })
const page = reactive({ current: 1, pageSize: 20, total: 0 })
const rows = ref<OfficialEndpoint[]>([])
const loading = ref(false)
const error = ref('')
const modelOptions = ref<string[]>([])

async function load() {
  loading.value = true
  error.value = ''
  try {
    const r = await listEndpoints({ q: filter.q.trim() || undefined, status: filter.status || undefined, pending: filter.pending || undefined, page: page.current, page_size: page.pageSize }, { silent: true })
    rows.value = r.items ?? []
    page.total = r.total
  } catch (e) {
    rows.value = []
    error.value = (e as { display?: string }).display ?? '加载失败'
  } finally {
    loading.value = false
  }
}
onMounted(async () => {
  load()
  try {
    modelOptions.value = (await listModels({ page_size: 100 }, { silent: true })).items.map((m) => m.model_code)
  } catch {
    modelOptions.value = []
  }
})

const STATUS: LabelMap = {
  pending_review: { label: '待复核', color: 'orange' },
  enabled: { label: '启用', color: 'green' },
  disabled: { label: '停用', color: 'gray' },
}
const FIELD_LABEL: Record<string, string> = { vendor: '厂商', host: '主机名', protocol: '协议', api_base: '接口地址', provider_prefix: '接入类型', model_codes: '适用模型', status: '状态' }

/* ---------------- 新增 / 编辑 ---------------- */
const formVisible = ref(false)
const editing = ref<OfficialEndpoint | null>(null)
const form = reactive({ vendor: '', host: '', protocol: 'openai' as 'openai' | 'anthropic', api_base: '', provider_prefix: '', model_codes: [] as string[], reason: '' })
const formErr = reactive<Record<string, string>>({})
const saving = ref(false)
function openForm(e?: OfficialEndpoint) {
  editing.value = e ?? null
  Object.assign(form, {
    vendor: e?.vendor ?? '', host: e?.host ?? '', protocol: e?.protocol ?? 'openai', api_base: e?.api_base ?? '',
    provider_prefix: e?.provider_prefix ?? '', model_codes: [...(e?.model_codes ?? [])], reason: '',
  })
  for (const k of Object.keys(formErr)) delete formErr[k]
  formVisible.value = true
}
async function onSave() {
  for (const k of Object.keys(formErr)) delete formErr[k]
  if (!form.vendor.trim()) formErr.vendor = '厂商必填'
  const host = form.host.trim().toLowerCase()
  if (!/^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$/.test(host)) formErr.host = '请填写主机名，如 api.anthropic.com（不含协议与路径）'
  if (!/^https:\/\/[^\s]+$/.test(form.api_base.trim())) formErr.api_base = '请填写以 https:// 开头的完整地址'
  if (Object.keys(formErr).length) return false
  const body: EndpointInput = {
    vendor: form.vendor.trim(), host, protocol: form.protocol, api_base: form.api_base.trim(),
    provider_prefix: form.provider_prefix.trim() || (form.protocol === 'anthropic' ? 'anthropic' : 'openai'), model_codes: form.model_codes,
  }
  if (form.reason.trim()) body.reason = form.reason.trim()
  saving.value = true
  try {
    const ep = editing.value ? await patchEndpoint(editing.value.id, body) : await createEndpoint(body)
    formVisible.value = false
    load()
    afterSubmit(ep, [
      { label: '操作', value: editing.value ? '修改' : '新增' },
      { label: '厂商', value: body.vendor ?? '' },
      { label: '主机名', value: body.host ?? '' },
      { label: '接口地址', value: body.api_base ?? '' },
      { label: '协议', value: body.protocol === 'anthropic' ? 'Anthropic' : 'OpenAI 兼容' },
      { label: '适用模型', value: (body.model_codes ?? []).join('、') || '全部' },
      { label: '变更原因', value: body.reason ?? '' },
    ])
  } catch {
    /* 已提示 */
  } finally {
    saving.value = false
  }
  return false
}

/* ---------------- 启停 ---------------- */
const toggleVisible = ref(false)
const toggling = ref<OfficialEndpoint | null>(null)
async function doToggle(reason: string) {
  const e = toggling.value
  if (!e) return
  const ep = await patchEndpoint(e.id, { status: e.status === 'enabled' ? 'disabled' : 'enabled', reason })
  load()
  afterSubmit(ep, [
    { label: '操作', value: e.status === 'enabled' ? '停用' : '启用' },
    { label: '厂商', value: e.vendor },
    { label: '主机名', value: e.host },
    { label: '原因', value: reason },
  ])
}

/** 单管理员模式下发起即生效（返回时已没有待复核内容）；多人模式提示等待复核 */
function afterSubmit(ep: OfficialEndpoint, _points?: { label: string; value: string }[]) {
  Message.success(ep.pending ? fourEyesText('已提交，待超管复核后生效', '已提交，待复核') : '已生效')
}

/* ---------------- 超管复核 ---------------- */
const reviewVisible = ref(false)
const reviewing = ref<OfficialEndpoint | null>(null)
const reviewDecision = ref<'approve' | 'reject'>('approve')
function openReview(e: OfficialEndpoint, d: 'approve' | 'reject') {
  reviewing.value = e
  reviewDecision.value = d
  reviewVisible.value = true
}
async function doReview(note: string) {
  if (!reviewing.value) return
  await reviewEndpoint(reviewing.value.id, { decision: reviewDecision.value, note: note || undefined })
  Message.success(reviewDecision.value === 'approve' ? '复核通过，已生效' : '已驳回')
  load()
}
function pendingText(e: OfficialEndpoint) {
  const p = e.pending
  if (!p) return ''
  const act = p.action === 'create' ? '新增' : '修改'
  const ch = p.changes?.length ? p.changes.map((c) => FIELD_LABEL[c] ?? c).join('、') : ''
  return `${act}${ch ? `：${ch}` : ''}`
}
/** 人工填写的复核意见与复核人（悬停显示）；导入自动生成的「数据导入 imp_…」不显示，单管理员模式不显示复核人 */
const AUTO_NOTE = /^(数据导入|初始化导入) imp_/
function reviewHint(e: OfficialEndpoint): string {
  const parts: string[] = []
  if (e.review_note && !AUTO_NOTE.test(e.review_note)) parts.push(`复核意见：${e.review_note}`)
  if (e.reviewed_by && !admin.singleAdmin) parts.push(`复核人：${e.reviewed_by_name || e.reviewed_by}`)
  return parts.join('；')
}
defineExpose({ openForm })
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const filterQuery = useAutoQuery({ instant: () => [filter.status, filter.pending], text: () => [filter.q], run: () => { page.current = 1; load() } })
</script>

<template>
  <div>
    <a-alert type="info" class="ep-alert">卖家接口地址的主机名与官方端点一致时，挂牌标注「官方直连」，不影响上架。{{ fourEyesText('新增和修改经复核后生效。', '新增和修改提交后核对确认即生效。') }}</a-alert>
    <div class="ep-filter">
      <a-input v-model="filter.q" allow-clear placeholder="主机名" style="width: 200px" @press-enter="filterQuery.flush()" />
      <a-select v-model="filter.status" allow-clear placeholder="状态" style="width: 110px"><a-option v-for="(v, k) in STATUS" :key="k" :value="k">{{ v.label }}</a-option></a-select>
      <a-checkbox v-model="filter.pending">只看待复核</a-checkbox>
      <span class="ep-ops">
        <a-button @click="() => { Object.assign(filter, { q: '', status: '', pending: false }); page.current = 1; load(); filterQuery.sync() }">重置</a-button>
      </span>
    </div>
    <a-alert v-if="error" type="error" class="ep-alert">{{ error }}<template #action><a-button size="mini" @click="load">重试</a-button></template></a-alert>
    <a-table size="small" :data="rows" :loading="loading" row-key="id" :scroll="{ x: 1340 }"
      :pagination="{ current: page.current, pageSize: page.pageSize, total: page.total, showTotal: true }" @page-change="(p: number) => { page.current = p; load() }">
      <template #empty><EmptyState title="还没有官方端点"><a-button type="primary" @click="openForm()">新增端点</a-button></EmptyState></template>
      <template #columns>
        <a-table-column title="厂商" data-index="vendor" :width="110" />
        <a-table-column title="主机名" :width="190"><template #cell="{ record }"><span class="st-num">{{ record.host }}</span></template></a-table-column>
        <a-table-column title="协议" :width="100"><template #cell="{ record }">{{ record.protocol === 'anthropic' ? 'Anthropic' : 'OpenAI' }}</template></a-table-column>
        <a-table-column title="接口地址" :width="230"><template #cell="{ record }"><span class="st-num ep-ellipsis">{{ record.api_base }}</span></template></a-table-column>
        <a-table-column title="适用模型" :width="220">
          <template #cell="{ record }"><a-tag v-for="m in record.model_codes" :key="m" size="small" class="st-tag st-tag--gray ep-tag">{{ m }}</a-tag><span v-if="!record.model_codes.length" class="ep-sub">—</span></template>
        </a-table-column>
        <a-table-column title="状态" :width="90">
          <template #cell="{ record }"><LabelTag :map="STATUS" :value="record.status" /></template>
        </a-table-column>
        <a-table-column title="待审变更" :width="200">
          <template #cell="{ record }">
            <template v-if="record.pending">
              <div class="ep-pending">{{ pendingText(record) }}</div>
              <div class="ep-sub">{{ record.pending.requested_by_name || record.pending.requested_by }} · {{ formatTime(record.pending.requested_at, 'MM-DD HH:mm') }}</div>
            </template>
            <a-tooltip v-else :content="reviewHint(record)" :disabled="!reviewHint(record)"><span class="ep-sub">—</span></a-tooltip>
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="200" fixed="right">
          <template #cell="{ record }">
            <a-space :size="2">
              <template v-if="record.pending && isSuper">
                <a-tooltip :content="admin.blockedBySelf(record.pending.requested_by) ? '不能复核自己发起的单据' : ''" :disabled="!admin.blockedBySelf(record.pending.requested_by)">
                  <a-button type="text" size="small" :disabled="admin.blockedBySelf(record.pending.requested_by)" @click="openReview(record, 'approve')">复核通过</a-button>
                </a-tooltip>
                <a-button type="text" size="small" status="danger" :disabled="admin.blockedBySelf(record.pending.requested_by)" @click="openReview(record, 'reject')">驳回</a-button>
              </template>
              <template v-if="!record.pending">
                <a-button type="text" size="small" @click="openForm(record)">编辑</a-button>
                <a-button v-if="record.status !== 'pending_review'" type="text" size="small" :status="record.status === 'enabled' ? 'danger' : 'normal'"
                  @click="() => { toggling = record; toggleVisible = true }">{{ record.status === 'enabled' ? '停用' : '启用' }}</a-button>
              </template>
              <span v-if="record.pending && !isSuper" class="ep-sub">{{ fourEyesText('待超管复核', '待复核') }}</span>
            </a-space>
          </template>
        </a-table-column>
      </template>
    </a-table>

    <a-modal :mask-closable="false" v-model:visible="formVisible" :title="editing ? `修改端点　${editing.host}` : '新增官方端点'" :width="560" :ok-loading="saving" :ok-text="fourEyesText('提交复核', '提交')" unmount-on-close @before-ok="onSave">
      <a-form :model="form" layout="vertical">
        <a-row :gutter="12">
          <a-col :span="12"><a-form-item label="厂商" required :validate-status="formErr.vendor ? 'error' : undefined" :help="formErr.vendor"><a-input v-model="form.vendor" placeholder="如 Anthropic" /></a-form-item></a-col>
          <a-col :span="12">
            <a-form-item label="协议" required>
              <a-radio-group v-model="form.protocol" type="button"><a-radio value="openai">OpenAI 格式</a-radio><a-radio value="anthropic">Anthropic 格式</a-radio></a-radio-group>
            </a-form-item>
          </a-col>
          <a-col :span="24"><a-form-item label="主机名" required :validate-status="formErr.host ? 'error' : undefined" :help="formErr.host"><a-input v-model="form.host" placeholder="api.anthropic.com" /></a-form-item></a-col>
          <a-col :span="24"><a-form-item label="接口地址" required :validate-status="formErr.api_base ? 'error' : undefined" :help="formErr.api_base || '上架时带出的推荐地址'"><a-input v-model="form.api_base" placeholder="https://api.anthropic.com" /></a-form-item></a-col>
          <a-col :span="24"><a-form-item label="适用模型"><a-select v-model="form.model_codes" multiple allow-search :options="modelOptions" placeholder="选择统一模型名" /></a-form-item></a-col>
          <a-col :span="24"><a-form-item label="变更原因" help="选填"><a-input v-model="form.reason" :max-length="200" /></a-form-item></a-col>
        </a-row>
        <a-collapse :bordered="false" class="ep-adv">
          <a-collapse-item key="adv" header="高级">
            <a-form-item label="接入类型" help="通常与协议一致，无需修改"><a-input v-model="form.provider_prefix" :placeholder="form.protocol" /></a-form-item>
          </a-collapse-item>
        </a-collapse>
      </a-form>
    </a-modal>

    <ReasonModal :min-length="2" audit v-model:visible="toggleVisible" :title="toggling?.status === 'enabled' ? `停用端点　${toggling?.host}` : `启用端点　${toggling?.host ?? ''}`"
      :tip="toggling?.status === 'enabled' ? '停用后该主机名的新上架挂牌不再标注「官方直连」。' + fourEyesText('需超管复核后生效。', '提交后核对确认即生效。') : fourEyesText('启用需超管复核后生效。', '提交后核对确认即生效。')"
      label="变更原因" :ok-text="fourEyesText('提交复核', '提交')" :danger="toggling?.status === 'enabled'" :action="doToggle" />
    <ReasonModal :min-length="2" audit v-model:visible="reviewVisible" :title="reviewDecision === 'approve' ? `复核通过　${reviewing?.host ?? ''}` : `驳回　${reviewing?.host ?? ''}`"
      :tip="reviewing ? `变更：${pendingText(reviewing)}` : ''" :label="reviewDecision === 'approve' ? '复核意见' : '驳回原因'"
      :required="reviewDecision === 'reject'" :ok-text="reviewDecision === 'approve' ? '通过' : '驳回'" :danger="reviewDecision === 'reject'" :action="doReview" />
  </div>
</template>

<style scoped>
.ep-alert { margin-bottom: 12px; }
.ep-filter { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; margin-bottom: 12px; }
.ep-ops { margin-left: auto; display: inline-flex; gap: 8px; }
.ep-sub { font-size: 12px; color: var(--st-text-3); }
.ep-pending { color: var(--st-warning); font-size: 13px; }
.ep-tag { margin: 0 4px 4px 0; }
.ep-adv { margin-top: -4px; }
.ep-adv :deep(.arco-collapse-item-content) { padding-left: 0; padding-right: 0; }
.ep-ellipsis { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; display: block; }
</style>
