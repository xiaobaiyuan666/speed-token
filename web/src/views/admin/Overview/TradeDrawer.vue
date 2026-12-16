<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import {
  getTradeCalls, getTradeSellers, type AdminOverview, type TradeCall, type TradeOwnership,
  type TradePage, type TradeSeller, type TradeView,
} from '@/api/admin/overview'
import Money from '@/components/Money.vue'
import EmptyState from '@/components/EmptyState.vue'
import { adminCallLink, adminEntriesLink } from '@/utils/trade-links'
import { formatNumber } from '@/utils/format'
import { purchaseCostLink, reportChanged } from './trade-report'

const props = defineProps<{ data: AdminOverview; view: TradeView; initialOwner?: TradeOwnership | '' }>()
defineEmits<{ close: [] }>()
const ownerLabel = { third: '第三方', self: '平台自营', unknown: '未关联卖家' }
const owner = ref<TradeOwnership | ''>(props.initialOwner ?? '')
const sellers = ref<TradePage<TradeSeller>>()
const selected = ref<TradeSeller>()
const calls = ref<TradePage<TradeCall>>()
const current = computed(() => selected.value ? calls.value : sellers.value)
const loading = ref(false)
const failed = ref(false)
const time = new Intl.DateTimeFormat('zh-CN', { timeZone: 'Asia/Shanghai', dateStyle: 'short', timeStyle: 'medium', hour12: false })
let serial = 0
let lastPage = 1

async function load(page = 1) {
  const id = ++serial
  const query = { from: props.data.from, to: props.data.to, page }
  lastPage = page
  loading.value = true
  failed.value = false
  try {
    if (selected.value) {
      calls.value = undefined
      const result = await getTradeCalls({ ...query, seller_id: selected.value.seller_id || 'unknown' })
      if (id === serial) calls.value = result
    } else {
      sellers.value = undefined
      const result = await getTradeSellers({ ...query, view: props.view, ownership: owner.value || undefined })
      if (id === serial) sellers.value = result
    }
  } catch {
    if (id === serial) failed.value = true
  } finally {
    if (id === serial) loading.value = false
  }
}

function showCalls(seller: TradeSeller) {
  selected.value = seller
  load()
}
function back() {
  ++serial
  loading.value = failed.value = false
  selected.value = undefined
  calls.value = undefined
}
onMounted(() => load())
</script>

