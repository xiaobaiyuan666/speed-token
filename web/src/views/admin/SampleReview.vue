<script setup lang="ts">
import { computed, ref } from 'vue'
import { previewSamples, type SampleReport, type SampleWindow } from '@/api/admin/risk'
import { formatTime, formatTokens } from '@/utils/format'
import { sampleEffect } from './sampleReview'

const visible = ref(false)
const windowSize = ref<SampleWindow>('1h')
const loading = ref(false)
const error = ref(false)
const report = ref<SampleReport>()
const items = computed(() => report.value?.items.map((row) => ({ ...row, impact: sampleEffect(row) })) ?? [])
let request = 0

async function load() {
  const id = ++request
  loading.value = true
  error.value = false
  report.value = undefined
  try {
    const result = await previewSamples(windowSize.value)
    if (request === id) report.value = result
  } catch {
    if (request === id) error.value = true
  } finally {
    if (request === id) loading.value = false
  }
}

function open() {
  visible.value = true
  load()
}
</script>

<template>
  <a-button @click="open">行情样本试算</a-button>
  <a-drawer :mask-closable="false" v-model:visible="visible" title="行情样本试算" width="min(960px, 100vw)" :footer="false" unmount-on-close>
    <div class="sample-toolbar">
      <a-radio-group v-model="windowSize" type="button" :disabled="loading" @change="load">
        <a-radio value="1h">近 1 小时</a-radio>
        <a-radio value="24h">近 24 小时</a-radio>
      </a-radio-group>
      <a-button :loading="loading" @click="load">刷新</a-button>
    </div>
    <p class="sample-note">试算只统计能直接归属到第三方挂牌的对话请求。不会调整实际路由、行情或账单。</p>
    <a-spin :loading="loading" style="width: 100%">
      <a-alert v-if="error" type="error">试算未完成，可缩短时间范围后重试。</a-alert>
      <template v-if="report">
        <p class="sample-note">截至 {{ formatTime(report.until) }}，共 {{ report.total }} 个挂牌符合条件。<template v-if="report.total > 100">显示影响笔数最多的前 100 个。</template></p>
        <a-table :class="{ 'sample-grid': !!items.length }" row-key="listing_id" :data="items" :pagination="false" :scroll="{ x: 860 }" size="small">
          <template #columns>
            <a-table-column title="模型与挂牌" :width="190">
              <template #cell="{ record }"><span class="sample-id">{{ record.model_code }}@{{ record.short_code }}</span></template>
            </a-table-column>
            <a-table-column title="请求" data-index="requests" :width="72" />
            <a-table-column title="短回答" data-index="short_count" :width="74" />
            <a-table-column title="互买" data-index="reciprocal" :width="68" />
            <a-table-column title="合计去重" :width="88">
              <template #cell="{ record }">{{ record.impact.removed }}</template>
            </a-table-column>
            <a-table-column title="成功率" :width="160">
              <template #cell="{ record }"><span class="sample-value">{{ record.impact.before }} → {{ record.impact.after }}</span></template>
            </a-table-column>
            <a-table-column title="成交量（Token）" :width="164">
              <template #cell="{ record }"><span class="sample-value">{{ formatTokens(record.volume) }}</span> → <span class="sample-value">{{ formatTokens(record.impact.volume) }}</span></template>
            </a-table-column>
          </template>
          <template #empty><a-empty description="本时段没有符合条件的挂牌" /></template>
        </a-table>
        <div v-if="items.length" class="sample-cards">
          <article v-for="row in items" :key="row.listing_id">
            <strong class="sample-id">{{ row.model_code }}@{{ row.short_code }}</strong>
            <p class="sample-note">{{ row.requests }} 次请求中，短回答 {{ row.short_count }} 次，互买 {{ row.reciprocal }} 次，合计去重 {{ row.impact.removed }} 次。</p>
            <div>成功率 <span>{{ row.impact.before }} → {{ row.impact.after }}</span></div>
            <div>成交量 <span>{{ formatTokens(row.volume) }} → {{ formatTokens(row.impact.volume) }}</span></div>
          </article>
        </div>
        <ul class="sample-note">
          <li>同一买家在同一挂牌至少有 {{ report.min_samples }} 次成功调用，且超过一半的回答少于 5 个 Token 时，将这些短回答纳入试算。</li>
          <li>同一时段内两个账号互相购买对方的服务，双方成功调用计入互买。成交量仅减去互买部分。</li>
          <li>箭头右侧为剔除后的结果。已排除同组交易、全额冲正、429 和客户端断连，试算后没有样本时显示「—」。</li>
        </ul>
      </template>
    </a-spin>
  </a-drawer>
</template>

<style scoped>
.sample-toolbar { display: flex; justify-content: space-between; gap: 10px; flex-wrap: wrap; }
.sample-note { color: var(--st-text-2); line-height: 1.8; font-size: 13px; margin: 14px 0; }
ul.sample-note { padding-left: 18px; }
.sample-id { overflow-wrap: anywhere; }
.sample-value { white-space: nowrap; font-variant-numeric: tabular-nums; }
.sample-cards { display: none; }
@media (max-width: 720px) {
  .sample-grid { display: none; }
  .sample-cards { display: grid; gap: 12px; }
  .sample-cards article { padding: 14px; border: 1px solid var(--st-table-line); border-radius: 8px; }
  .sample-cards .sample-note { margin: 8px 0; }
  .sample-cards article div { display: flex; flex-wrap: wrap; justify-content: space-between; gap: 4px; font-size: 13px; line-height: 1.9; }
}
</style>
