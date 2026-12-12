<script setup lang="ts">
/**
 * 卖家概览「卖出回报」（与买家总览「成交回报」对称）。
 * 每条两行：时间、模型、挂牌短码、平台验真 / 失败标记；Token、成交额、卖家收入（本笔，已扣平台服务费）。
 * 每 10 秒取最新 8 条（/sell/logs?light=1，不含买家身份）；后台暂停；新到的高亮。点「全部」进质量报告的卖出明细。
 */
import { useRouter } from 'vue-router'
import Money from '@/components/Money.vue'
import EmptyState from '@/components/EmptyState.vue'
import Term from '@/components/Term.vue'
import { usePolledFeed } from '@/composables/polled-feed'
import { getSellFeed, type SellLog } from '@/api/console/sell-reports'
import { formatTime, formatTokens } from '@/utils/format'
import { errText } from '../Wallet/helpers'

const router = useRouter()
const { rows, loading, error, fresh, pull } = usePolledFeed(
  async () => (await getSellFeed(8, { silent: true })).items,
  (r: SellLog) => r.id,
  10_000,
  errText,
)

const isProbe = (r: SellLog) => r.billing_state === 'probe'
const failed = (r: SellLog) => r.billing_state === 'failed' || r.billing_state === 'blocked'
</script>

<template>
  <div class="st-card sf">
    <div class="sf__head">
      <h3 class="st-section-title sf__title">实时成交 <span class="sf__live" aria-hidden="true"><i /></span></h3>
      <a-link class="sf__all" @click="router.push({ path: '/sell/quality', query: { tab: 'logs' } })">全部 &gt;</a-link>
    </div>
    <a-alert v-if="error" type="error">{{ error }} <a-link @click="pull">重试</a-link></a-alert>
    <a-spin v-else :loading="loading" class="sf__body">
      <EmptyState v-if="!rows.length && !loading" compact title="暂无成交记录" />
      <ul v-else class="sf__list">
        <li v-for="r in rows" :key="r.id" class="sf__row" :class="{ 'is-fresh': fresh.has(r.id), 'is-bad': failed(r) }">
          <div class="sf__line">
            <span class="sf__time st-num">{{ formatTime(r.request_time, 'HH:mm:ss') }}</span>
            <span class="sf__model">{{ r.model_code }}</span>
            <span v-if="r.listing_short_code" class="sf__code st-num">{{ r.listing_short_code }}</span>
            <a-tag v-if="isProbe(r)" size="small" class="st-tag st-tag--gray"><Term k="验真" audience="seller">平台验真</Term></a-tag>
            <span v-if="failed(r)" class="sf__status">失败{{ r.status_code ? ' ' + r.status_code : '' }}，不计费</span>
          </div>
          <div v-if="!failed(r)" class="sf__line sf__line--sub">
            <span class="st-num">入 {{ formatTokens(r.input_tokens) }} / 出 {{ formatTokens(r.output_tokens) }}</span>
            <span class="sf__gross">成交 <Money :value="r.gross_micros" detail /></span>
            <span class="sf__net">卖家收入 <Money :value="r.seller_income_micros" detail /></span>
          </div>
        </li>
      </ul>
    </a-spin>
  </div>
</template>

<style scoped>
.sf { display: flex; flex-direction: column; min-width: 0; }
.sf__head { display: flex; align-items: baseline; gap: 12px; margin-bottom: 12px; }
.sf__title { margin-bottom: 0; display: inline-flex; align-items: center; gap: 8px; }
.sf__live { display: inline-flex; align-items: center; gap: 4px; font-size: 12px; font-weight: 400; color: var(--st-success); }
.sf__live i { width: 6px; height: 6px; border-radius: 50%; background: var(--st-success); animation: sf-pulse 2s ease-in-out infinite; }
@keyframes sf-pulse { 0%, 100% { opacity: 1; } 50% { opacity: 0.3; } }
.sf__all { margin-left: auto; }
.sf__body { display: block; }
.sf__list { list-style: none; margin: 0; padding: 0; }
.sf__row { padding: 8px; border-bottom: 1px solid var(--st-table-line); border-radius: 4px; transition: background-color 1s ease; }
.sf__row:last-child { border-bottom: 0; }
.sf__row.is-fresh { background: var(--st-primary-light, #ECF5FF); transition: none; }
.sf__line { display: flex; align-items: center; gap: 8px; min-width: 0; font-size: 13px; }
.sf__line--sub { margin-top: 2px; padding-left: 64px; font-size: 12px; color: var(--st-text-3); }
.sf__time { width: 56px; flex: none; color: var(--st-text-3); font-size: 12px; }
.sf__model { font-weight: 500; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.sf__code { color: var(--st-text-3); font-size: 12px; }
.sf__status { margin-left: auto; color: var(--st-danger); font-size: 12px; white-space: nowrap; }
.sf__gross { margin-left: auto; }
.sf__net { color: var(--st-success); white-space: nowrap; }
@media (max-width: 767px) {
  .sf__line--sub { padding-left: 0; flex-wrap: wrap; }
  .sf__time { width: auto; }
}
</style>
