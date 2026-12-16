<script setup lang="ts">
/**
 * 「模型目录」页签：境内外模型同表维护。官方参考价旁记录来源、汇率（境外）和采集日期；平台指导价只读。
 * 未登记验真基线的对话模型也可上架：第一个挂牌的上架验真采集基线、转人工审核，通过后启用；向量、重排仍须先登记。
 * 有在售挂牌时不能停用（后端 409）。
 * 上下文 / 输出上限、能力、计量方式、备案号不再单列，悬停模型名查看；每行只留「编辑」和「更多」
 * （验真基线、接入进度、停用 / 启用），不可上架的模型另外显示醒目的「接入进度」（Models/catalog-row.ts）。
 * 「官方端点」不再单独占页签：筛选栏右侧的文字链接「官方端点（N）」打开（Models.vue ?tab=endpoints 照常可用）。
 */
import { onMounted, reactive, ref } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import { listBaselines, listEndpoints, listModels, patchModel, refitBaseline, type Baseline, type CatalogModel, type CounterFit } from '@/api/admin/models'
import EmptyState from '@/components/EmptyState.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import { formatNumber, formatTime } from '@/utils/format'
import { kindLabel, kindTagColor } from '@/utils/model-kind'
import ModelForm from './ModelForm.vue'
import OnboardingDrawer from './OnboardingDrawer.vue'
import SupplyDrawer from './SupplyDrawer.vue'
import RegisterBaselineModal from './RegisterBaselineModal.vue'
import FamilyBaselineModal from './FamilyBaselineModal.vue'
import { detailLines, needsOnboarding } from './catalog-row'
import { useAutoQuery } from '@/composables/auto-query'

const filter = reactive({ q: '', origin: '' as '' | 'domestic' | 'overseas', status: '' as '' | 'enabled' | 'disabled' })
const page = reactive({ current: 1, pageSize: 20, total: 0 })
const rows = ref<CatalogModel[]>([])
const loading = ref(false)
const error = ref('')

async function load() {
  loading.value = true
  error.value = ''
  try {
    const r = await listModels({ q: filter.q.trim() || undefined, origin: filter.origin || undefined, status: filter.status || undefined, page: page.current, page_size: page.pageSize }, { silent: true })
    rows.value = r.items ?? []
    page.total = r.total
  } catch (e) {
    rows.value = []
    error.value = (e as { display?: string }).display ?? '加载失败'
  } finally {
    loading.value = false
  }
}
/** 官方端点条数（筛选栏右侧文字链接）；读不到时只显示「官方端点」 */
const endpointTotal = ref<number | null>(null)
const supplyOpen = ref(false)
async function loadEndpointTotal() {
  try {
    endpointTotal.value = (await listEndpoints({ page_size: 1 }, { silent: true })).total
  } catch {
    endpointTotal.value = null
  }
}
onMounted(() => {
  load()
  loadEndpointTotal()
})
function onMore(v: unknown, m: CatalogModel) {
  if (v === 'baseline') openBaselines(m)
  else if (v === 'onboarding') openOnboarding(m.model_code)
  else if (v === 'status') toggleStatus(m)
}
function onSearch() {
  page.current = 1
  load()
}
function onReset() {
  Object.assign(filter, { q: '', origin: '', status: '' })
  onSearch()
  filterQuery.sync()
}

const formVisible = ref(false)
const editing = ref<CatalogModel | null>(null)
const presetCode = ref('')
/** code：从「待收录模型」加入目录时预填的模型名 */
function openCreate(code = '') {
  editing.value = null
  presetCode.value = code
  formVisible.value = true
}
/* 接入进度（步骤清单）：新建模型保存后自动打开 */
const obVisible = ref(false)
const obCode = ref<string | null>(null)
const emit = defineEmits<{ endpoint: [] }>()
function openOnboarding(code: string) {
  obCode.value = code
  obVisible.value = true
}
function onSaved(m: CatalogModel) {
  load()
  if (!editing.value) openOnboarding(m.model_code)
}
async function onObAction(a: 'edit' | 'endpoint' | 'baseline' | 'enable', code: string) {
  if (a === 'endpoint') {
    obVisible.value = false
    supplyOpen.value = false
    emit('endpoint')
    return
  }
  let m = rows.value.find((x) => x.model_code === code)
  if (!m) {
    try {
      m = (await listModels({ q: code, page_size: 5 }, { silent: true })).items?.find((x) => x.model_code === code)
    } catch {
      m = undefined
    }
  }
  if (!m) return
  if (a === 'edit') openEdit(m)
  else if (a === 'baseline') openBaselines(m)
  else toggleStatus(m)
}
function openEdit(m: CatalogModel) {
  editing.value = m
  formVisible.value = true
}

