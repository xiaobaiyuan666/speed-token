<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, shallowRef } from 'vue'
import { getQuoteInterruptions } from '@/api/console/buyer-quotes'
import { formatMoneyTrim } from '@/utils/format'
import { beijingShort } from '@/utils/keyBudget'
import { buyerCallLink } from '@/utils/trade-links'
import { errText } from '../Wallet/helpers'
import { chargeAction, issueName } from './buyerQuotes'

const props = defineProps<{ listing: string }>()
const size = 5
const page = ref(1)
const loading = ref(false)
const error = ref('')
const info = shallowRef<Awaited<ReturnType<typeof getQuoteInterruptions>>>()
const rows = computed(() => {
  const snapshot = info.value
  return snapshot?.items.map(item => ({ item, status: chargeAction(item, Date.parse(snapshot.as_of)) })) ?? []
})
const controller = new AbortController()
onBeforeUnmount(() => controller.abort())
onMounted(() => load(1))

async function load(next: number) {
  if (loading.value) return
  loading.value = true
  error.value = ''
  const opts = { signal: controller.signal, silent: true }
  try {
    const result = await getQuoteInterruptions(props.listing, next, size, opts)
    if (next > 1 && !result.items.length) {
      info.value = await getQuoteInterruptions(props.listing, 1, size, opts)
      page.value = 1
    } else {
      info.value = result
      page.value = next
    }
  } catch (e) {
    if (!controller.signal.aborted) error.value = errText(e)
  } finally {
    loading.value = false
  }
}
</script>

<template>
  <section aria-label="中断扣费明细" class="bills">
    <a-alert v-if="error" type="warning">{{ error }} <a-link @click="load(page)">重试</a-link></a-alert>
    <a-spin v-else :loading="loading" class="bills__list">
      <div v-if="!info?.items.length && !loading">暂无中断扣费，请刷新常用报价。</div>
      <div v-for="{ item: it, status } in rows" :key="it.request_id" class="bills__row">
        <div>
          <strong>{{ beijingShort(it.request_time) }} · {{ issueName[it.outcome] }}</strong>
          <router-link :to="buyerCallLink(it.request_id, it.request_time)">查看原单</router-link>
        </div>
        <div>
          <span>原扣 {{ formatMoneyTrim(it.cost_micros) }}</span>
          <template v-if="it.returned_micros !== '0'">
            <span>已退 {{ formatMoneyTrim(it.returned_micros) }}</span>
            <span>净额 {{ formatMoneyTrim(it.net_micros) }}</span>
          </template>
        </div>
        <router-link v-if="it.dispute_id" :to="{ path: '/buy/disputes', query: { id: it.dispute_id } }">
          {{ status }} · 查看争议
        </router-link>
        <span v-else-if="it.can_check && it.dispute_deadline && status === '可核对'" class="bills__time">
          可核对 · 争议截止 {{ beijingShort(it.dispute_deadline) }}
        </span>
        <span v-else>{{ status }}</span>
      </div>
      <div v-if="info && info.total > size" class="bills__pages">
        <a-link :disabled="loading || page <= 1" @click="load(page - 1)">上一页</a-link>
        <span>{{ page }} / {{ Math.ceil(info.total / size) }}</span>
        <a-link :disabled="loading || page * size >= info.total" @click="load(page + 1)">下一页</a-link>
      </div>
    </a-spin>
    <small>中断包括客户端断开。可在原单查看计量和争议条件。</small>
  </section>
</template>

<style scoped>
.bills { margin-top: 6px; padding: 2px 12px 10px; border: 1px solid var(--st-table-line); border-radius: 8px; }
.bills__list { display: block; width: 100%; min-height: 36px; }
.bills__row { padding: 8px 0; }
.bills__row + .bills__row { border-top: 1px solid var(--st-table-line); }
.bills__row > div { display: flex; flex-wrap: wrap; gap: 0 12px; }
.bills__row strong { color: var(--st-text-1); font-weight: 500; }
.bills__row a { color: rgb(var(--primary-6)); text-decoration: none; }
.bills__row a:hover { text-decoration: underline; }
.bills__row div a { margin-left: auto; }
.bills__time { color: var(--st-warning); }
.bills__pages { display: flex; justify-content: center; align-items: center; gap: 10px; margin-bottom: 6px; }
.bills small { color: var(--st-text-3); font-size: 12px; }
</style>
