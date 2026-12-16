<script setup lang="ts">
import { computed, ref } from 'vue'
import { getMarketCash, getMarketCashCalls, type MarketCashReport, type MarketDetail } from '@/api/admin/market-cash'
import Money from '@/components/Money.vue'
import { formatNumber, formatPercent } from '@/utils/format'
import { adminCallLink, adminEntriesLink } from '@/utils/trade-links'
import { funds, reasonLabel, repeatRate } from './market-cash'

const props = defineProps<{ from: string; to: string }>()
const visible = ref(false)
const owners = ['third', 'self'] as const
const label = { third: '第三方', self: '平台自营', excluded: '未计入' }
const owner = ref<typeof owners[number]>('third')
const detail = ref<MarketDetail>()
const report = ref<MarketCashReport>()
const calls = ref<Awaited<ReturnType<typeof getMarketCashCalls>>>()
const busy = ref(false)
const failed = ref(false)
const selected = computed(() => report.value?.[owner.value])
const amounts = computed(() => selected.value && funds(selected.value))
const excluded = computed(() => Object.values(report.value?.excluded ?? {}).reduce((n, count) => n + count, 0))
const options = computed(() => {
  const data = report.value
  if (!data) return []
  const sum = funds(data.third).cash.net + funds(data.self).cash.net
  return owners.map(key => {
    const net = funds(data[key]).cash.net
    return { key, net, share: sum > 0 ? net / sum : null }
  })
})
const rows = computed(() => calls.value?.items.map(c => ({ ...c, ...funds(c) })))
const time = new Intl.DateTimeFormat('zh-CN', { timeZone: 'Asia/Shanghai', dateStyle: 'short', timeStyle: 'medium', hour12: false })
let serial = 0
let lastPage = 1

async function load(scope?: MarketDetail, page = 1) {
  const id = ++serial
  detail.value = scope
  lastPage = page
  visible.value = busy.value = true
  calls.value = undefined
  failed.value = false
  const dates = { from: props.from, to: props.to }
  try {
    if (scope) {
      const data = await getMarketCashCalls({ ...dates, detail: scope, page })
      if (id === serial) calls.value = data
    } else {
      report.value = undefined
      const data = await getMarketCash(dates)
      if (id === serial) report.value = data
    }
  } catch {
    if (id === serial) failed.value = true
  } finally {
    if (id === serial) busy.value = false
  }
}
</script>

<template>
  <a-button type="text" size="small" aria-haspopup="dialog" @click="load()">市场成交分析<icon-right /></a-button>
  <a-drawer v-model:visible="visible" :title="detail ? label[detail] + ' · 逐笔核对' : '市场成交分析'"
    width="min(760px, 100vw)" :footer="false" unmount-on-close>
    <div class="mc">
      <div class="mc-head">
        <span>{{ from }}<template v-if="from !== to"> 至 {{ to }}</template> · 北京时间</span>
        <a-button v-if="detail" size="small" @click="load()"><icon-left /> 返回分析</a-button>
        <a-button v-else size="small" :loading="busy" @click="load()">刷新</a-button>
      </div>
      <a-alert v-if="failed" type="error">成交数据加载失败 <a-link @click="load(detail, lastPage)">重试</a-link></a-alert>
      <a-skeleton v-else-if="busy" animation><a-skeleton-line :rows="6" /></a-skeleton>
      <template v-else-if="detail && calls">
        <p>{{ formatNumber(calls.total) }} 笔 · 按请求时间倒序，退回金额计入原请求。</p>
        <a-empty v-if="!calls.items.length" description="当前没有符合条件的请求" />
        <article v-for="c in rows" :key="c.request_id" class="mc-call">
          <div class="mc-head"><b>{{ c.model_code }}</b><time>{{ time.format(new Date(c.request_time)) }}</time></div>
          <div class="mc-head">
            <router-link :to="adminCallLink(c.request_id, c.request_time)" target="_blank" rel="noopener">{{ c.request_id }}</router-link>
            <router-link :to="adminEntriesLink(c.request_id)" target="_blank" rel="noopener">查分账</router-link>
          </div>
          <div class="mc-line">
            <template v-for="r in c.rows" :key="r.label">
              <span v-if="r !== c.cash && (r.spent || r.returned)">{{ r.label }} <Money :value="r.spent" trim /> · 已退 <Money :value="r.returned" trim /></span>
            </template>
          </div>
          <span v-if="c.reason" class="mc-reason">{{ reasonLabel(c.reason) }}</span>
          <b v-else>净现金 <Money :value="c.cash.net" trim /></b>
        </article>
        <a-pagination v-if="calls.total > calls.page_size" simple :current="calls.page" :page-size="calls.page_size"
          :total="calls.total" @change="page => load(detail, page)" />
      </template>
      <template v-else-if="report && selected && amounts">
        <div class="mc-pair">
          <button v-for="o in options" :key="o.key" type="button" :aria-pressed="owner === o.key" @click="owner = o.key">
            <span>{{ label[o.key] }}净现金</span>
            <strong><Money :value="o.net" trim /></strong>
            占比 {{ formatPercent(o.share) }}
          </button>
        </div>
        <div class="mc-head">
          <b>{{ label[owner] }} · {{ formatNumber(selected.calls) }} 笔扣费</b>
          <a-link v-if="selected.calls" @click="load(owner)">逐笔核对<icon-right /></a-link>
        </div>
        <a-empty v-if="!selected.calls" :description="'这段时间没有计入的' + label[owner] + '扣费'" />
        <template v-else>
          <div class="mc-stats">
            <div>现金买家<b>{{ formatNumber(selected.cash_buyers) }} 人</b></div>
            <div>成交卖家<b>{{ formatNumber(selected.cash_sellers) }} 家</b></div>
            <div>跨日复购<b>{{ from === to ? '—' : formatNumber(selected.repeat_buyers) + ' 人' }}</b></div>
            <div>复购率<b>{{ formatPercent(repeatRate(selected, from, to)) }}</b></div>
          </div>
          <table>
            <thead><tr><th>资金来源</th><th>扣费</th><th>退回</th><th>净额</th></tr></thead>
            <tbody>
              <tr v-for="r in amounts.rows" :key="r.label" :class="{ 'mc-sum': r === amounts.cash }">
                <th scope="row">{{ r.label }}</th>
                <td data-label="扣费"><Money :value="r.spent" trim /></td>
                <td data-label="退回"><Money :value="r.returned" trim /></td>
                <td data-label="净额"><Money :value="r.net" trim /></td>
              </tr>
            </tbody>
          </table>
          <p v-if="amounts.transferRatio !== null">净现金中，{{ formatPercent(amounts.transferRatio) }} 来自卖出收入转入余额后的消费。</p>
        </template>
        <div v-if="excluded" class="mc-excluded">
          <div class="mc-head">
            <b>未计入两类统计 · {{ formatNumber(excluded) }} 笔，原扣费 <Money :value="report.excluded_gross_micros" trim /></b>
            <a-link @click="load('excluded')">查看原因<icon-right /></a-link>
          </div>
          <div class="mc-line"><span v-for="(n, reason) in report.excluded" :key="reason">{{ reasonLabel(reason) }} {{ n }}</span></div>
        </div>
        <p>按请求日归集扣费和后续退回。现金买家与卖家只计有净现金成交的账号，至少两天有净现金消费才算复购。<template v-if="from === to">请扩大日期范围查看复购。</template></p>
        <p>按卖家当前自营标记分类。总览成交额含赠金、未扣退款，汇总可能滞后。实际收款请核对结算记录。</p>
      </template>
    </div>
  </a-drawer>
