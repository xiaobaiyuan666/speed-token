<script setup lang="ts">
/**
 * 采购单列表（运营、财务、超管）：按状态、采购单号、供应商筛选；行内看预付、消耗、应付与告警标记，进详情或改草稿。
 * 第二步：供应商卖家等级、「观察需复核」「建议终止」「保证金未到账」标记。
 */
import UserPicker from '@/components/UserPicker.vue'
import { onMounted, reactive } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import Money from '@/components/Money.vue'
import CopyText from '@/components/CopyText.vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import AutoTag from '@/components/AutoTag.vue'
import { listPurchaseOrders2, type POStatus, type POSummary2 } from '@/api/admin/procurement'
import { formatDate, formatTime } from '@/utils/format'
import { usePaged } from '../admin2/usePaged'
import LabelTag from '../admin2/LabelTag.vue'
import SupplierGrade from './SupplierGrade.vue'
import { PAYMENT_TERMS, PO_STATUS, PO_STATUS_ORDER, SUPPLIER_TYPE } from './labels'
import { useRowClick } from '@/composables/row-click'
import { useAutoQuery } from '@/composables/auto-query'

const props = defineProps<{ todo?: 'review' | 'approve' }>()
const router = useRouter()
const admin = useAdminSessionStore()
// 地址栏 ?status=draft 预选状态（运营待办「系统起草的采购单待核对提交」直达）
const route = useRoute()
const filters = reactive({ status: (!props.todo && route.query.tab === 'orders' && typeof route.query.status === 'string' && PO_STATUS_ORDER.includes(route.query.status as POStatus) ? route.query.status : '') as POStatus | '', q: '', supplier_id: '' })

const list = usePaged<POSummary2>((pq) =>
  listPurchaseOrders2({
    ...pq,
    todo: props.todo,
    for_me: props.todo ? 1 : undefined,
    status: filters.status || undefined,
    q: filters.q.trim() || undefined,
    supplier_id: filters.supplier_id.trim() || undefined,
  }),
)
function search() {
  list.reload()
}
function reset() {
  Object.assign(filters, { status: '', q: '', supplier_id: '' })
  search()
  filterQuery.sync()
}
const open = (r: POSummary2) => router.push({ path: `/admin/procurement/orders/${r.id}`, query: { from: props.todo } })
onMounted(() => list.reload())
/** 整行点开详情 */
const rowClick = useRowClick((r: any) => open(r))
/** 下拉、日期、勾选改动即查；文本框回车或停止输入 400ms 后查 */
const filterQuery = useAutoQuery({ instant: () => [filters.status, filters.supplier_id], text: () => [filters.q], run: () => search() })
</script>

