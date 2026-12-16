<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import type { PayoutHistoryItem } from '@/api/generated/settlement'
import type { RequestOptions } from '@/api/http'
import type { Page } from '@/api/types'
import { formatTime } from '@/utils/format'
import { payoutBasis, payoutChannel, payoutEvent, payoutNext, payoutSummary, type PayoutEvidence } from '@/utils/payout-evidence'
import StatusTag from './StatusTag.vue'

const props = defineProps<{
  account: PayoutEvidence
  finance?: boolean
  history: (id: string, page: number, opts?: RequestOptions) => Promise<Page<PayoutHistoryItem>>
}>()

const visible = ref(false)
const page = ref(1)
const historyPage = ref<Page<PayoutHistoryItem>>()
const failed = ref(false)
const loading = ref(false)
const next = computed(() => payoutNext(props.account, props.finance))
const events = computed(() => historyPage.value?.items.map((item) => ({ ...payoutEvent(item), time: item.occurred_at })))
const retry = ref(0)

// 只有打开时查询，翻页或资料更新时丢弃旧响应。
watch(() => [visible.value, props.account.id, props.account.changed_at, props.account.status, page.value, retry.value], async (_, __, onCleanup) => {
  if (!visible.value) return
  const ctl = new AbortController()
  onCleanup(() => ctl.abort())
  failed.value = false
  loading.value = true
  try {
    const result = await props.history(props.account.id, page.value, { silent: true, signal: ctl.signal })
    if (!ctl.signal.aborted) historyPage.value = result
  } catch {
    if (!ctl.signal.aborted) failed.value = true
  } finally {
    if (!ctl.signal.aborted) loading.value = false
  }
})
</script>

<template>
  <div class="evidence">
    <div class="muted">{{ payoutSummary(account) }}</div>
    <a-link @click="page = 1; visible = true">核验记录</a-link>
  </div>
  <a-drawer v-model:visible="visible" :width="500" :footer="false" unmount-on-close :title="'收款账户核验 · 尾号 ' + account.account_no_tail">
    <a-descriptions :column="1" size="small" bordered>
      <a-descriptions-item label="账户状态"><StatusTag kind="payoutAccount" :value="account.status" /></a-descriptions-item>
      <a-descriptions-item label="资料更新">{{ formatTime(account.changed_at) }}</a-descriptions-item>
      <a-descriptions-item label="渠道结果">
        {{ payoutChannel(account.channel_source, account.channel_outcome, account.channel_note === '核验渠道超时') }}
        <div v-if="account.channel_checked_at" class="muted">{{ formatTime(account.channel_checked_at) }}</div>
      </a-descriptions-item>
      <a-descriptions-item v-if="account.status.toLowerCase() !== 'pending'" label="核验依据">
        {{ payoutBasis(account.verify_method, account.channel_source) }}
        <div v-if="account.verified_at" class="muted">{{ formatTime(account.verified_at) }}</div>
      </a-descriptions-item>
      <a-descriptions-item v-if="account.in_cooldown" label="冷却期">至 {{ formatTime(account.cooldown_until) }}，期间不能发起结算</a-descriptions-item>
    </a-descriptions>
    <a-alert v-if="next" class="guidance">{{ next }}</a-alert>
    <h4>处理记录</h4>
    <a-spin v-if="loading" />
    <div v-else-if="failed" class="muted">记录加载失败 <a-link @click="retry++">重试</a-link></div>
    <div v-else-if="!events?.length" class="muted">暂无处理记录</div>
    <template v-else>
      <div v-for="(entry, index) in events" :key="index" class="entry">
        <div class="line"><strong>{{ entry.title }}</strong><span class="muted">{{ formatTime(entry.time) }}</span></div>
        <div v-if="entry.detail" class="muted">{{ entry.detail }}</div>
      </div>
    </template>
    <a-pagination v-if="historyPage && historyPage.total > historyPage.page_size" v-model:current="page"
      :page-size="historyPage.page_size" :total="historyPage.total" :disabled="loading" simple />
  </a-drawer>
</template>

<style scoped>
.evidence { margin-top: 4px; line-height: 1.5; }
.evidence :deep(.arco-link) { padding: 0; font-size: 12px; }
.muted { color: var(--st-text-3); font-size: 12px; line-height: 1.6; }
.guidance { margin-top: 12px; }
.entry { padding: 10px 0; border-top: 1px solid var(--color-border-2); line-height: 1.7; }
.line { display: flex; gap: 2px 8px; justify-content: space-between; flex-wrap: wrap; }
</style>
