<script setup lang="ts">
import { buyerCallLink } from '@/utils/trade-links'
import { computed, ref } from 'vue'
import type { DisputeItem } from '@/api/console/disputes'
import CopyText from '@/components/CopyText.vue'
import Money from '@/components/Money.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import { formatTime, formatTokens } from '@/utils/format'
import { meterLines } from '../Statements/income-trace'
import IncomeTraceDrawer from '../Statements/IncomeTraceDrawer.vue'
import { HOLD_FLAG_LABEL } from '../Statements/helpers'
import { qualityLink } from '../Quality/links'

const props = defineProps<{ item: DisputeItem; buyer: boolean; disputeId: string }>()
const trade = computed(() => props.item.seller_trade)
const holdText = computed(() => trade.value?.hold_flags.map(flag => HOLD_FLAG_LABEL[flag] ?? flag).join('、'))
const traceVisible = ref(false)
const metering = computed(() => trade.value ? meterLines(trade.value) : [])
</script>

<template>
  <section class="trade-item">
    <div class="trade-item__row">
      <strong>{{ item.model_code }}{{ item.listing_short_code ? '@' + item.listing_short_code : '' }}</strong>
      <span>{{ formatTime(item.request_time) }}</span>
    </div>
    <div class="trade-item__row">
      <CopyText :text="item.request_id" />
      <router-link v-if="buyer" class="trade-item__action" :to="buyerCallLink(item.request_id, item.request_time)">查看这笔账</router-link>
      <router-link v-else-if="item.listing_id" class="trade-item__action" :to="qualityLink(item.listing_id, 'all', disputeId)">查看挂牌当前质量</router-link>
    </div>
    <div class="trade-item__amounts">
      <span>成交 <Money :value="item.amount_micros" detail /></span>
      <span>已退 <Money :value="item.refunded_micros" detail /></span>
      <span v-if="buyer">净支出 <Money :value="item.amount_micros - item.refunded_micros" detail /></span>
    </div>
    <details v-if="!buyer && trade">
      <summary class="trade-item__action">查看这笔成交与冲正</summary>
      <div class="trade-item__row">
        卖出记录 <CopyText :text="trade.usage_record_id" />
        <a-link @click="traceVisible = true">逐笔对账</a-link>
      </div>
      <div v-for="line in metering" :key="line.label" class="trade-item__row">
        <span>{{ line.label }} {{ formatTokens(line.count) }}</span>
        <UnitPrice v-if="line.price != null" :value="line.price" />
        <span v-else>无历史单价</span>
      </div>
      <div class="trade-item__row">原服务费 <Money :value="trade.platform_fee_micros" detail /></div>
      <div class="trade-item__row">原应结 <Money :value="trade.seller_income_micros" detail /></div>
      <div class="trade-item__row">应结冲正合计 <Money :value="trade.reversals_micros" detail /></div>
      <div class="trade-item__row"><strong>冲正后应结</strong><Money :value="trade.seller_income_micros + trade.reversals_micros" detail /></div>
      <div v-if="trade.status === 'reversed'">已全额冲正</div>
      <div v-else-if="trade.hold_flags.length">暂挂 · {{ holdText }}</div>
      <div v-else-if="trade.released_at">已过观察期 · {{ formatTime(trade.released_at) }}</div>
      <div v-else-if="trade.release_at">观察期至 {{ formatTime(trade.release_at) }}</div>
      <div v-if="trade.statement_no">原对账单 {{ trade.statement_no }}</div>
    </details>
    <IncomeTraceDrawer v-if="!buyer && trade && traceVisible" :usage-id="trade.usage_record_id" @close="traceVisible = false" />
  </section>
</template>

<style scoped>
.trade-item { padding: 12px 0; border-bottom: 1px solid var(--st-table-line); font-size: 13px; line-height: 1.7; overflow-wrap: anywhere; }
.trade-item__row, .trade-item__amounts { display: flex; align-items: center; flex-wrap: wrap; gap: 4px 12px; margin-bottom: 4px; }
.trade-item__row { justify-content: space-between; }
.trade-item__amounts { font-variant-numeric: tabular-nums; }
.trade-item__action { color: rgb(var(--primary-6)); cursor: pointer; }
.trade-item__action:hover { text-decoration: underline; }
.trade-item details[open] summary { margin-bottom: 8px; }
.trade-item details { padding: 8px 12px; background: var(--color-fill-1); border-radius: 6px; }
</style>
