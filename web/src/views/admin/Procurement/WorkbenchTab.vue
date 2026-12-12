<script setup lang="ts">
/**
 * 采购工作台（运营、超管）：现有企业卖家的开放挂牌（在售、验真通过）与平台数据。
 * 选一行点「按此资产发起」，或勾选同一卖家的多行后「发起采购单」，进采购单编辑页（采购行按所选挂牌带出）。
 * 已挂在生效中的采购单上的挂牌不能再选；没有已验证对公收款账户的卖家可以起草，但提交审批会被拒（列上标出）。
 * 第二步「卖家等级」列（四档）。观察的提交审批要写复核意见、预付上限 ×0.5；暂停的预付上限为 0（只能后付）。
 */
import { computed, onMounted, reactive, ref } from 'vue'
import { useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import SourceTag from '@/components/SourceTag.vue'
import { listProcurementCandidates2, type CandidateQuery, type ProcurementCandidate2 as ProcurementCandidate } from '@/api/admin/procurement'
import { formatFromNow, formatNumber } from '@/utils/format'
import { ppmPercent } from '../admin2/helpers'
import { successPct } from '@/utils/trust'
import { usePaged } from '../admin2/usePaged'
import SupplierGrade from './SupplierGrade.vue'
import { useAutoQuery } from '@/composables/auto-query'

const router = useRouter()
const filters = reactive({ model_code: '', q: '', sort: 'gross' as NonNullable<CandidateQuery['sort']> })

const list = usePaged<ProcurementCandidate>((pq) =>
  listProcurementCandidates2({ ...pq, model_code: filters.model_code.trim() || undefined, q: filters.q.trim() || undefined, sort: filters.sort }),
)

const selected = ref<string[]>([])
const selectedRows = ref<Map<string, ProcurementCandidate>>(new Map())
const selectedSeller = computed(() => [...selectedRows.value.values()][0]?.seller ?? null)

function onSelect(keys: (string | number)[]) {
  const next = new Map<string, ProcurementCandidate>()
  for (const k of keys.map(String)) {
    const r = selectedRows.value.get(k) ?? list.items.value.find((x) => x.listing_id === k)
    if (r) next.set(k, r)
  }
  const sellers = new Set([...next.values()].map((r) => r.seller.id))
  if (sellers.size > 1) {
    Message.warning('一张采购单只对一个供应商：请只勾选同一卖家的挂牌')
    return
  }
  selectedRows.value = next
  selected.value = [...next.keys()]
}
const rowSelection = computed(() => ({ type: 'checkbox' as const, showCheckedAll: false, onlyCurrent: false }))
/** Arco 表格按行的 disabled 字段禁用勾选 */
const tableData = computed(() => list.items.value.map((r) => ({ ...r, disabled: !!r.live_po_id })))

/** 编辑页按挂牌短码回查工作台数据（刷新页面也能恢复） */
function start(picked: ProcurementCandidate[]) {
  if (!picked.length) return
  router.push({ path: '/admin/procurement/orders/new', query: { codes: picked.map((r) => r.short_code).join(',') } })
}

function search() {
  list.reload()
}
function reset() {
  Object.assign(filters, { model_code: '', q: '', sort: 'gross' })
  search()
  filterQuery.sync()
}

const meterRate = (ppm: number | null) => (ppm === null ? '—' : ppmPercent(1_000_000 - ppm, 2))
onMounted(() => list.reload())
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const filterQuery = useAutoQuery({ instant: () => [filters.sort], text: () => [filters.model_code, filters.q], run: () => search() })
</script>

<template>
  <div>
    <a-alert class="wb-tip" type="info">
      仅显示企业实名卖家已验真的在售挂牌。
      <a-tooltip content="平台采购挂牌沿用来源挂牌的验真结果与接口配置；非独家采购的预留 RPM / TPM 从来源挂牌中划出，独家采购期间来源挂牌暂停销售。"><icon-question-circle class="wb-help" /></a-tooltip>
    </a-alert>
    <a-form :model="filters" layout="inline" class="wb-filter" @submit="filterQuery.flush()" @keydown.enter="filterQuery.flush()">
      <a-form-item label="模型">
        <a-input v-model="filters.model_code" allow-clear placeholder="模型代码，如 deepseek-v3" style="width: 200px" />
      </a-form-item>
      <a-form-item label="关键词">
        <a-input v-model="filters.q" allow-clear placeholder="资产名、卖家昵称、挂牌短码" style="width: 220px" />
      </a-form-item>
      <a-form-item label="排序">
        <a-select v-model="filters.sort" style="width: 170px">
          <a-option value="gross">近 30 天成交额从高到低</a-option>
          <a-option value="price">综合价从低到高</a-option>
          <a-option value="success">成功率从高到低</a-option>
          <a-option value="suggest">建议采购（综合排序）</a-option>
        </a-select>
      </a-form-item>
      <a-form-item>
        <a-space>
          <a-button @click="reset">重置</a-button>
        </a-space>
      </a-form-item>
    </a-form>

    <div v-if="selected.length" class="wb-bar">
      已选 {{ selected.length }} 个挂牌 · 供应商 {{ selectedSeller?.display_name }}
      <a-space>
        <a-button size="small" @click="onSelect([])">清空</a-button>
        <a-button size="small" type="primary" @click="start([...selectedRows.values()])">发起采购单</a-button>
      </a-space>
    </div>

    <a-table size="small"
      row-key="listing_id"
      :data="tableData"
      :loading="list.loading.value"
      :pagination="list.pager"
      :row-selection="rowSelection"
      :selected-keys="selected"
      :scroll="{ x: 1620 }"
      @selection-change="onSelect"
      @page-change="list.onPageChange"
      @page-size-change="list.onPageSizeChange"
    >
      <template #empty>
        <a-empty :description="list.error.value ? '加载失败，点「查询」重试' : '没有符合条件的候选挂牌'" />
      </template>
      <template #columns>
        <a-table-column title="模型 / 挂牌" :width="210" fixed="left">
          <template #cell="{ record }">
            <div class="wb-model">{{ record.model_code }}</div>
            <div class="wb-sub st-num">@{{ record.short_code }} · {{ record.asset_name }}</div>
          </template>
        </a-table-column>
        <a-table-column title="卖家" :width="180">
          <template #cell="{ record }">
            <div>{{ record.seller.display_name }}</div>
            <div class="wb-sub">
              <SourceTag :source="record.source_tag" />
              <span v-if="!record.has_payout_account" class="wb-warn">无已验证对公账户</span>
            </div>
          </template>
        </a-table-column>
        <a-table-column title="开放挂牌价（输入 / 输出）" :width="190" align="right">
          <template #cell="{ record }">
            <UnitPrice :value="record.price.in_micros_per_m" bare /> / <UnitPrice :value="record.price.out_micros_per_m" bare />
            <div class="wb-sub">
              参考 <UnitPrice :value="record.ref_price_in_micros_per_m" bare /> / <UnitPrice :value="record.ref_price_out_micros_per_m" bare />
            </div>
          </template>
        </a-table-column>
        <a-table-column title="参考价折扣" :width="100" align="right">
          <template #cell="{ record }">
            <span class="st-num">{{ record.ref_discount_ppm === null ? '—' : ppmPercent(record.ref_discount_ppm, 1) }}</span>
          </template>
        </a-table-column>
        <a-table-column title="市场最低输入价" :width="120" align="right">
          <template #cell="{ record }"><UnitPrice :value="record.market_min_in_micros_per_m" bare /></template>
        </a-table-column>
        <a-table-column title="限速 RPM / TPM" :width="150" align="right">
          <template #cell="{ record }">
            <span class="st-num">{{ formatNumber(record.rpm_limit) }} / {{ formatNumber(record.tpm_limit) }}</span>
          </template>
        </a-table-column>
        <a-table-column title="近 30 天成交" :width="140" align="right">
          <template #cell="{ record }">
            <Money :value="record.gross_30d_micros" />
            <div class="wb-sub st-num">{{ formatNumber(record.requests_30d) }} 次</div>
            <div v-if="filters.sort === 'suggest' && record.suggest_note" class="wb-sub">{{ record.suggest_note }}</div>
          </template>
        </a-table-column>
        <a-table-column title="成功率 / 计量一致率" :width="150" align="right">
          <template #cell="{ record }">
            <span class="st-num">{{ successPct(record.success_rate_30d_ppm) }} / {{ meterRate(record.meter_dev_ratio_30d_ppm) }}</span>
            <div class="wb-sub">样本 {{ formatNumber(record.sample_n_30d) }}</div>
          </template>
        </a-table-column>
        <a-table-column title="抽检（最近验真）" :width="120">
          <template #cell="{ record }">{{ formatFromNow(record.last_verified_at) }}</template>
        </a-table-column>
        <a-table-column title="争议（成立）" :width="100" align="right">
          <template #cell="{ record }">
            <span class="st-num" :class="{ 'wb-warn': record.disputes_upheld_30d > 0 }">{{ record.disputes_30d }}（{{ record.disputes_upheld_30d }}）</span>
          </template>
        </a-table-column>
        <a-table-column title="卖家等级" :width="100">
          <template #cell="{ record }">
            <SupplierGrade :grade="record.seller_grade?.grade" :is-new="record.seller_grade?.is_new" :changed-at="record.seller_grade?.changed_at" />
            <div v-if="record.seller_grade?.grade === 'watch'" class="wb-warn">发起需复核</div>
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="140" fixed="right">
          <template #cell="{ record }">
            <a-link v-if="record.live_po_id" @click="router.push(`/admin/procurement/orders/${record.live_po_id}`)">已在采购单上</a-link>
            <a-link v-else @click="start([record])">按此资产发起</a-link>
          </template>
        </a-table-column>
      </template>
    </a-table>
    <p class="wb-foot">
      已在生效采购单中的挂牌不可选择。
    </p>
  </div>
</template>

<style scoped>
.wb-tip { margin-bottom: 12px; }
.wb-filter { margin-bottom: 12px; }
.wb-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 8px 12px;
  margin-bottom: 8px;
  background: var(--st-primary-light);
  border-radius: var(--st-radius-input);
  font-size: 13px;
}
.wb-model { font-weight: 500; }
.wb-sub { font-size: 12px; color: var(--st-text-3); display: flex; gap: 6px; align-items: center; flex-wrap: wrap; justify-content: inherit; }
.wb-warn { color: var(--st-danger); font-size: 12px; }
.wb-foot { margin: 8px 0 0; font-size: 12px; color: var(--st-text-3); }
.wb-help { margin-left: 4px; color: var(--st-text-3); cursor: help; vertical-align: -2px; }
</style>
