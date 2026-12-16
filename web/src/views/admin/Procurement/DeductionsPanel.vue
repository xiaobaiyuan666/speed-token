<script setup lang="ts">
/**
 * 扣款单列表：
 * - 采购单详情「扣款与追偿」页签：传 po（本单扣款单 + 汇总 + 「发起扣款」）
 * - 平台采购「扣款与追偿」页签：不传 po，可按状态、待办（待复核 / 待超管 / 已申辩 / 有未收回追偿 / 已逾期）、供应商筛；填供应商 ID 时显示追偿与暂挂概况
 * - 审批中心：传 todo + compact（只列待办）
 * 点行打开 DeductionDrawer 做复核、裁定、抵扣、收款。
 */
import UserPicker from '@/components/UserPicker.vue'
import { computed, onMounted, reactive, ref, watch } from 'vue'
import Money from '@/components/Money.vue'
import { useRoute } from 'vue-router'
import { useDrawerId } from '@/utils/drawer-id'
import { pickQuery } from '@/utils/route-query'
import { useAdminSessionStore } from '@/stores/admin-session'
import {
  getRecoverySummary,
  listAvailabilityChecks,
  listDeductions,
  type AvailabilityCheck,
  type DeductionQuery,
  type PODeduction,
  type PODeductionStatus,
  type PODetail2,
  type RecoverySummary,
} from '@/api/admin/procurement'
import { formatTime } from '@/utils/format'
import { waited } from '../admin2/helpers'
import { usePaged } from '../admin2/usePaged'
import LabelTag from '../admin2/LabelTag.vue'
import DeductionCreateModal from './DeductionCreateModal.vue'
import DeductionDrawer from './DeductionDrawer.vue'
import { DED_RULE, DED_STATUS } from './labels'
import { useRowClick } from '@/composables/row-click'
import { useAutoQuery } from '@/composables/auto-query'

const props = defineProps<{ po?: PODetail2 | null; todo?: DeductionQuery['todo']; compact?: boolean }>()
const emit = defineEmits<{ changed: [] }>()
const admin = useAdminSessionStore()
const isOps = computed(() => admin.hasRole(['ops']))

// 平台采购页「扣款」页签：地址栏 ?sub=review|approve|appealed|recovery|overdue|expired 预选待办筛选（「采购追偿已逾期」直达 sub=overdue；
// 「申辩期满待生效」直达 sub=expired，自动生效开关关着时才有）
const route = useRoute()
const qTodo = !props.po && route.query.tab === 'deductions' ? pickQuery(route.query.sub, ['review', 'approve', 'appealed', 'recovery', 'overdue', 'expired'] as const, '' as never) : ''
const filters = reactive({ status: '' as PODeductionStatus | '', todo: (props.todo ?? qTodo ?? '') as NonNullable<DeductionQuery['todo']> | '', supplier_id: '' })
const list = usePaged<PODeduction>((pq) =>
  listDeductions({
    ...pq,
    for_me: props.compact && !admin.singleAdmin ? 1 : undefined,
    po_id: props.po?.id,
    status: filters.status || undefined,
    todo: (props.todo ?? filters.todo) || undefined,
    supplier_id: filters.supplier_id.trim() || undefined,
  }),
)
const summary = ref<RecoverySummary | null>(null)
async function loadSummary() {
  const sid = props.po?.supplier.id ?? filters.supplier_id.trim()
  summary.value = null
  if (!sid || props.compact) return
  try {
    summary.value = await getRecoverySummary(sid, { silent: true })
  } catch {
    summary.value = null
  }
}
function search() {
  list.reload()
  loadSummary()
}
function refresh() {
  list.load(props.compact && list.pager.current > 1 && list.items.value.length === 1 ? list.pager.current - 1 : list.pager.current)
  loadSummary()
  emit('changed')
}
// 本单各考核期的系统可用率核算（低于目标且样本够时系统起草扣款单，待财务复核）
const checks = ref<AvailabilityCheck[]>([])
async function loadChecks() {
  if (!props.po) return
  try {
    checks.value = (await listAvailabilityChecks(props.po.id, { silent: true })).items ?? []
  } catch {
    checks.value = []
  }
}
const OUTCOME: Record<AvailabilityCheck['outcome'], string> = {
  ok: '达标', drafted: '未达标，已生成扣款单', few_samples: '样本不足', no_listing: '无平台采购挂牌', no_cost: '未达标（无采购成本）', switch_off: '未达标（未开启自动扣款）', covered: '未达标（已有同期扣款单）',
}
onMounted(() => {
  search()
  void loadChecks()
})
watch(
  () => props.todo,
  () => search(),
)

