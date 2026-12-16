<script setup lang="ts">
/**
 * 自营售价：运营发起，未自动通过的调整由财务复核，豁免下限的由超管复核。
 * 校验：不低于采购价（四项逐项）、不高于模型限价上限；非独家默认不低于供应商同资产开放挂牌价。
 * 页签顶部写明本页仅适用于采购单挂牌；上游平台挂牌在自营卖家中心「上游平台」页改价（超管经「托管账号」进入）。
 * 本页列全部调价单；「发起调价」先选采购单再选采购行（采购单详情的采购行上也能直接发起）。草稿阶段的售价直接在采购单编辑页改。
 */
import { computed, onMounted, reactive, ref, shallowRef } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import {
  getPurchaseOrder,
  listPurchaseOrders,
  listSalePriceRequests,
  reviewSalePrice,
  type ApprovalStatus,
  type PODetail,
  type POItem,
  type POSummary,
  type SalePriceRequest,
} from '@/api/admin/procurement'
import { formatTime } from '@/utils/format'
import { APPROVAL_STATUS, humanNote, toastErr } from '../admin2/helpers'
import { usePaged } from '../admin2/usePaged'
import LabelTag from '../admin2/LabelTag.vue'
import AutoTag from '@/components/AutoTag.vue'
import SalePriceModal from './SalePriceModal.vue'
import DecideModal from './DecideModal.vue'
import { canReviewPrice } from './approvals'
import { PO_STATUS, prices4Full, prices4Text } from './labels'

const props = defineProps<{ pending?: boolean }>()
const emit = defineEmits<{ changed: [] }>()
const router = useRouter()
const admin = useAdminSessionStore()
const isOps = computed(() => admin.hasRole(['ops']))
const isSuper = computed(() => admin.role === 'super')

const route = useRoute()
const filters = reactive({ status: (route.query.tab === 'sale-prices' && route.query.status === 'pending' ? 'pending' : '') as ApprovalStatus | '' })
const list = usePaged<SalePriceRequest>((pq) => listSalePriceRequests({ ...pq, status: props.pending ? 'pending' : filters.status || undefined, for_me: props.pending ? 1 : undefined }))
function refresh() {
  list.load((props.pending || filters.status === 'pending') && list.pager.current > 1 && list.items.value.length === 1 ? list.pager.current - 1 : list.pager.current)
  emit('changed')
}
const reviewing = ref<SalePriceRequest | null>(null)
const decisionOpen = ref(false)
function openReview(record: SalePriceRequest) {
  reviewing.value = record
  decisionOpen.value = true
}
async function decideSale(approve: boolean, note: string) {
  const sale = reviewing.value
  if (!sale || !canReviewPrice(admin, sale)) return
  try {
    await reviewSalePrice(sale.id, { approve, note }, { silent: true })
    Message.success(approve ? '复核通过，售价按改价规则生效' : '已驳回调价')
    refresh()
  } catch (e) {
    toastErr(e)
    throw e
  }
}

// ---- 发起：选采购单 → 选采购行 ----
const pickVisible = ref(false)
const poQuery = ref('')
const poOptions = shallowRef<POSummary[]>([])
const poLoading = ref(false)
const poId = ref('')
const detail = shallowRef<PODetail | null>(null)
const ADJUSTABLE = new Set(['approving', 'supplier_confirming', 'paying', 'going_live', 'active', 'exhausted'])
async function searchPO(q = poQuery.value) {
  poLoading.value = true
  try {
    const r = await listPurchaseOrders({ q: q.trim() || undefined, page_size: 50 }, { silent: true })
    poOptions.value = (r?.items ?? []).filter((x) => ADJUSTABLE.has(x.status))
  } catch {
    poOptions.value = []
  } finally {
    poLoading.value = false
  }
}
function openPick() {
  poId.value = ''
  detail.value = null
  pickVisible.value = true
  searchPO('')
}
async function onPickPO(id: unknown) {
  detail.value = null
  if (!id) return
  try {
    detail.value = await getPurchaseOrder(String(id))
  } catch {
    detail.value = null
  }
}
const item = ref<POItem | null>(null)
const priceVisible = ref(false)
function pickItem(it: POItem) {
  if (it.pending_sale_price_id) {
    Message.warning('该采购行已有待复核的售价调整')
    return
  }
  item.value = it
  pickVisible.value = false
  priceVisible.value = true
}

onMounted(() => list.reload())
</script>

