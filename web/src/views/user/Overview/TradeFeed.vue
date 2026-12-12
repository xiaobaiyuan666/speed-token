<script setup lang="ts">
/**
 * 总览「成交回报」：替换原「最近调用」表。
 * 每条两行：时间、模型、卖家 + 来源标签、状态；Token、实付、较官方参考价省多少。
 * 每 10 秒拉一次最新 8 条（/buy/logs?light=1，不算总数）；页面切到后台时暂停，回到前台立刻补拉。新到的行高亮 1.2 秒。
 * 点行进用量明细看这条请求的详情（同原最近调用）。
 */
import { computed, watch } from 'vue'
import { usePolledFeed } from '@/composables/polled-feed'
import { useRouter } from 'vue-router'
import Money from '@/components/Money.vue'
import EmptyState from '@/components/EmptyState.vue'
import SourceTag from '@/components/SourceTag.vue'
import { getTradeFeed, type BuyStat, type RecentCall } from '@/api/console/overview'
import { formatNumber, formatPpm, formatTime, formatTokens, formatTokensShort } from '@/utils/format'
import { errText } from '../Wallet/helpers'
import { savingOf, savingPctText } from './trade'

const props = defineProps<{ today: BuyStat | null }>()
/** 把最近几笔告诉总览页（统计卡和走势按 5 分钟汇总，刚调用完还是 0，总览据此改写空状态） */
const emit = defineEmits<{ rows: [RecentCall[]] }>()

const ROWS = 8

const router = useRouter()
const { rows, loading, error, fresh, pull } = usePolledFeed(
  async () => (await getTradeFeed(ROWS, { silent: true })).items,
  (r: RecentCall) => r.request_id,
  10_000,
  errText,
)

watch(rows, (v) => emit('rows', v ?? []), { immediate: true })

function sellerOf(r: RecentCall): string {
  if (r.self_operated && !r.seller_name) return 'SpeedToken 自营'
  return r.seller_name || '—'
}
function statusOf(r: RecentCall): string {
  if (r.success) return ''
  if (r.billing_state === 'blocked') return `已拦截${r.status_code ? ' ' + r.status_code : ''}`
  return `失败${r.status_code ? ' ' + r.status_code : ''}`
}
function saveOf(r: RecentCall) {
  return r.success ? savingPctText(savingOf(r.ref_cost_micros ?? null, r.cost_micros)) : ''
}
function open(r: RecentCall) {
  router.push({ path: '/buy/usage', query: { request_id: r.request_id } })
}

const todayLine = computed(() => {
  const t = props.today
  if (!t) return ''
  return `今日 ${formatNumber(t.req_n)} 次 · 成功率 ${formatPpm(t.success_rate_ppm)} · ${formatTokensShort(t.total_tokens)} Token`
})
</script>

<template>
  <div class="st-card tf">
    <div class="tf__head">
      <h3 class="st-section-title tf__title">成交记录 <span class="tf__live"><i />实时</span></h3>
      <span class="tf__today">{{ todayLine }}</span>
      <a-link class="tf__all" @click="router.push('/buy/usage')">查看全部</a-link>
    </div>
    <a-alert v-if="error" type="error">{{ error }} <a-link @click="pull">重试</a-link></a-alert>
    <a-spin v-else :loading="loading" class="tf__body">
      <EmptyState v-if="!rows.length && !loading" compact title="暂无成交记录">
        <a-button type="primary" @click="router.push('/hall')">浏览模型</a-button>
      </EmptyState>
      <ul v-else class="tf__list">
        <li
          v-for="r in rows"
          :key="r.request_id"
          class="tf__row"
          :class="{ 'is-fresh': fresh.has(r.request_id), 'is-bad': !r.success }"
          tabindex="0"
          @click="open(r)"
          @keydown.enter="open(r)"
        >
          <div class="tf__line">
            <span class="tf__time st-num">{{ formatTime(r.request_time, 'HH:mm:ss') }}</span>
            <span class="tf__model">{{ r.model_code }}</span>
            <span class="tf__seller">{{ sellerOf(r) }}</span>
            <SourceTag :source="r.source_tag" :self-operated="r.self_operated" />
            <span v-if="statusOf(r)" class="tf__status">{{ statusOf(r) }}</span>
          </div>
          <div class="tf__line tf__line--sub">
            <span class="st-num">入 {{ formatTokens(r.input_tokens) }} / 出 {{ formatTokens(r.output_tokens) }}</span>
            <span class="tf__cost"><Money :value="r.cost_micros" detail /></span>
            <span v-if="saveOf(r)" class="tf__save" :class="{ 'is-more': saveOf(r).startsWith('多付') }">{{ saveOf(r) }}</span>
          </div>
        </li>
      </ul>
    </a-spin>
  </div>
</template>

<style scoped>
.tf { display: flex; flex-direction: column; min-width: 0; }
.tf__head { display: flex; align-items: baseline; gap: 12px; margin-bottom: 12px; flex-wrap: wrap; }
.tf__title { margin-bottom: 0; display: inline-flex; align-items: center; gap: 8px; }
.tf__live { display: inline-flex; align-items: center; gap: 4px; font-size: 12px; font-weight: 400; color: var(--st-success); }
.tf__live i { width: 6px; height: 6px; border-radius: 50%; background: var(--st-success); animation: tf-pulse 2s ease-in-out infinite; }
@keyframes tf-pulse { 0%, 100% { opacity: 1; } 50% { opacity: 0.3; } }
.tf__today { font-size: 12px; color: var(--st-text-3); }
.tf__all { margin-left: auto; }
.tf__body { display: block; }
.tf__list { list-style: none; margin: 0; padding: 0; }
.tf__row { padding: 8px 8px; border-bottom: 1px solid var(--st-table-line); cursor: pointer; border-radius: 4px; transition: background-color 1s ease; }
.tf__row:last-child { border-bottom: 0; }
.tf__row:hover, .tf__row:focus-visible { background: var(--st-fill-1, #F7F8FA); outline: none; }
.tf__row.is-fresh { background: var(--st-primary-light, #ECF5FF); transition: none; }
.tf__line { display: flex; align-items: center; gap: 8px; min-width: 0; font-size: 13px; }
.tf__line--sub { margin-top: 2px; padding-left: 64px; font-size: 12px; color: var(--st-text-3); }
.tf__time { width: 56px; flex: none; color: var(--st-text-3); font-size: 12px; }
.tf__model { font-weight: 500; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.tf__seller { color: var(--st-text-2); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.tf__status { margin-left: auto; color: var(--st-danger); font-size: 12px; white-space: nowrap; }
.tf__cost { margin-left: auto; color: var(--st-text-1); }
.tf__save { color: var(--st-success); white-space: nowrap; min-width: 52px; text-align: right; }
.tf__save.is-more { color: var(--st-warning); }
.tf__row.is-bad .tf__cost { color: var(--st-text-3); }
@media (max-width: 767px) {
  .tf__line--sub { padding-left: 0; }
  .tf__time { width: auto; }
}
</style>
