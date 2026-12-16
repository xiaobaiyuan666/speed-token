<script setup lang="ts">
/**
 * 成交明细沿用原质量报告的地址，单独归在「成交与结算」。
 * 收入流水和失败分布分别带入日期范围、报告截止时刻，争议联查保留原单号。
 */
import { computed, onUnmounted, ref, watch } from 'vue'
import { useSessionStore } from '@/stores/session'
import { useRoute, useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import { getQuality, type QualityResp } from '@/api/console/sell-reports'
import { formatTime } from '@/utils/format'
import OverviewTab from './Quality/OverviewTab.vue'
import VerifyTab from './Quality/VerifyTab.vue'
import LogsTab from './Quality/LogsTab.vue'
import { errMsg } from './Statements/helpers'

type TabKey = 'overview' | 'verify' | 'logs'
const route = useRoute()
const router = useRouter()

const q = (k: string) => (typeof route.query[k] === 'string' ? (route.query[k] as string) : undefined)
const tab = computed<TabKey>({
  get() {
    const t = q('tab')
    return t === 'verify' || t === 'logs' ? t : 'overview'
  },
  set(t) {
    if (t !== tab.value) void router.replace({ query: { ...route.query, tab: t } })
  },
})
const listingId = computed(() => q('listing_id'))

const loading = ref(false)
const error = ref('')
const data = ref<QualityResp | null>(null)
const listings = computed(() => data.value?.items ?? [])

const session = useSessionStore()
let request: AbortController | undefined
async function load() {
  request?.abort()
  const run = request = new AbortController()
  loading.value = true
  error.value = ''
  try {
    const result = await getQuality({ silent: true, signal: run.signal })
    if (!run.signal.aborted) data.value = result
  } catch (e) {
    if (!run.signal.aborted) error.value = errMsg(e, '质量报告加载失败')
  } finally {
    if (!run.signal.aborted) loading.value = false
  }
}

watch(() => session.account?.id, () => {
  data.value = null
  void load()
}, { immediate: true })
onUnmounted(() => request?.abort())
</script>

<template>
  <div class="st-page">
    <PageHeader v-if="tab === 'logs'" no-breadcrumb title="成交明细" description="按调用开始时间查询。打开逐笔对账，可查退款、应结变动与结算去向。" />
    <PageHeader v-else title="质量报告">
      <template #extra>
        <span v-if="data" class="ql-time">数据更新于 {{ formatTime(data.computed_at, 'MM-DD HH:mm') }}</span>
      </template>
    </PageHeader>
    <div class="st-card">
      <LogsTab v-if="tab === 'logs'" :key="session.account?.id" :listings="listings" :from="q('from')" :to="q('to')"
        :listing-id="listingId" :failed-at="q('failed_at')" :hour-until="q('hour_until')" :analytics-days="q('analytics_days')" />
      <a-tabs v-else :key="session.account?.id" v-model:active-key="tab" lazy-load>
        <a-tab-pane key="overview" title="质量概况">
          <OverviewTab :data="data" :listing-id="listingId" :loading="loading" :error="error" @reload="load" />
        </a-tab-pane>
        <a-tab-pane key="verify" title="验真与抽检">
          <VerifyTab v-if="tab === 'verify'" :listings="listings" :listing-id="listingId" />
        </a-tab-pane>
      </a-tabs>
    </div>
  </div>
</template>

<style scoped>
.ql-time { font-size: 12px; color: var(--st-text-3); }
</style>