function toggleStatus(m: CatalogModel) {
  const to = m.status === 'enabled' ? 'disabled' : 'enabled'
  Modal.confirm({
    title: to === 'disabled' ? `停用 ${m.model_code}` : `启用 ${m.model_code}`,
    content: to === 'disabled' ? '停用后模型列表不再展示该模型，也不能上架。有在售挂牌时不能停用，需先暂停或下架。' : '启用后，已登记验真基线即可开放上架。',
    okText: to === 'disabled' ? '停用' : '启用',
    okButtonProps: to === 'disabled' ? { status: 'danger' } : undefined,
    onBeforeOk: async () => {
      try {
        await patchModel(m.model_code, { status: to, reason: to === 'disabled' ? '停用模型' : '启用模型' })
        Message.success(to === 'disabled' ? '已停用' : '已启用')
        load()
        return true
      } catch {
        return false
      }
    },
  })
}

/* 验真基线 */
const blVisible = ref(false)
const blModel = ref<CatalogModel | null>(null)
const bl = ref<Baseline[]>([])
const blLoading = ref(false)
async function openBaselines(m: CatalogModel) {
  blModel.value = m
  blVisible.value = true
  blLoading.value = true
  try {
    bl.value = (await listBaselines({ model_code: m.model_code, page_size: 50 })).items
  } catch {
    bl.value = []
  } finally {
    blLoading.value = false
  }
}
async function useBaseline(b: Baseline) {
  if (!blModel.value) return
  try {
    const m = await patchModel(blModel.value.model_code, { baseline_version: b.version, reason: `选用验真基线 ${b.version}` })
    blModel.value = m
    bl.value = bl.value.map((x) => ({ ...x, active: x.version === b.version }))
    Message.success('已设为当前基线')
    load()
  } catch {
    /* 已提示 */
  }
}
/* 登记基线：登记完刷新抽屉与目录 */
const regVisible = ref(false)
/* 沿用同族基线 */
const famVisible = ref(false)
function onBaselineRegistered() {
  if (blModel.value) {
    const m = rows.value.find((x) => x.model_code === blModel.value!.model_code)
    void openBaselines(m ?? blModel.value)
  }
  load()
}
function pct(ppm: number) {
  return `${(ppm / 10_000).toFixed(0)}%`
}

/* 计数校准：弹窗只显示摘要，候选、残差、系数等收进默认收起的「技术明细」 */
const COMP_LABEL: Record<string, string> = {
  base: '固定开销', cjk: '中日韩文字', word: '拉丁字母词', other: '其他文字', digit: '数字', symbol: 'ASCII 符号', usymbol: '其他符号',
}
const FIT_STATUS: Record<CounterFit['status'], { text: string; cls: string; hint: string }> = {
  pending: { text: '校准中', cls: 'st-tag--blue', hint: '正在校准，请稍后刷新查看' },
  ok: { text: '已校准', cls: 'st-tag--green', hint: '平台计数用于核对上游计量' },
  degraded: { text: '仅记录', cls: 'st-tag--orange', hint: '未找到合格的计数方式，平台计数仅作记录' },
  insufficient: { text: '样本不足', cls: 'st-tag--gray', hint: '样本数量不足，平台计数仅作记录' },
  error: { text: '校准失败', cls: 'st-tag--red', hint: '校准失败，可重新校准' },
}
const DROP_REASON: Record<string, string> = {
  out_of_range: '系数超出范围', singular: '无法与其他分项区分', too_few_samples: '样本不足', high_error: '误差过大',
}
function ppmPct(ppm?: number, digits = 1) {
  return ppm === undefined || ppm === null ? '—' : `${(ppm / 10_000).toFixed(digits)}%`
}
/* 真实分词器 */
function tkLabel(b: Baseline) {
  const tk = b.counter?.tokenizer
  if (!tk) return ''
  return tk.name ? tk.name : '字符估算'
}
function compList(xs?: string[]) {
  return (xs ?? []).map((x) => COMP_LABEL[x] ?? x).join('、') || '无'
}
const fitOpen = ref<Baseline | null>(null)
const refitting = ref('')
async function refit(b: Baseline) {
  refitting.value = b.id
  try {
    const nb = await refitBaseline(b.model_code, b.version)
    bl.value = bl.value.map((x) => (x.id === nb.id ? nb : x))
    if (fitOpen.value?.id === nb.id) fitOpen.value = nb
    Message.success('已提交重新校准')
  } catch {
    /* 已提示 */
  } finally {
    refitting.value = ''
  }
}
defineExpose({ openCreate, openOnboarding, load })
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const filterQuery = useAutoQuery({ instant: () => [filter.origin, filter.status], text: () => [filter.q], run: onSearch })
</script>