const canCreate = computed(() => isOps.value && !!props.po && ['going_live', 'active', 'exhausted', 'settling', 'terminated', 'closed'].includes(props.po.status))
const createVisible = ref(false)
const drawerId = ref<string | null>(null)
const drawerVisible = ref(false)
function open(r: PODeduction) {
  openId(r.id)
}
function openId(id: string) {
  drawerId.value = id
  drawerVisible.value = true
}
useDrawerId({ visible: () => drawerVisible.value, id: () => drawerId.value, open: openId, active: () => !!props.compact, prefixes: ['pod_'] })
defineExpose({ refresh: () => list.load() })
/** 整行点开详情 */
const rowClick = useRowClick((r: any) => open(r))
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const filterQuery = useAutoQuery({ instant: () => [filters.status, filters.todo, filters.supplier_id], run: () => search() })
</script>

<template>
  <div>
    <div v-if="po" class="dp-stats">
      <div><div class="dp-s">已生效扣款合计</div><Money :value="po.quality.deduction_total_micros" /></div>
      <div><div class="dp-s">从预付余额扣</div><Money :value="po.quality.from_prepay_micros" /></div>
      <div><div class="dp-s">冲抵应付</div><Money :value="po.quality.from_payable_micros" /></div>
      <div><div class="dp-s">记追偿应收 / 未收回</div><Money :value="po.quality.to_receivable_micros" /> / <Money :value="po.quality.recovery_outstanding_micros" /></div>
      <div v-if="po.quality.stmt_recovery_micros"><div class="dp-s">对账单负数转追偿</div><Money :value="po.quality.stmt_recovery_micros" /></div>
      <div v-if="po.quality.refund_overdue_micros"><div class="dp-s">退款逾期转追偿</div><Money :value="po.quality.refund_overdue_micros" /></div>
      <div v-if="po.quality.recovery_overdue_micros"><div class="dp-s">已逾期未收回</div><span class="dp-err"><Money :value="po.quality.recovery_overdue_micros" /></span></div>
      <div><div class="dp-s">未生效扣款单</div><b>{{ po.quality.open_deductions }}</b></div>
      <div class="dp-right">
        <a-button v-if="canCreate" type="primary" size="small" @click="createVisible = true">发起扣款</a-button>
      </div>
    </div>

    <div v-if="po && checks.length" class="dp-checks">
      <div class="dp-s">可用率考核（按自然月统计，不含买家侧错误与平台故障时段）</div>
      <div v-for="c in checks" :key="c.period_from" class="dp-check">
        <span class="st-num">{{ formatTime(c.period_from, 'YYYY-MM-DD') }} ~ {{ formatTime(c.period_to, 'YYYY-MM-DD') }}</span>
        <span>实测 {{ c.measured_ppm === null ? '—' : `${(c.measured_ppm / 10_000).toFixed(4)}%` }} / 目标 {{ (c.target_ppm / 10_000).toFixed(2) }}%</span>
        <span class="dp-s">统计 {{ c.observed_slots }} / {{ c.expected_slots }} 个时段，剔除 {{ c.excluded_slots }} 个</span>
        <a-tag size="small" :class="['st-tag', c.outcome === 'ok' ? 'st-tag--green' : c.outcome === 'drafted' ? 'st-tag--red' : 'st-tag--orange']">{{ OUTCOME[c.outcome] }}</a-tag>
      </div>
    </div>

    <a-form v-if="!compact" :model="filters" layout="inline" class="dp-filter" @submit="filterQuery.flush()" @keydown.enter="filterQuery.flush()">
      <a-form-item label="状态">
        <a-select v-model="filters.status" allow-clear placeholder="全部" style="width: 150px">
          <a-option v-for="(v, k) in DED_STATUS" :key="k" :value="k">{{ v.label }}</a-option>
        </a-select>
      </a-form-item>
      <template v-if="!po">
        <a-form-item label="待办">
          <a-select v-model="filters.todo" allow-clear placeholder="全部" style="width: 170px">
            <a-option value="review">待财务复核</a-option>
            <a-option value="approve">待超管审批</a-option>
            <a-option value="appealed">已申辩待裁定</a-option>
            <a-option value="recovery">有未收回追偿</a-option>
            <a-option value="overdue">已逾期未收回</a-option>
            <a-option value="expired">申辩期满待生效</a-option>
          </a-select>
        </a-form-item>
        <a-form-item label="供应商">
          <UserPicker v-model="filters.supplier_id" query-key="supplier_id" />
        </a-form-item>
      </template>
    </a-form>

    <div v-if="summary && !po" class="dp-stats">
      <div><div class="dp-s">未结追偿应收</div><Money :value="summary.outstanding_micros" /></div>
      <div><div class="dp-s">开放市场暂挂收入</div><Money :value="summary.held_micros" /></div>
      <div><div class="dp-s">其中已过账、可抵扣</div><Money :value="summary.held_posted_micros" /></div>
      <div><div class="dp-s">采购保证金在平台</div><Money :value="summary.deposit_held_micros" /></div>
      <div><div class="dp-s">保证金科目余额</div><Money :value="summary.seller_deposit_micros" /></div>
    </div>

    <a-table :row-class="rowClick.rowClass" @row-click="rowClick.onRowClick" size="small"
      row-key="id"
      :data="list.items.value"
      :loading="list.loading.value"
      :pagination="list.pager"
      :scroll="{ x: 1300 }"
      @page-change="list.onPageChange"
      @page-size-change="list.onPageSizeChange"
    >
      <template #empty><a-empty :description="list.error.value ? '加载失败，请重试' : '没有扣款单'" /></template>
      <template #columns>
        <a-table-column title="扣款单号" :width="200">
          <template #cell="{ record }">
            <a-link @click="open(record)">{{ record.deduction_no }}</a-link>
            <div v-if="record.auto" class="dp-s">{{ record.rule === 'availability' ? '系统按考核期可用率自动起草' : '系统自动生成（验真 / 抽检）' }}</div>
          </template>
        </a-table-column>
        <a-table-column v-if="!po" title="采购单 / 供应商" :width="200">
          <template #cell="{ record }">
            <a-link @click="$router.push(`/admin/procurement/orders/${record.purchase_order_id}`)">{{ record.po_no }}</a-link>
            <div class="dp-s">{{ record.supplier?.display_name }}</div>
          </template>
        </a-table-column>
        <a-table-column title="规则" :width="120"><template #cell="{ record }">{{ DED_RULE[record.rule] ?? record.rule }}</template></a-table-column>
        <a-table-column title="认定时段" :width="190">
          <template #cell="{ record }"><span class="st-num dp-s">{{ formatTime(record.period_from, 'MM-DD HH:mm') }} ~ {{ formatTime(record.period_to, 'MM-DD HH:mm') }}</span></template>
        </a-table-column>
        <a-table-column title="金额" :width="120" align="right"><template #cell="{ record }"><Money :value="record.amount_micros" /></template></a-table-column>
        <a-table-column title="状态" :width="170">
          <template #cell="{ record }">
            <LabelTag :map="DED_STATUS" :value="record.status" />
            <div v-if="record.status === 'notified'" class="dp-s">申辩期至 {{ formatTime(record.appeal_deadline, 'MM-DD HH:mm') }}</div>
            <div v-if="record.status === 'effective' && record.outstanding_micros > 0" :class="record.overdue_at ? 'dp-err' : 'dp-warn'">
              {{ record.overdue_at ? '已逾期，' : '' }}未收回 <Money :value="record.outstanding_micros" />
            </div>
            <div v-if="record.status === 'effective' && record.outstanding_micros > 0 && record.pay_due_at && !record.overdue_at" class="dp-s">
              付款期限 {{ formatTime(record.pay_due_at, 'MM-DD HH:mm') }}
            </div>
          </template>
        </a-table-column>
        <a-table-column title="分摊（预付 / 应付 / 应收）" :width="240" align="right">
          <template #cell="{ record }">
            <template v-if="record.status === 'effective'">
              <Money :value="record.from_prepay_micros" /> / <Money :value="record.from_payable_micros" /> / <Money :value="record.to_receivable_micros" />
            </template>
            <span v-else class="dp-s">生效后分摊</span>
          </template>
        </a-table-column>
        <a-table-column title="更新" :width="100"><template #cell="{ record }"><span class="dp-s">{{ waited(record.updated_at) }}</span></template></a-table-column>
        <a-table-column title="操作" :width="80" fixed="right"><template #cell="{ record }"><a-link @click="open(record)">处理</a-link></template></a-table-column>
      </template>
    </a-table>

    <DeductionCreateModal v-if="po" v-model:visible="createVisible" :po-id="po.id" :po-no="po.po_no" :rules="po.quality_rules" @done="refresh" />
    <DeductionDrawer v-model:visible="drawerVisible" :deduction-id="drawerId" @changed="refresh" />
  </div>
</template>

<style scoped>
.dp-checks { margin-bottom: 12px; display: flex; flex-direction: column; gap: 4px; }
.dp-check { display: flex; gap: 12px; flex-wrap: wrap; align-items: center; font-size: 13px; }
.dp-stats { display: flex; flex-wrap: wrap; gap: 12px 32px; align-items: flex-end; padding: 10px 12px; margin-bottom: 12px; background: var(--st-bg-page); border-radius: var(--st-radius-input); font-size: 13px; }
.dp-right { margin-left: auto; }
.dp-filter { margin-bottom: 12px; }
.dp-s { font-size: 12px; color: var(--st-text-3); }
.dp-warn { font-size: 12px; color: var(--st-warning); }
.dp-err { font-size: 12px; color: var(--st-danger); }
</style>