<template>
  <div>
    <a-form :model="filters" layout="inline" class="ot-filter" @submit="filterQuery.flush()" @keydown.enter="filterQuery.flush()">
      <a-form-item v-if="!todo" label="状态">
        <a-select v-model="filters.status" allow-clear placeholder="全部" style="width: 150px">
          <a-option v-for="s in PO_STATUS_ORDER" :key="s" :value="s">{{ PO_STATUS[s].label }}</a-option>
        </a-select>
      </a-form-item>
      <a-form-item label="采购单号">
        <a-input v-model="filters.q" allow-clear placeholder="PO…" style="width: 180px" />
      </a-form-item>
      <a-form-item label="供应商">
        <UserPicker v-model="filters.supplier_id" query-key="supplier_id" />
      </a-form-item>
      <a-form-item>
        <a-space>
          <a-button @click="reset">重置</a-button>
        </a-space>
      </a-form-item>
    </a-form>
    <a-table :row-class="rowClick.rowClass" @row-click="rowClick.onRowClick" size="small"
      row-key="id"
      :data="list.items.value"
      :loading="list.loading.value"
      :pagination="list.pager"
      :scroll="{ x: 1500 }"
      @page-change="list.onPageChange"
      @page-size-change="list.onPageSizeChange"
    >
      <template #empty>
        <a-empty :description="list.error.value ? '加载失败，请重试' : '暂无采购单'" />
      </template>
      <template #columns>
        <a-table-column title="采购单号" :width="210" fixed="left">
          <template #cell="{ record }"><CopyText :text="record.po_no" /></template>
        </a-table-column>
        <a-table-column title="供应商" :width="170">
          <template #cell="{ record }">
            <div>{{ record.supplier.display_name }}</div>
            <div class="ot-sub">{{ SUPPLIER_TYPE[record.supplier_type as keyof typeof SUPPLIER_TYPE] }} <SupplierGrade v-if="record.supplier_grade" :grade="record.supplier_grade" /></div>
          </template>
        </a-table-column>
        <a-table-column title="模型" :width="180">
          <template #cell="{ record }">
            <div v-for="m in record.models" :key="m" class="ot-model">{{ m }}</div>
          </template>
        </a-table-column>
        <a-table-column title="状态" :width="170">
          <template #cell="{ record }">
            <LabelTag :map="PO_STATUS" :value="record.status" />
            <AutoTag v-if="record.system_drafted" text="系统起草" label="入驻通过自动生成采购单草稿" />
            <div v-if="record.system_drafted && record.status === 'draft'" class="ot-warn">系统按入驻申请起草，请核对后提交审批</div>
            <div v-if="record.status === 'approving'" class="ot-sub">
              {{ record.reviewed ? '财务已复核，待超管审批' : record.needs_super ? '待财务复核（之后超管）' : '待财务复核' }}
            </div>
            <div v-if="record.low_balance" class="ot-warn">余额低于提醒线</div>
            <div v-if="record.invariant_failed" class="ot-warn">每日核对不平</div>
            <div v-if="record.terminate_suggested" class="ot-warn">建议发起终止</div>
            <div v-if="record.deposit_pending" class="ot-warn">履约保证金未到账</div>
          </template>
        </a-table-column>
        <a-table-column title="付款方式" :width="110">
          <template #cell="{ record }">{{ PAYMENT_TERMS[record.payment_terms as keyof typeof PAYMENT_TERMS] }}</template>
        </a-table-column>
        <a-table-column title="预付总额 / 已付" :width="160" align="right">
          <template #cell="{ record }">
            <template v-if="record.payment_terms === 'postpay_monthly'">—</template>
            <template v-else>
              <Money :value="record.prepay_total_micros" />
              <div class="ot-sub"><Money :value="record.prepay_paid_micros" /></div>
            </template>
          </template>
        </a-table-column>
        <a-table-column title="预付余额" :width="120" align="right">
          <template #cell="{ record }">
            <template v-if="record.payment_terms === 'postpay_monthly'">—</template>
            <Money v-else :value="record.prepay_balance_micros" />
          </template>
        </a-table-column>
        <a-table-column title="已抵扣" :width="120" align="right">
          <template #cell="{ record }"><Money :value="record.consumed_micros" /></template>
        </a-table-column>
        <a-table-column title="应付余额" :width="120" align="right">
          <template #cell="{ record }"><Money :value="record.payable_balance_micros" /></template>
        </a-table-column>
        <a-table-column title="有效期" :width="190">
          <template #cell="{ record }"><span class="st-num">{{ formatDate(record.valid_from) }} ~ {{ formatDate(record.valid_to) }}</span></template>
        </a-table-column>
        <a-table-column title="更新时间" :width="160">
          <template #cell="{ record }"><span class="st-num">{{ formatTime(record.updated_at, 'YYYY-MM-DD HH:mm') }}</span></template>
        </a-table-column>
        <a-table-column title="操作" :width="120" fixed="right">
          <template #cell="{ record }">
            <a-space>
              <a-link @click="open(record)">{{ todo === 'review' ? '查看并复核' : todo === 'approve' ? '查看并审批' : '详情' }}</a-link>
              <a-link v-if="record.status === 'draft' && admin.hasRole(['ops'])" @click="router.push(`/admin/procurement/orders/${record.id}/edit`)">编辑</a-link>
            </a-space>
          </template>
        </a-table-column>
      </template>
    </a-table>
  </div>
</template>

<style scoped>
.ot-filter { margin-bottom: 12px; }
.ot-sub { font-size: 12px; color: var(--st-text-3); }
.ot-warn { font-size: 12px; color: var(--st-danger); }
.ot-model { font-size: 13px; }
</style>
