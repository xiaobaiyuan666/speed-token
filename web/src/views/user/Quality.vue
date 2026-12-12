<script setup lang="ts">
/**
 * 质量报告：质量概况、验真与抽检、卖出明细。
 * 路由参数：tab=overview|verify|logs；listing_id、from、to（收入流水下钻用）。
 */
import { computed, onMounted, ref, watch } from 'vue'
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
const tab = ref<TabKey>((['overview', 'verify', 'logs'] as const).includes(q('tab') as TabKey) ? (q('tab') as TabKey) : 'overview')
const listingId = ref<string | undefined>(q('listing_id'))
const from = ref<string | undefined>(q('from'))
const to = ref<string | undefined>(q('to'))

watch(
  () => route.query,
  () => {
    const t = q('tab') as TabKey | undefined
    if (t && t !== tab.value && ['overview', 'verify', 'logs'].includes(t)) tab.value = t
    listingId.value = q('listing_id')
    from.value = q('from')
    to.value = q('to')
  },
)
watch(tab, (t) => {
  if (q('tab') !== t) void router.replace({ query: { ...route.query, tab: t } })
})

const loading = ref(false)
const error = ref('')
const data = ref<QualityResp | null>(null)
const listings = computed(() => data.value?.items ?? [])

async function load() {
  loading.value = true
  error.value = ''
  try {
    data.value = await getQuality({ silent: true })
  } catch (e) {
    error.value = errMsg(e, '质量报告加载失败')
  } finally {
    loading.value = false
  }
}

function goto(t: 'verify' | 'logs', id: string) {
  void router.replace({ query: { tab: t, listing_id: id } })
}

onMounted(load)
</script>

<template>
  <div class="st-page">
    <PageHeader title="质量报告" description="看各挂牌的成功率、延迟、计量偏差、验真与抽检记录，按挂牌查逐笔卖出明细（不含买家身份和正文）。">
      <template #extra>
        <span v-if="data" class="ql-time">数据更新于 {{ formatTime(data.computed_at, 'MM-DD HH:mm') }}</span>
      </template>
    </PageHeader>
    <div class="st-card">
      <a-tabs v-model:active-key="tab" lazy-load>
        <a-tab-pane key="overview" title="质量概况">
          <OverviewTab :data="data" :loading="loading" :error="error" @reload="load" @goto="goto" />
        </a-tab-pane>
        <a-tab-pane key="verify" title="验真与抽检">
          <VerifyTab :listings="listings" :listing-id="tab === 'verify' ? listingId : undefined" />
        </a-tab-pane>
        <a-tab-pane key="logs" title="卖出明细">
          <LogsTab :listings="listings" :from="from" :to="to" :listing-id="tab === 'logs' ? listingId : undefined" />
        </a-tab-pane>
      </a-tabs>
    </div>
  </div>
</template>

<style scoped>
.ql-time { font-size: 12px; color: var(--st-text-3); }
</style>
