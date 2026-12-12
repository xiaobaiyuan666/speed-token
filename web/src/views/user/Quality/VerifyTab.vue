<script setup lang="ts">
/**
 * 页签「验真与抽检」：全部挂牌的验真报告时间线（上架验真、持续抽检、人工 / 争议 / 变更复验），可按挂牌和类型筛选。
 * 接口：GET /api/console/sell/verifications（卖家级，服务端筛选与分页）。
 */
import { computed, ref, watch } from 'vue'
import EmptyState from '@/components/EmptyState.vue'
import { listSellerVerifications, type QualityItem, type SellerVerificationRow, type VerificationReport } from '@/api/console/sell-reports'
import { formatLatency, formatTime } from '@/utils/format'
import { errMsg } from '../Statements/helpers'
import { GROUP_STATUS_TAG, REQUESTED_BY_LABEL, SCOPE_LABEL, STATE_TAG, TRIGGER_LABEL, VERDICT_TAG } from './labels'

const props = defineProps<{ listings: QualityItem[]; listingId?: string }>()

const PAGE_SIZE = 20
const listingFilter = ref<string>(props.listingId ?? '')
const triggerFilter = ref<string>('')
const loading = ref(false)
const error = ref('')
const reports = ref<SellerVerificationRow[]>([])
const total = ref(0)
const page = ref(1)

watch(
  () => props.listingId,
  (v) => {
    if (v !== undefined) listingFilter.value = v
  },
)

const listingMap = computed(() => Object.fromEntries(props.listings.map((l) => [l.listing_id, l])))

let seq = 0
async function load() {
  const my = ++seq
  loading.value = true
  error.value = ''
  try {
    const r = await listSellerVerifications(
      { listing_id: listingFilter.value || undefined, trigger: triggerFilter.value || undefined, page: page.value, page_size: PAGE_SIZE },
      { silent: true },
    )
    if (my !== seq) return
    reports.value = r.items ?? []
    total.value = r.total
  } catch (e) {
    if (my !== seq) return
    reports.value = []
    total.value = 0
    error.value = errMsg(e, '验真记录加载失败')
  } finally {
    if (my === seq) loading.value = false
  }
}

watch(
  () => [listingFilter.value, triggerFilter.value] as const,
  () => {
    page.value = 1
    void load()
  },
  { immediate: true },
)
function onPage(p: number) {
  page.value = p
  void load()
}

const shown = computed(() => reports.value)

function resultTag(r: VerificationReport) {
  if (r.state === 'finished' && r.verdict) return VERDICT_TAG[r.verdict] ?? VERDICT_TAG.gray
  return STATE_TAG[r.state] ?? { label: r.state, color: 'gray' as const }
}
const expanded = ref<string[]>([])
</script>

