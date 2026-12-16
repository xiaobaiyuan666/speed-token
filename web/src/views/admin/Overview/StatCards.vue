<script setup lang="ts">
/**
 * 经营数据卡片（GET /api/admin/overview 的 cards；运营总览与工作台共用，从 Overview.vue 抽出）。
 * 金额类卡片只在接口返回金额时显示（运营看不到金额，接口给 null）。
 * variant=overview：成交额、平台服务费、充值额、活跃买家、活跃卖家、请求数（原运营总览）；
 * variant=workbench：成交额、平台服务费、充值额、新增用户 / 活跃买家、活跃卖家、请求数与错误率、在售挂牌数。
 * 区间内没有第三方成交时不显示「平台服务费」（恒为 0）；有自营成交时加「自营毛利」（成交额 − 按挂牌成本算出的上游成本，
 * 脚注毛利率，悬停写算法与成本未知未计入的成交额），两个视图都适用（Overview/self-profit.ts）。
 */
import { computed, ref } from 'vue'
import { RouterLink } from 'vue-router'
import Money from '@/components/Money.vue'
import type { AdminOverview, TradeView } from '@/api/admin/overview'
import TradeDrawer from './TradeDrawer.vue'
import { formatNumber, microToYuanTrim } from '@/utils/format'
import { ppmPct } from '../Reviews/helpers'
import { selfProfitFoot, selfProfitTip, selfProfitValue, showFeeCard, showSelfProfit } from './self-profit'

const props = withDefaults(defineProps<{ data: AdminOverview; variant?: 'overview' | 'workbench' }>(), { variant: 'overview' })

type Breakdown = TradeView | 'self'
const detail = ref<Breakdown>()
interface Card { detail?: Breakdown; key: string; label: string; value: string | number | null; money?: boolean; foot: string; to?: string; tip?: string }
const yuan = (v: number | null | undefined) => microToYuanTrim(v ?? null)

const cards = computed<Card[]>(() => {
  const c = props.data.cards
  const money = c.gross_micros !== null
  const out: Card[] = []
  if (money) {
    out.push({ key: 'gross', label: '成交额', value: c.gross_micros, money: true, foot: `第三方 ¥${yuan(c.third_party_gross_micros)}`, detail: 'gross' })
    if (showFeeCard(c)) out.push({ key: 'fee', label: '平台服务费', value: c.platform_fee_micros, money: true, foot: '仅第三方成交' })
    if (showSelfProfit(c)) {
      out.push({ key: 'self_profit', label: '自营毛利', value: selfProfitValue(c), money: true, foot: selfProfitFoot(c), tip: selfProfitTip(c, (v) => `¥${yuan(v)}`), detail: 'self' })
    }
    out.push({ key: 'recharge', label: '充值额', value: c.recharge_micros, money: true, foot: `${formatNumber(c.recharge_count)} 笔`, to: '/admin/recharge-orders' })
  }
  if (props.variant === 'workbench') {
    out.push({ key: 'users', label: '新增用户', value: formatNumber(c.new_users), foot: `活跃买家 ${formatNumber(c.active_buyers)} · 新增买家 ${formatNumber(c.new_buyers ?? 0)}`, to: '/admin/users' })
  } else {
    out.push({ key: 'buyers', label: '活跃买家', value: formatNumber(c.active_buyers), foot: `新增买家 ${formatNumber(c.new_buyers ?? 0)} · 新增用户 ${formatNumber(c.new_users)}` })
  }
  out.push({ key: 'sellers', label: '活跃卖家', value: formatNumber(c.active_sellers), foot: `既买又卖 ${formatNumber(c.buy_and_sell_users)}`, detail: 'active' })
  out.push({ key: 'req', label: '请求数', value: formatNumber(c.req_n), foot: `错误率 ${ppmPct(c.error_rate_ppm)}` })
  if (props.variant === 'workbench') {
    const listed = props.data.verification?.listed_listings ?? props.data.health?.total ?? null
    if (listed !== null) out.push({ key: 'listed', label: '在售挂牌', value: formatNumber(listed), foot: '', to: '/admin/reviews?tab=listed' })
  }
  return out
})
</script>

<template>
  <div class="sc" :class="{ 'sc--compact': variant === 'workbench' }" :style="{ gridTemplateColumns: `repeat(${cards.length}, minmax(0, 1fr))` }">
    <component :is="c.to ? RouterLink : c.detail ? 'button' : 'div'" v-for="c in cards" :key="c.key" :to="c.to"
      :type="c.detail ? 'button' : undefined" :aria-haspopup="c.detail ? 'dialog' : undefined" @click="c.detail && (detail = c.detail)"
      class="st-stat-card sc__card" :class="{ 'is-link': c.to || c.detail }" :title="c.tip">
      <div class="st-stat-card__label">{{ c.label }}<icon-right v-if="c.to || c.detail" class="sc__go" /></div>
      <div class="st-stat-card__value"><Money v-if="c.money" :value="c.value as number | null" /><template v-else>{{ c.value }}</template></div>
      <div v-if="c.foot" class="st-stat-card__foot">{{ c.foot }}</div>
    </component>
  </div>
  <TradeDrawer v-if="detail" :key="data.from + data.to" :data="data" :view="detail === 'self' ? 'gross' : detail"
    :initial-owner="detail === 'self' ? 'self' : ''" @close="detail = undefined" />
</template>

<style scoped>
.sc { display: grid; gap: 16px; }
.sc__card { min-width: 0; font: inherit; text-align: left; text-decoration: none; color: inherit; display: flex; flex-direction: column; align-items: flex-start; }
.sc--compact { display: flex; flex-wrap: wrap; gap: 14px 16px; }
.sc--compact .sc__card { flex: 1 1 120px; padding: 0; min-height: 0; border: 0; border-radius: 0; overflow-wrap: anywhere; }
.sc--compact .sc__card.is-link:hover .st-stat-card__label { color: var(--st-primary); }
.sc__card.is-link { cursor: pointer; }
.sc__card.is-link:hover { border-color: var(--st-primary-hover); }
.sc__go { font-size: 11px; margin-left: 4px; color: var(--st-text-4); }
@media (max-width: 1100px) {
  .sc { grid-template-columns: repeat(3, minmax(0, 1fr)) !important; }
}
@media (max-width: 640px) {
  .sc { grid-template-columns: repeat(2, minmax(0, 1fr)) !important; }
}
</style>
