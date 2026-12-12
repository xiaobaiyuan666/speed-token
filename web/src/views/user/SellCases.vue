<script setup lang="ts">
/**
 * 认定程序（卖家中心）：平台对你挂牌的质量违约认定——证据包先给你看，
 * 披露后 5 个工作日内可申诉、可要求复测；结论经超管复核后结案，认定成立才冲正，且只冲证据覆盖的明细。
 * 侧栏「我的挂牌」组下方，只在有记录时显示（stores/seller-todos hasCases）。?id=cas_… 打开详情（站内信 case_disclosed / case_concluded、待办落点）。
 * 接口：GET /api/console/sell/cases、/{id}；POST …/{id}/appeal。草稿、撤销的不显示。
 */
import { onMounted, reactive, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import { listSellerCases, type CaseDTO, type CaseListItem, type CaseStatus } from '@/api/console/cases'
import { useSessionStore } from '@/stores/session'
import { useSellerTodosStore } from '@/stores/seller-todos'
import { formatTime } from '@/utils/format'
import { CASE_RESULT_LABEL, SELLER_CASE_STATUS, deadlineText, sellerNextStep } from '@/utils/cases'
import { queryStr } from '@/utils/route-query'
import { errMsg } from './Usage/util'
import CaseDrawer from './SellCases/CaseDrawer.vue'

const PAGE_SIZE = 20
const route = useRoute()
const session = useSessionStore()
const todos = useSellerTodosStore()

const STATUS_OPTIONS = (['disclosed', 'appealed', 'concluded', 'closed'] as CaseStatus[]).map((value) => ({ value, label: SELLER_CASE_STATUS[value].label }))
const filters = reactive({ status: '' as CaseStatus | '' })
const page = ref(1)
const rows = ref<CaseListItem[]>([])
const total = ref(0)
const loading = ref(false)
const loadError = ref('')
let seq = 0

async function load() {
  const my = ++seq
  loading.value = true
  loadError.value = ''
  try {
    const r = await listSellerCases({ page: page.value, page_size: PAGE_SIZE, status: filters.status || undefined }, { silent: true })
    if (my !== seq) return
    rows.value = r.items ?? []
    total.value = r.total
    if (r.total > 0) todos.markCases()
  } catch (e) {
    if (my === seq) loadError.value = errMsg(e, '加载失败，请重试')
  } finally {
    if (my === seq) loading.value = false
  }
}
function search() {
  page.value = 1
  load()
}
function onPage(p: number) {
  page.value = p
  load()
}

const drawer = ref(false)
const currentId = ref<string | null>(null)
function open(id: string) {
  currentId.value = id
  drawer.value = true
}
function onChanged(c: CaseDTO) {
  const i = rows.value.findIndex((r) => r.id === c.id)
  if (i >= 0) {
    rows.value[i] = { ...rows.value[i], status: c.status, appeal_open: c.appeal_open, appealed: !!c.appeal, request_retest: !!c.appeal?.request_retest }
  }
  void todos.load(true)
}

// 站内信、待办带 ?id=cas_…：打开详情；停在本页时地址栏变了也跟着开
function openFromQuery() {
  const id = queryStr(route.query.id)
  if (id.startsWith('cas_')) open(id)
}
watch(() => route.query.id, openFromQuery)

onMounted(() => {
  session.ensureLoaded()
  load()
  openFromQuery()
})
</script>

<template>
  <div class="st-page">
    <PageHeader description="平台对疑似质量违约的挂牌披露证据，卖家可在 5 个工作日内申诉或申请复测；认定成立后仅冲正证据覆盖的明细。" />

    <div class="st-card">
      <div class="sc__filters">
        <a-select v-model="filters.status" :options="STATUS_OPTIONS" placeholder="状态" allow-clear style="width: 150px" @change="search" />
      </div>

      <a-alert v-if="loadError" type="error" class="sc__tip">
        {{ loadError }}
        <template #action><a-button size="mini" @click="load">重试</a-button></template>
      </a-alert>

      <a-table
        v-else
        :data="rows"
        :loading="loading"
        row-key="id"
        :bordered="false"
        :pagination="total > PAGE_SIZE ? { current: page, pageSize: PAGE_SIZE, total, showTotal: true } : false"
        @page-change="onPage"
      >
        <template #empty>
          <EmptyState v-if="filters.status" compact title="没有符合条件的认定程序" />
          <EmptyState v-else title="没有认定程序" description="平台对你的挂牌发起认定时，证据包披露后会出现在这里，并发站内信通知你。" />
        </template>
        <template #columns>
          <a-table-column title="挂牌" :width="200">
            <template #cell="{ record }">
              <div>{{ record.listing.name }}</div>
              <div class="sc__muted"><span class="st-num">{{ record.listing.model_code }}</span><span v-if="record.listing.short_code"> · {{ record.listing.short_code }}</span></div>
            </template>
          </a-table-column>
          <a-table-column title="类别" :width="140" data-index="kind_label" />
          <a-table-column title="涉事时段" :width="170">
            <template #cell="{ record }">
              <div class="sc__muted">{{ formatTime(record.period_from, 'YYYY-MM-DD HH:mm') }}</div>
              <div class="sc__muted">~ {{ formatTime(record.period_to, 'YYYY-MM-DD HH:mm') }}</div>
            </template>
          </a-table-column>
          <a-table-column title="状态" :width="220">
            <template #cell="{ record }">
              <a-tag size="small" class="st-tag" :class="`st-tag--${SELLER_CASE_STATUS[record.status as CaseStatus].color}`">{{ SELLER_CASE_STATUS[record.status as CaseStatus].label }}</a-tag>
              <a-tag v-if="record.result" size="small" class="st-tag sc__tag" :class="record.result === 'upheld' ? 'st-tag--red' : 'st-tag--green'">{{ CASE_RESULT_LABEL[record.result as 'upheld' | 'dismissed'] }}</a-tag>
              <div class="sc__muted">{{ sellerNextStep(record) }}</div>
              <div v-if="record.appeal_open" class="sc__due">{{ deadlineText(record.appeal_deadline) }}</div>
            </template>
          </a-table-column>
          <a-table-column title="披露时间" :width="150">
            <template #cell="{ record }"><span class="st-num">{{ formatTime(record.disclosed_at, 'YYYY-MM-DD HH:mm') }}</span></template>
          </a-table-column>
          <a-table-column title="操作" :width="110" fixed="right">
            <template #cell="{ record }">
              <a-button type="text" size="small" @click="open(record.id)">{{ record.appeal_open && !record.appealed ? '查看并申诉' : '查看' }}</a-button>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </div>

    <CaseDrawer v-model:visible="drawer" :case-id="currentId" :can-sell="session.canSell" @changed="onChanged" />
  </div>
</template>

<style scoped>
.sc__filters { display: flex; gap: 12px; align-items: center; margin-bottom: 12px; flex-wrap: wrap; }
.sc__tip { margin-bottom: 12px; }
.sc__muted { font-size: 12px; color: var(--st-text-3); }
.sc__due { font-size: 12px; color: var(--st-warning); }
.sc__tag { margin-left: 4px; }
</style>