<template>
  <div>
    <div class="tab-filter">
      <a-select v-model="listingFilter" placeholder="全部挂牌" allow-clear style="width: 280px">
        <a-option v-for="l in listings" :key="l.listing_id" :value="l.listing_id">{{ l.asset_name }} / {{ l.model_code }} @{{ l.short_code }}</a-option>
      </a-select>
      <a-select v-model="triggerFilter" placeholder="全部类型" allow-clear style="width: 160px">
        <a-option v-for="(label, k) in TRIGGER_LABEL" :key="k" :value="k">{{ label }}</a-option>
      </a-select>
      <div class="tab-filter__btns">
        <a-button @click="load"><template #icon><icon-refresh /></template>刷新</a-button>
      </div>
    </div>
    <a-alert v-if="error" type="error" class="tab-alert">{{ error }} <a-link @click="load">重试</a-link></a-alert>
    <div class="tab-tip">验真与抽检请求经你的上游发出，上游费用由你承担，不向买家收费。模型身份抽检每日随机进行，计量抽检每日一次。</div>
    <a-table
      v-model:expanded-keys="expanded"
      :data="shown"
      :loading="loading"
      row-key="id"
      :pagination="{ pageSize: PAGE_SIZE, total, current: page, showTotal: true }"
      @page-change="onPage"
      :scroll="{ x: 1100 }"
    >
      <template #empty>
        <EmptyState title="还没有验真记录" description="上架后的验真和持续抽检结果会出现在这里" compact />
      </template>
      <template #columns>
        <a-table-column title="时间" :width="170">
          <template #cell="{ record }">{{ formatTime(record.finished_at ?? record.created_at, 'YYYY-MM-DD HH:mm') }}</template>
        </a-table-column>
        <a-table-column title="挂牌" :width="240">
          <template #cell="{ record }">
            {{ record.asset_name || listingMap[record.listing_id]?.asset_name }} / {{ record.model_code || listingMap[record.listing_id]?.model_code }}
            <span v-if="record.short_code || listingMap[record.listing_id]?.short_code" class="st-num tab-short">@{{ record.short_code || listingMap[record.listing_id]?.short_code }}</span>
          </template>
        </a-table-column>
        <a-table-column title="类型" :width="170">
          <template #cell="{ record }">
            {{ TRIGGER_LABEL[record.trigger] ?? record.trigger }}
            <div class="tab-sub">{{ SCOPE_LABEL[record.scope] ?? record.scope }} · {{ REQUESTED_BY_LABEL[record.requested_by] ?? record.requested_by }}</div>
          </template>
        </a-table-column>
        <a-table-column title="结论" :width="120">
          <template #cell="{ record }">
            <a-tag size="small" class="st-tag" :class="`st-tag--${resultTag(record).color}`">{{ resultTag(record).label }}</a-tag>
            <div v-if="record.state === 'running' || record.state === 'queued'" class="tab-sub">{{ record.progress.done }}/{{ record.progress.total }} 组</div>
            <div v-if="record.official" class="tab-sub">官方直连，免模型身份检测</div>
          </template>
        </a-table-column>
        <a-table-column title="说明">
          <template #cell="{ record }">
            {{ record.conclusion || '—' }}
            <div v-if="record.decision" class="tab-sub">人工复核：{{ record.decision === 'approved' ? '通过' : '不通过' }}{{ record.decision_note ? '，' + record.decision_note : '' }}</div>
          </template>
        </a-table-column>
        <a-table-column title="首字延迟 / 吞吐" :width="150" align="right">
          <template #cell="{ record }">
            <span class="st-num">{{ formatLatency(record.ttft_ms) }}</span>
            <div class="tab-sub">{{ record.tokens_per_sec ? `${record.tokens_per_sec} tokens/s` : '—' }}</div>
          </template>
        </a-table-column>
      </template>
      <template #expand-row="{ record }">
        <div class="vt-groups">
          <div v-for="g in record.groups" :key="g.code" class="vt-group">
            <a-tag size="small" class="st-tag" :class="`st-tag--${(GROUP_STATUS_TAG[g.status] ?? GROUP_STATUS_TAG.pending).color}`">
              {{ (GROUP_STATUS_TAG[g.status] ?? { label: g.status }).label }}
            </a-tag>
            <span class="vt-name">{{ g.name }}</span>
            <span class="vt-summary">{{ g.reason_text || g.summary }}</span>
            <span v-if="g.suggestion" class="vt-sugg">建议：{{ g.suggestion }}</span>
            <span v-if="g.retested" class="tab-sub">已加测</span>
          </div>
          <div v-if="!record.groups.length" class="tab-sub">本次没有检测组明细</div>
          <div v-for="n in record.notes" :key="n" class="tab-sub">{{ n }}</div>
        </div>
      </template>
    </a-table>
  </div>
</template>

<style scoped>
.tab-filter { display: flex; gap: 12px; margin-bottom: 12px; align-items: center; flex-wrap: wrap; }
.tab-filter__btns { margin-left: auto; display: flex; gap: 8px; }
.tab-alert { margin-bottom: 12px; }
.tab-tip { font-size: 12px; color: var(--st-text-3); margin-bottom: 12px; }
.tab-sub { font-size: 12px; color: var(--st-text-3); margin-top: 2px; }
.tab-short { color: var(--st-text-3); font-size: 12px; }
.vt-groups { display: flex; flex-direction: column; gap: 6px; padding: 4px 0; }
.vt-group { display: flex; gap: 8px; align-items: baseline; flex-wrap: wrap; font-size: 13px; }
.vt-name { font-weight: 600; min-width: 72px; }
.vt-summary { color: var(--st-text-2); }
.vt-sugg { color: var(--st-warning); font-size: 12px; }
</style>