<template>
  <div>
    <div class="ct-filter">
      <a-input v-model="filter.q" allow-clear placeholder="模型名 / 别名 / 展示名" style="width: 220px" @press-enter="filterQuery.flush()" />
      <a-select v-model="filter.origin" allow-clear placeholder="产地" style="width: 110px"><a-option value="domestic">境内</a-option><a-option value="overseas">境外</a-option></a-select>
      <a-select v-model="filter.status" allow-clear placeholder="状态" style="width: 110px"><a-option value="enabled">启用</a-option><a-option value="disabled">停用</a-option></a-select>
      <span class="ct-ops">
        <a-button @click="onReset">重置</a-button>
        <a-button @click="supplyOpen = true">市场供需</a-button>
        <a-tooltip content="用于识别「官方直连」挂牌，不影响上架" mini>
          <a-link class="ct-endpoints" @click="emit('endpoint')">官方端点{{ endpointTotal === null ? '' : `（${endpointTotal}）` }}</a-link>
        </a-tooltip>
      </span>
    </div>
    <SupplyDrawer v-model:visible="supplyOpen" @onboard="openOnboarding" />
    <a-alert v-if="error" type="error" class="ct-alert">{{ error }}<template #action><a-button size="mini" @click="load">重试</a-button></template></a-alert>
    <a-table size="small" :data="rows" :loading="loading" row-key="model_code" :scroll="{ x: 1380 }"
      :pagination="{ current: page.current, pageSize: page.pageSize, total: page.total, showTotal: true }" @page-change="(p: number) => { page.current = p; load() }">
      <template #empty><EmptyState title="目录里还没有模型"><a-button type="primary" @click="openCreate()">新增模型</a-button></EmptyState></template>
      <template #columns>
        <a-table-column title="统一模型名" :width="200" fixed="left">
          <template #cell="{ record }">
            <a-popover position="right" trigger="hover">
              <div class="st-num ct-name">{{ record.model_code }}
                <!-- 向量 / 重排模型标类型 -->
                <a-tag v-if="kindTagColor(record.kind)" size="small" :color="kindTagColor(record.kind)">{{ kindLabel(record.kind) }}</a-tag>
              </div>
              <template #content>
                <dl class="ct-detail">
                  <template v-for="d in detailLines(record)" :key="d.label"><dt>{{ d.label }}</dt><dd>{{ d.value }}</dd></template>
                </dl>
              </template>
            </a-popover>
            <span class="ct-sub">{{ record.display_name }}{{ record.aliases.length ? ` · ${record.aliases.length} 个别名` : '' }}</span>
          </template>
        </a-table-column>
        <a-table-column title="厂商 / 产地" :width="120"><template #cell="{ record }">{{ record.vendor }}<div class="ct-sub">{{ record.origin === 'domestic' ? '境内' : '境外' }}</div></template></a-table-column>
        <!-- 状态、在售挂牌挪到厂商后：1280 宽时原来被横向滚动藏在最右 -->
        <a-table-column title="在售挂牌" :width="96" align="right"><template #cell="{ record }"><span class="st-num">{{ record.listed_count }}</span></template></a-table-column>
        <a-table-column title="状态" :width="80">
          <template #cell="{ record }"><a-tag size="small" :class="['st-tag', record.status === 'enabled' ? 'st-tag--green' : 'st-tag--gray']">{{ record.status === 'enabled' ? '启用' : '停用' }}</a-tag></template>
        </a-table-column>
        <a-table-column title="官方参考价 输入 / 输出" :width="190" align="right">
          <template #cell="{ record }">
            <a-tooltip :content="`对外来源：${record.ref_source || '未填（前台不显示划线价）'}${record.ref_note ? `；内部备注：${record.ref_note}` : ''}；标价 ${record.ref_currency}${record.ref_fx_rate ? `，汇率 ${record.ref_fx_rate}` : ''}；采集 ${record.ref_date ?? '—'}`">
              <span><UnitPrice :value="record.ref_price_in_micros_per_m" bare /> / <UnitPrice :value="record.ref_price_out_micros_per_m" bare /></span>
            </a-tooltip>
            <div class="ct-sub">{{ record.ref_currency }}{{ record.ref_fx_rate ? ` × ${record.ref_fx_rate}` : '' }} · {{ record.ref_date ?? '—' }}</div>
          </template>
        </a-table-column>
        <a-table-column title="平台指导价" :width="150" align="right">
          <template #cell="{ record }"><UnitPrice :value="record.guide_price_in_micros_per_m" bare /> / <UnitPrice :value="record.guide_price_out_micros_per_m" bare /><div v-if="record.guide_price_is_default" class="ct-sub">暂无成交</div></template>
        </a-table-column>
        <a-table-column title="限价（相对参考价）" :width="170">
          <template #cell="{ record }">
            {{ pct(record.floor_ratio_ppm) }} – {{ pct(record.cap_ratio_ppm) }}
            <div class="ct-sub">输入 <UnitPrice :value="record.price_floor_in_micros_per_m" bare />–<UnitPrice :value="record.price_cap_in_micros_per_m" bare /></div>
          </template>
        </a-table-column>
        <a-table-column title="验真基线" :width="170">
          <template #cell="{ record }">
            <span v-if="record.baseline_version" class="st-num ct-ellipsis">{{ record.baseline_version }}</span>
            <span v-else class="ct-sub">未采集（首个卖家上架时采集，转人工审核）</span>
            <div v-if="record.baseline_version && !record.listable" class="ct-danger ct-small">不可上架</div>
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="200" fixed="right">
          <template #cell="{ record }">
            <a-space :size="2">
              <a-button v-if="needsOnboarding(record)" type="outline" size="mini" status="warning" @click="openOnboarding(record.model_code)">接入进度</a-button>
              <a-button type="text" size="small" @click="openEdit(record)">编辑</a-button>
              <a-dropdown trigger="click" position="br" @select="(v: unknown) => onMore(v, record)">
                <a-button type="text" size="small">更多<icon-down class="ct-more-icon" /></a-button>
                <template #content>
                  <a-doption value="baseline">验真基线</a-doption>
                  <a-doption value="onboarding">接入进度</a-doption>
                  <a-doption value="status" :class="{ 'ct-danger-opt': record.status === 'enabled' }">{{ record.status === 'enabled' ? '停用' : '启用' }}</a-doption>
                </template>
              </a-dropdown>
            </a-space>
          </template>
        </a-table-column>
      </template>
    </a-table>

    <ModelForm v-model:visible="formVisible" :model="editing" :preset-code="presetCode" @saved="onSaved" />
    <OnboardingDrawer v-model:visible="obVisible" :code="obCode" @action="onObAction" @changed="load" />
    <FamilyBaselineModal v-model:visible="famVisible" :model="blModel" @copied="onBaselineRegistered" />
    <RegisterBaselineModal v-model:visible="regVisible" :code="blModel?.model_code ?? null" :has-current="!!blModel?.baseline_version" @registered="onBaselineRegistered" />

    <a-drawer v-model:visible="blVisible" width="min(760px, 100vw)" :title="`验真基线　${blModel?.model_code ?? ''}`" :footer="false">
      <a-alert type="info" class="ct-alert">验真基线是通过官方端点采集的参考数据，用于核对挂牌的模型身份与计量。采集会产生调用费用。
        <a-button size="mini" type="outline" class="ct-cap" @click="regVisible = true">登记基线</a-button>
        <a-button size="mini" type="outline" class="ct-cap" @click="famVisible = true">沿用同族基线</a-button>
      </a-alert>
      <a-table :data="bl" :loading="blLoading" row-key="id" size="small" :pagination="false">
        <template #empty><EmptyState compact title="暂无验真基线" description="对话模型可沿用同族基线，或在首个卖家上架时采集（转人工审核）；向量、重排模型须先登记" /></template>
        <template #columns>
          <a-table-column title="版本"><template #cell="{ record }"><span class="st-num">{{ record.version }}</span><a-tag v-if="record.version.startsWith('family-')" size="small" class="st-tag st-tag--gray ct-cap">同族沿用</a-tag><a-tag v-if="record.active" size="small" class="st-tag st-tag--green ct-cap">当前</a-tag></template></a-table-column>
          <a-table-column title="分词样本" :width="80" align="right"><template #cell="{ record }">{{ record.tokenizer_sample_count }}</template></a-table-column>
          <a-table-column title="计数校准" :width="210">
            <template #cell="{ record }">
              <template v-if="record.counter?.fit">
                <a-tooltip :content="FIT_STATUS[record.counter.fit.status as CounterFit['status']]?.hint">
                  <a-tag size="small" :class="['st-tag', FIT_STATUS[record.counter.fit.status as CounterFit['status']]?.cls]">{{ FIT_STATUS[record.counter.fit.status as CounterFit['status']]?.text ?? record.counter.fit.status }}</a-tag>
                </a-tooltip>
                <div v-if="record.counter.fit.status === 'error'" class="ct-sub">{{ record.counter.fit.note }}</div>
                <div v-if="record.counter.fit.refit_error" class="ct-sub">重新校准失败：{{ record.counter.fit.refit_error }}</div>
                <template v-else-if="record.counter.fit.status !== 'pending'">
                  <div v-if="record.counter.tokenizer" class="ct-sub st-num">{{ tkLabel(record) }}</div>
                  <div class="ct-sub">误差 {{ ppmPct(record.counter.tokenizer?.name ? record.counter.tokenizer.err_ppm : record.counter.fit.err_ppm) }} / 允许 {{ ppmPct(record.counter.fit.tolerance_ppm, 0) }}</div>
                </template>
                <a-button v-if="record.counter.fit.status !== 'pending'" type="text" size="mini" @click="fitOpen = record">详情</a-button>
              </template>
              <span v-else class="ct-sub">未校准</span>
            </template>
          </a-table-column>
          <a-table-column title="采集时间" :width="150"><template #cell="{ record }">{{ formatTime(record.collected_at, 'YYYY-MM-DD HH:mm') }}</template></a-table-column>
          <a-table-column title="采集人" :width="160"><template #cell="{ record }"><span class="st-num ct-small">{{ record.collected_by ?? '系统' }}</span></template></a-table-column>
          <a-table-column title="操作" :width="100">
            <template #cell="{ record }">
              <a-button v-if="!record.active" type="text" size="small" @click="useBaseline(record)">设为当前</a-button>
              <a-button type="text" size="small" :loading="refitting === record.id" @click="refit(record)">重新校准</a-button>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </a-drawer>

    <a-modal :visible="!!fitOpen" :width="720" :footer="false" :title="`计数校准　${fitOpen?.model_code ?? ''} / ${fitOpen?.version ?? ''}`" @cancel="fitOpen = null">
      <template v-if="fitOpen?.counter?.fit">
        <a-descriptions :column="2" size="small" bordered class="ct-alert">
          <a-descriptions-item label="校准结果">{{ FIT_STATUS[fitOpen.counter.fit.status]?.text ?? fitOpen.counter.fit.status }}</a-descriptions-item>
          <a-descriptions-item label="计数方式">{{ fitOpen.counter.tokenizer?.name || '字符估算' }}</a-descriptions-item>
          <a-descriptions-item label="误差 / 允许误差">{{ ppmPct(fitOpen.counter.tokenizer?.name ? fitOpen.counter.tokenizer.err_ppm : fitOpen.counter.fit.err_ppm) }} / {{ ppmPct(fitOpen.counter.fit.tolerance_ppm, 0) }}</a-descriptions-item>
          <a-descriptions-item label="样本数">{{ fitOpen.counter.tokenizer?.name ? fitOpen.counter.tokenizer.samples : fitOpen.counter.fit.samples ?? 0 }}</a-descriptions-item>
          <a-descriptions-item v-if="fitOpen.counter.fit.status === 'error' && fitOpen.counter.fit.note" label="说明" :span="2">{{ fitOpen.counter.fit.note }}</a-descriptions-item>
        </a-descriptions>
        <div class="ct-sub ct-alert">误差超出允许范围时，平台计数仅作记录，不用于计费。</div>
        <a-space class="ct-alert"><a-button size="small" :loading="refitting === fitOpen.id" @click="refit(fitOpen)">重新校准</a-button></a-space>
        <a-collapse :bordered="false">
          <a-collapse-item key="tech" header="技术明细">
            <template v-if="fitOpen.counter.tokenizer">
              <a-descriptions :column="2" size="small" bordered class="ct-alert">
                <a-descriptions-item label="选用的分词器">{{ fitOpen.counter.tokenizer.name || '无（字符估算）' }}</a-descriptions-item>
                <a-descriptions-item label="固定开销">
                  <template v-if="fitOpen.counter.tokenizer.name">每条消息 +{{ fitOpen.counter.tokenizer.per_message }}{{ fitOpen.counter.tokenizer.per_message_fitted ? '' : '（默认值）' }}，每个请求 +{{ fitOpen.counter.tokenizer.base }}</template>
                  <template v-else>—</template>
                </a-descriptions-item>
                <a-descriptions-item label="误差 / 允许误差">{{ fitOpen.counter.tokenizer.name ? ppmPct(fitOpen.counter.tokenizer.err_ppm) : '—' }} / {{ ppmPct(fitOpen.counter.tokenizer.tolerance_ppm, 0) }}</a-descriptions-item>
                <a-descriptions-item label="样本 / 参与核对">{{ fitOpen.counter.tokenizer.samples }} / {{ fitOpen.counter.tokenizer.evaluated }}</a-descriptions-item>
                <a-descriptions-item v-if="fitOpen.counter.tokenizer_source" label="词表来源" :span="2">
                  <span class="ct-small">{{ fitOpen.counter.tokenizer_source.family }}；{{ fitOpen.counter.tokenizer_source.license }}；</span>
                  <span class="st-num ct-small ct-ellipsis">{{ fitOpen.counter.tokenizer_source.source }}　SHA256 {{ fitOpen.counter.tokenizer_source.sha256.slice(0, 16) }}…</span>
                </a-descriptions-item>
                <a-descriptions-item v-if="fitOpen.counter.tokenizer.note" label="说明" :span="2">{{ fitOpen.counter.tokenizer.note }}</a-descriptions-item>
              </a-descriptions>
              <a-table :data="fitOpen.counter.tokenizer.candidates" row-key="name" size="small" :pagination="false" class="ct-alert">
                <template #columns>
                  <a-table-column title="候选分词器"><template #cell="{ record }"><span class="st-num">{{ record.name }}</span><a-tag v-if="record.name === fitOpen?.counter?.tokenizer?.name" size="small" class="st-tag st-tag--green ct-cap">选用</a-tag></template></a-table-column>
                  <a-table-column title="固定开销" :width="110"><template #cell="{ record }"><span class="st-num ct-small">+{{ record.per_message }}/条 +{{ record.base }}/次</span></template></a-table-column>
                  <a-table-column title="最大误差" :width="90" align="right"><template #cell="{ record }">{{ ppmPct(record.err_ppm) }}</template></a-table-column>
                  <a-table-column title="平均误差" :width="90" align="right"><template #cell="{ record }">{{ ppmPct(record.mean_err_ppm) }}</template></a-table-column>
                  <a-table-column title="结论" :width="110"><template #cell="{ record }"><span v-if="record.ok">合格</span><span v-else class="ct-sub">{{ record.note || '不合格' }}</span></template></a-table-column>
                </template>
              </a-table>
            </template>
            <a-descriptions :column="2" size="small" bordered class="ct-alert">
              <a-descriptions-item label="字符估算">{{ FIT_STATUS[fitOpen.counter.fit.estimate_status ?? fitOpen.counter.fit.status]?.text }}</a-descriptions-item>
              <a-descriptions-item label="误差 / 允许误差">{{ ppmPct(fitOpen.counter.fit.err_ppm) }} / {{ ppmPct(fitOpen.counter.fit.tolerance_ppm, 0) }}</a-descriptions-item>
              <a-descriptions-item label="样本 / 参与核对">{{ fitOpen.counter.fit.samples ?? 0 }} / {{ fitOpen.counter.fit.evaluated ?? 0 }}</a-descriptions-item>
              <a-descriptions-item label="平均误差">{{ ppmPct(fitOpen.counter.fit.mean_err_ppm) }}</a-descriptions-item>
              <a-descriptions-item label="已校准内容">{{ compList(fitOpen.counter.fit.fitted) }}</a-descriptions-item>
              <a-descriptions-item label="未校准内容">{{ compList(fitOpen.counter.fit.unfitted) }}</a-descriptions-item>
              <a-descriptions-item v-if="fitOpen.counter.fit.dropped" label="未采用的分项" :span="2">
                <span v-for="(why, k) in fitOpen.counter.fit.dropped" :key="k" class="ct-cap">{{ COMP_LABEL[k] ?? k }}：{{ DROP_REASON[why] ?? why }}；</span>
              </a-descriptions-item>
              <a-descriptions-item label="计数系数" :span="2">
                <span class="st-num ct-small">
                  <template v-for="k in ['base', 'cjk', 'word', 'other', 'digit', 'symbol', 'usymbol']" :key="k">
                    <span v-if="(fitOpen.counter as any)[k] !== null" class="ct-cap">{{ COMP_LABEL[k] }} {{ (fitOpen.counter as any)[k] }}</span>
                  </template>
                </span>
              </a-descriptions-item>
              <a-descriptions-item v-if="fitOpen.counter.fit.missing_refs?.length" label="缺少原文的样本" :span="2">{{ fitOpen.counter.fit.missing_refs.join('、') }}</a-descriptions-item>
              <a-descriptions-item v-if="fitOpen.counter.fit.note && fitOpen.counter.fit.status !== 'error'" label="说明" :span="2">{{ fitOpen.counter.fit.note }}</a-descriptions-item>
            </a-descriptions>
            <a-table :data="fitOpen.counter.fit.residuals ?? []" row-key="ref" size="small" :pagination="false" :scroll="{ y: 320 }">
              <template #columns>
                <a-table-column title="样本"><template #cell="{ record }"><span class="st-num">{{ record.ref }}</span></template></a-table-column>
                <a-table-column title="官方计数" :width="80" align="right"><template #cell="{ record }">{{ formatNumber(record.actual) }}</template></a-table-column>
                <a-table-column title="平台计数" :width="80" align="right"><template #cell="{ record }">{{ formatNumber(record.predicted) }}</template></a-table-column>
                <a-table-column title="误差" :width="80" align="right"><template #cell="{ record }">{{ ppmPct(record.err_ppm) }}</template></a-table-column>
                <a-table-column title="交叉验证误差" :width="110" align="right"><template #cell="{ record }">{{ ppmPct(record.loo_err_ppm) }}</template></a-table-column>
                <a-table-column title="参与核对" :width="130">
                  <template #cell="{ record }">
                    <span v-if="record.evaluated">是</span>
                    <span v-else class="ct-sub">否（未校准内容 {{ ppmPct(record.uncalibrated_ppm, 0) }}{{ record.actual < 20 ? '，样本过短' : '' }}）</span>
                  </template>
                </a-table-column>
              </template>
            </a-table>
          </a-collapse-item>
        </a-collapse>
      </template>
    </a-modal>
  </div>
</template>

<style scoped>
.ct-filter { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; margin-bottom: 12px; }
.ct-ops { margin-left: auto; display: inline-flex; flex-wrap: wrap; align-items: center; gap: 8px; }
.ct-alert { margin-bottom: 12px; }
.ct-sub { font-size: 12px; color: var(--st-text-3); }
.ct-small { font-size: 12px; }
.ct-danger { color: var(--st-danger); font-size: 12px; }
.ct-cap { margin: 0 4px 4px 0; }
.ct-name { cursor: default; }
.ct-endpoints { margin-left: 8px; }
.ct-more-icon { margin-left: 2px; font-size: 12px; }
.ct-danger-opt { color: var(--st-danger); }
.ct-detail { display: grid; grid-template-columns: auto 1fr; gap: 4px 12px; margin: 0; font-size: 12px; max-width: 360px; }
.ct-detail dt { color: var(--st-text-3); white-space: nowrap; }
.ct-detail dd { margin: 0; word-break: break-all; }
.ct-ellipsis { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; display: block; }
</style>