</template>

<style scoped>
.mc { font-size: 13px; line-height: 1.6; color: var(--st-text-2); overflow-wrap: anywhere; }
.mc b, .mc th { color: var(--color-text-1); font-weight: 500; }
.mc a { color: var(--st-primary); }
.mc p { margin: 12px 0; }
.mc :deep(.st-money) { white-space: normal; }
.mc-head, .mc-line { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 16px; }
.mc-head { justify-content: space-between; margin-bottom: 10px; }
.mc-pair, .mc-stats { display: grid; gap: 12px; grid-template-columns: repeat(2, minmax(0, 1fr)); }
.mc-pair { margin: 14px 0 20px; }
.mc-pair button { border: 1px solid var(--st-table-line); background: transparent; text-align: left; color: inherit; padding: 14px; border-radius: 8px; cursor: pointer; }
.mc-pair button[aria-pressed=true] { background: rgb(var(--primary-1)); border-color: var(--st-primary); color: var(--st-primary); }
.mc-pair strong, .mc-stats b { display: block; font-weight: 500; margin: 4px 0; font-size: 20px; }
.mc-stats { grid-template-columns: repeat(4, minmax(0, 1fr)); margin: 16px 0; }
.mc-stats b { font-size: 17px; }
.mc table { width: 100%; border-collapse: collapse; table-layout: fixed; }
.mc td, .mc th { text-align: right; padding: 10px 6px; border-bottom: 1px solid var(--st-table-line); }
.mc th:first-child { width: 16%; text-align: left; }
.mc-sum, .mc-excluded { background: var(--color-fill-1); }
.mc-sum td { font-weight: 500; color: var(--color-text-1); }
.mc-excluded { border-radius: 8px; padding: 12px; margin: 16px 0; }
.mc-excluded .mc-head { margin-bottom: 4px; }
.mc-call { padding: 14px 0; border-top: 1px solid var(--st-table-line); }
.mc-call .mc-head { margin-bottom: 4px; }
.mc-reason { color: rgb(var(--orange-7)); }
@media (max-width: 560px) {
  .mc-stats { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .mc-pair strong { font-size: 17px; }
  .mc table, .mc tbody { display: block; }
  .mc thead { display: none; }
  .mc tr { display: grid; grid-template-columns: repeat(3, minmax(0,1fr)); gap: 4px; padding: 9px 4px; border-top: 1px solid var(--st-table-line); }
  .mc td, .mc th { padding: 0; text-align: left; border: none; }
  .mc th:first-child { width: auto; grid-column: 1 / -1; }
  .mc td::before { content: attr(data-label); display: block; font-size: 12px; color: var(--st-text-3); }
}
</style>
