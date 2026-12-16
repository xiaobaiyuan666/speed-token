<script setup lang="ts">
import { computed, ref } from 'vue'
import { getGiftFlow, type GiftFlow } from '@/api/admin/overview'
import GiftReviewList from './GiftReviewList.vue'
import Money from '@/components/Money.vue'
import { formatNumber } from '@/utils/format'

const visible = ref(false)
const days = ref<7 | 30>(7)
const group = ref<'models' | 'days' | 'review'>('models')
const review = ref(false)
const loading = ref(false)
const failed = ref(false)
const report = ref<GiftFlow>()
const rows = computed(() => {
  if (group.value === 'review') return []
  const all = report.value?.[group.value] ?? []
  return review.value ? all.filter(row => row.review_calls > 0) : all
})
let request = 0

async function load() {
  const id = ++request
  loading.value = true
  failed.value = false
  report.value = undefined
  review.value = false
  try {
    const result = await getGiftFlow(days.value)
    if (id === request) {
      if (!result.total.review_calls && group.value === 'review') group.value = 'models'
      report.value = result
    }
  } catch {
    if (id === request) failed.value = true
  } finally {
    if (id === request) loading.value = false
  }
}
function open() {
  visible.value = true
  load()
}
</script>

<template>
  <a-button type="text" size="small" @click="open">查看赠金流向</a-button>
  <a-drawer v-model:visible="visible" title="赠金流向" width="min(760px, 100vw)" :mask-closable="false" :footer="false" unmount-on-close>
    <div class="gift-tools">
      <a-radio-group v-model="days" type="button" @change="load">
        <a-radio :value="7">近 7 天</a-radio><a-radio :value="30">近 30 天</a-radio>
      </a-radio-group>
      <a-button :loading="loading" @click="load">{{ failed ? '重试' : '刷新' }}</a-button>
    </div>
    <p class="gift-note">按北京时间统计所有买家的体验额度和活动赠金。仅计退回赠送余额的退款，归到原请求日。总览按领取体验额度的人群统计，两处金额可能不同。</p>
    <a-spin :loading="loading" style="width: 100%">
      <a-alert v-if="failed" type="error">赠金流向加载失败，请重试。</a-alert>
      <template v-if="report">
        <div class="gift-summary">
          <div>净消耗<strong><Money :value="report.total.net_micros" trim /></strong></div>
          <div>抵扣<strong><Money :value="report.total.spent_micros" trim /></strong></div>
          <div>已退回<strong><Money :value="report.total.returned_micros" trim /></strong></div>
        </div>
        <p class="gift-note">{{ report.from }} 至 {{ report.to }} · {{ formatNumber(report.total.buyers) }} 位买家 · {{ formatNumber(report.total.calls) }} 笔抵扣</p>
        <a-empty v-if="!report.total.calls" description="这段时间没有使用赠金的请求" />
        <template v-else>
          <a-alert v-if="report.total.review_calls" type="warning" class="gift-warning">
            {{ report.total.review_calls }} 笔需核对。请在「待核对」查看原因和对应请求。
          </a-alert>
          <div class="gift-tools">
            <a-radio-group v-model="group" type="button">
              <a-radio value="models">按模型</a-radio><a-radio value="days">按日期</a-radio>
              <a-radio v-if="report.total.review_calls" value="review">待核对</a-radio>
            </a-radio-group>
            <a-checkbox v-if="report.total.review_calls && group !== 'review'" v-model="review">仅看含待核对记录的分组</a-checkbox>
          </div>
          <GiftReviewList v-if="group === 'review'" :days="days" />
          <table v-else class="gift-table">
            <thead><tr><th>{{ group === 'models' ? '模型' : '日期' }}</th><th>买家</th><th>笔数</th><th>抵扣</th><th>已退回</th><th>净消耗</th><th>待核对</th></tr></thead>
            <tbody>
              <tr v-for="row in rows" :key="row.label">
                <th scope="row">{{ row.label }}</th>
                <td data-label="买家">{{ formatNumber(row.buyers) }}</td>
                <td data-label="笔数">{{ formatNumber(row.calls) }}</td>
                <td data-label="抵扣"><Money :value="row.spent_micros" trim /></td>
                <td data-label="已退回"><Money :value="row.returned_micros" trim /></td>
                <td data-label="净消耗"><Money :value="row.net_micros" trim /></td>
                <td data-label="待核对" :class="{ 'gift-flag': row.review_calls }">{{ formatNumber(row.review_calls) }}</td>
              </tr>
            </tbody>
          </table>
        </template>
      </template>
    </a-spin>
  </a-drawer>
</template>

<style scoped>
.gift-tools { display: flex; flex-wrap: wrap; gap: 12px; justify-content: space-between; align-items: center; }
.gift-note { color: var(--st-text-2); margin: 12px 0 18px; line-height: 1.65; font-size: 13px; }
.gift-summary :deep(.st-money), .gift-table :deep(.st-money) { white-space: normal; overflow-wrap: anywhere; }
.gift-summary { display: flex; flex-wrap: wrap; gap: 18px; padding: 16px; background: var(--color-fill-1); border-radius: 8px; }
.gift-summary > div { flex: 1 1 120px; color: var(--st-text-2); }
.gift-summary strong { display: block; margin-top: 6px; color: var(--color-text-1); font-size: 18px; font-weight: 500; }
.gift-warning { margin-bottom: 16px; }
.gift-table { width: 100%; border-collapse: collapse; margin-top: 14px; font-size: 13px; font-variant-numeric: tabular-nums; }
.gift-table th, .gift-table td { text-align: right; padding: 11px 5px; border-bottom: 1px solid var(--st-table-line); }
.gift-table th { font-weight: 500; }
.gift-table th:first-child { text-align: left; overflow-wrap: anywhere; }
.gift-flag { color: rgb(var(--orange-7)); font-weight: 600; }
@media (max-width: 760px) {
  .gift-table, .gift-table tbody { display: block; }
  .gift-table thead { display: none; }
  .gift-table tr { display: grid; grid-template-columns: repeat(auto-fit, minmax(108px, 1fr)); gap: 12px; padding: 14px 0; border-top: 1px solid var(--st-table-line); }
  .gift-table th, .gift-table td { padding: 0; border-bottom: 0; text-align: left; }
  .gift-table th { grid-column: 1 / -1; }
  .gift-table td::before { display: block; content: attr(data-label); margin-bottom: 3px; color: var(--st-text-3); font-size: 12px; }
}
</style>