<template>
  <a-drawer :visible="true" :title="selected ? '逐笔成交' : view === 'active' ? '活跃卖家' : '成交额明细'"
    width="min(760px, 100vw)" :mask-closable="false" :footer="false" @cancel="$emit('close')">
    <div class="trade-head">
      <a-button v-if="selected" size="small" @click="back"><icon-left /> 返回卖家列表</a-button>
      <a-radio-group v-else v-model="owner" type="button" size="small" @change="load()">
        <a-radio value="">全部</a-radio><a-radio value="third">第三方</a-radio><a-radio value="self">平台自营</a-radio>
      </a-radio-group>
      <span>{{ data.from }}<template v-if="data.to !== data.from"> 至 {{ data.to }}</template> · 北京时间</span>
    </div>
    <p v-if="selected" class="trade-summary">
      <strong>{{ selected.seller_name || selected.seller_id || '未关联卖家' }}</strong>
      <span>报表成交额 <Money :value="selected.gross_micros" trim /></span>
      <span v-if="calls">{{ formatNumber(calls.total) }} 笔合计 <Money :value="calls.gross_micros" trim /></span>
    </p>
    <p v-else-if="owner === 'self' && view === 'gross'" class="trade-note">以下为自营成交额，含赠金。平台采购部分单独核算，点“逐笔查看”可核对采购单。</p>
    <p v-else class="trade-note">{{ view === 'active' ? '期间内产生服务费或卖家收入的卖家，同一卖家只计一次。' : '按买家原始扣款统计，含赠金。后续退款和冲正可在分账记录中核对。' }}</p>
    <a-alert v-if="failed" type="error">明细加载失败 <a-link @click="load(lastPage)">重试</a-link></a-alert>
    <a-skeleton v-else-if="loading" animation><a-skeleton-line :rows="5" /></a-skeleton>
    <template v-else-if="selected && calls">
      <a-alert v-if="calls.gross_micros !== selected.gross_micros" type="warning">
        逐笔扣款与汇总有差异。新调用或补录可能尚未汇总，请稍后刷新报表核对。
      </a-alert>
      <EmptyState v-if="!calls.items.length" compact title="该期间暂无成交明细" />
      <ul v-else class="trade-rows">
        <li v-for="call in calls.items" :key="call.request_id">
          <div>
            <router-link :to="adminCallLink(call.request_id, call.request_time)" target="_blank" rel="noopener" class="trade-link">{{ call.request_id }}</router-link>
            <div class="trade-note">{{ call.model_code }} · {{ time.format(new Date(call.request_time)) }}</div>
            <router-link v-if="call.purchase" :to="purchaseCostLink(call.purchase, call.request_time)"
              target="_blank" rel="noopener" class="trade-link trade-purchase">
              核对采购单 {{ call.purchase.po_no }} ›
            </router-link>
          </div>
          <div class="trade-amount">
            <Money :value="call.gross_micros" trim />
            <div v-if="call.gift_micros" class="trade-note">含赠金 <Money :value="call.gift_micros" trim /></div>
            <div v-if="call.purchase" class="trade-note">
              <template v-if="call.purchase.cost_micros != null">采购成本 <Money :value="call.purchase.cost_micros" trim /></template>
              <template v-else>采购成本缺失</template>
            </div>
          </div>
          <router-link :to="adminEntriesLink(call.request_id)" class="trade-link trade-action" target="_blank" rel="noopener">查分账</router-link>
        </li>
      </ul>
    </template>
    <template v-else-if="sellers">
      <div class="trade-summary">
        <span>{{ view === 'active' ? '活跃卖家' : '按卖家汇总' }} · {{ formatNumber(sellers.total) }} {{ view === 'active' ? '位' : '条' }}</span>
        <span v-if="sellers.gross_micros != null">成交额 <Money :value="sellers.gross_micros" trim /></span>
        <span v-if="reportChanged(data, view, owner, sellers)" class="trade-note">汇总已更新，请刷新报表核对</span>
      </div>
      <EmptyState v-if="!sellers.items.length" compact title="该期间暂无符合条件的卖家" />
      <ul v-else class="trade-rows">
        <li v-for="seller in sellers.items" :key="seller.seller_id">
          <div>
            <router-link v-if="seller.seller_id" :to="{ path: '/admin/users', query: { id: seller.seller_id } }" class="trade-link" target="_blank" rel="noopener">{{ seller.seller_name || seller.seller_id }}</router-link>
            <div class="trade-note">{{ ownerLabel[seller.ownership] }} · {{ seller.listings }} 个成交挂牌 · {{ seller.buyers }} 位买家</div>
          </div>
          <template v-if="seller.gross_micros != null">
            <div class="trade-amount">
              <Money :value="seller.gross_micros" trim />
              <div v-if="seller.platform_fee_micros != null" class="trade-note">服务费 <Money :value="seller.platform_fee_micros" trim /></div>
            </div>
            <a-link class="trade-action" @click="showCalls(seller)">逐笔查看</a-link>
          </template>
        </li>
      </ul>
    </template>
    <a-pagination v-if="current && current.total > current.page_size" simple class="trade-pages"
      :current="current.page" :page-size="current.page_size" :total="current.total" @change="load" />
  </a-drawer>
</template>

<style scoped>
.trade-head, .trade-summary { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 18px; }
.trade-head { justify-content: space-between; color: var(--st-text-3); }
.trade-summary { margin: 14px 0; }
.trade-note { font-size: 12px; color: var(--st-text-3); line-height: 1.6; }
.trade-link { color: var(--st-primary); overflow-wrap: anywhere; text-decoration: none; }
.trade-link:hover { text-decoration: underline; }
.trade-purchase { display: inline-block; font-size: 13px; margin-top: 4px; }
.trade-rows { padding: 0; margin: 0; list-style: none; }
.trade-rows li { display: grid; grid-template-columns: minmax(0, 1fr) auto 70px; align-items: center; gap: 6px 24px; padding: 12px 0; border-top: 1px solid var(--st-card-line); overflow-wrap: anywhere; }
.trade-amount, .trade-action { justify-self: end; text-align: right; }
.trade-pages { justify-content: flex-end; margin-top: 16px; }
@media (max-width: 540px) {
  .trade-rows li { grid-template-columns: minmax(0, 1fr) auto; column-gap: 12px; }
  .trade-amount { grid-row: 2; justify-self: start; display: flex; flex-wrap: wrap; gap: 2px 12px; }
  .trade-action { grid-row: 1 / 3; grid-column: 2; }
}
</style>