<template>
  <div>
    <a-alert v-if="!pending" type="info" class="sp-desc">
      仅适用于采购单挂牌；上游平台挂牌在「上游平台」页改价（自营卖家中心 › 上游平台，由超管经<a-link v-if="isSuper" @click="router.push('/admin/managed-accounts')">托管账号</a-link><template v-else>「托管账号」</template>进入）。
    </a-alert>
    <div v-if="!pending" class="sp-head">
      <a-radio-group v-model="filters.status" type="button" @change="list.reload()">
        <a-radio value="">全部</a-radio>
        <a-radio v-if="!admin.singleAdmin" value="pending">待复核</a-radio>
        <a-radio value="approved">已通过</a-radio>
        <a-radio value="rejected">已驳回</a-radio>
      </a-radio-group>
      <a-button v-if="isOps" type="primary" @click="openPick">发起调价</a-button>
    </div>
    <a-table size="small"
      row-key="id"
      :data="list.items.value"
      :loading="list.loading.value"
      :pagination="list.pager"
      :scroll="{ x: 1400 }"
      @page-change="list.onPageChange"
      @page-size-change="list.onPageSizeChange"
    >
      <template #empty><a-empty :description="list.error.value ? '加载失败，请重试' : '没有调价单'" /></template>
      <template #columns>
        <a-table-column title="采购单 / 模型" :width="220">
          <template #cell="{ record }">
            <a-link @click="router.push(`/admin/procurement/orders/${record.purchase_order_id}`)">{{ record.po_no }}</a-link>
            <div class="sp-s">{{ record.model_code }}</div>
          </template>
        </a-table-column>
        <a-table-column title="新售价（元 / 百万 tokens）" :width="240">
          <template #cell="{ record }"><span class="sp-s">{{ prices4Full(record.prices) }}</span></template>
        </a-table-column>
        <a-table-column title="采购价（入 / 出）" :width="140" align="right">
          <template #cell="{ record }"><span class="st-num">{{ prices4Text(record.cost) }}</span></template>
        </a-table-column>
        <a-table-column title="豁免下限" :width="90"><template #cell="{ record }">{{ record.floor_override ? '是' : '否' }}</template></a-table-column>
        <a-table-column title="原因" :width="200"><template #cell="{ record }">{{ record.reason }}</template></a-table-column>
        <a-table-column title="状态" :width="100"><template #cell="{ record }"><LabelTag :map="APPROVAL_STATUS" :value="record.status" /></template></a-table-column>
        <a-table-column :title="admin.singleAdmin ? '提交 / 复核时间' : '发起 / 复核'" :width="230">
          <template #cell="{ record }">
            <div class="sp-s">{{ admin.singleAdmin ? '提交' : `发起 ${record.requested_by_name || '—'}` }} · {{ formatTime(record.requested_at, 'MM-DD HH:mm') }}</div>
            <div v-if="record.reviewed_by" class="sp-s">{{ admin.singleAdmin ? '复核' : `复核 ${record.reviewed_by_name || '—'}` }} · {{ formatTime(record.reviewed_at, 'MM-DD HH:mm') }}</div>
            <div v-else-if="record.auto_rule" class="sp-s"><AutoTag :rule="record.auto_rule" label="符合规则，系统自动通过" /> {{ formatTime(record.reviewed_at, 'MM-DD HH:mm') }}</div>
            <div v-if="humanNote(record.review_note)" class="sp-s">{{ humanNote(record.review_note) }}</div>
          </template>
        </a-table-column>
        <a-table-column v-if="admin.hasRole(['finance']) && !admin.singleAdmin" title="操作" fixed="right" :width="110">
          <template #cell="{ record }">
            <a-link v-if="canReviewPrice(admin, record)" @click="openReview(record)">复核售价</a-link>
            <span v-else-if="!admin.singleAdmin && record.status === 'pending'" class="sp-s">{{ record.floor_override ? '待超管复核' : '待他人复核' }}</span>
          </template>
        </a-table-column>
      </template>
    </a-table>

    <DecideModal v-model:visible="decisionOpen" :title="`售价复核 · ${reviewing?.po_no}`" reject-text="驳回" :submit="decideSale"
      :tip="reviewing?.floor_override ? '本次申请豁免售价下限，请核对合同约定。' : '降价下一分钟生效，涨价按公示规则生效。'">
      <a-descriptions v-if="reviewing" :column="1" size="small" bordered class="sp-desc">
        <a-descriptions-item label="模型">{{ reviewing.model_code }}</a-descriptions-item>
        <a-descriptions-item label="采购价">{{ prices4Full(reviewing.cost) }}</a-descriptions-item>
        <a-descriptions-item label="新售价">{{ prices4Full(reviewing.prices) }}</a-descriptions-item>
        <a-descriptions-item label="调价原因">{{ reviewing.reason }}</a-descriptions-item>
      </a-descriptions>
    </DecideModal>
    <a-modal :mask-closable="false" v-model:visible="pickVisible" title="发起调价：选择采购行" :width="680" :footer="false" unmount-on-close>
      <a-form layout="vertical" :model="{}">
        <a-form-item label="采购单（审批中至已用完暂停的可调；草稿请在编辑页改）">
          <a-select
            v-model="poId"
            allow-search
            :filter-option="false"
            :loading="poLoading"
            placeholder="输入采购单号搜索"
            @search="searchPO"
            @change="onPickPO"
          >
            <a-option v-for="o in poOptions" :key="o.id" :value="o.id">
              {{ o.po_no }} · {{ o.supplier.display_name }} · {{ PO_STATUS[o.status]?.label }} · {{ o.models.join('、') }}
            </a-option>
          </a-select>
        </a-form-item>
      </a-form>
      <a-table v-if="detail" row-key="id" :data="detail.items" :pagination="false" size="small">
        <template #columns>
          <a-table-column title="模型 / 挂牌"><template #cell="{ record }">{{ record.model_code }} · @{{ record.platform_short_code || record.source_short_code }}</template></a-table-column>
          <a-table-column title="采购价"><template #cell="{ record }"><span class="st-num">{{ prices4Text(record.cost) }}</span></template></a-table-column>
          <a-table-column title="当前售价"><template #cell="{ record }"><span class="st-num">{{ prices4Text(record.sale) }}</span></template></a-table-column>
          <a-table-column title="" :width="100">
            <template #cell="{ record }">
              <span v-if="record.pending_sale_price_id" class="sp-s">有待复核</span>
              <a-link v-else @click="pickItem(record)">调价</a-link>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </a-modal>

    <SalePriceModal v-model:visible="priceVisible" :po-id="detail?.id ?? ''" :po-no="detail?.po_no" :item="item" @done="refresh" />
  </div>
</template>

<style scoped>
.sp-head { display: flex; justify-content: space-between; align-items: center; margin-bottom: 12px; }
.sp-s { font-size: 12px; color: var(--st-text-3); }
.sp-desc { margin-bottom: 12px; }
</style>
