<script setup lang="ts">
import { computed, ref, shallowRef, watch } from 'vue'
import { useSessionStore } from '@/stores/session'
import { getChargeChecks, type ChargeCheck, type ChargeReport } from '@/api/console/usage'
import { beijingShort } from '@/utils/keyBudget'
import Money from '@/components/Money.vue'
import { checkLabels } from './chargeCheck'

const emit = defineEmits<{ review: [item: ChargeCheck] }>()
const session = useSessionStore()
const visible = ref(false)
const data = shallowRef<ChargeReport>()
const loading = ref(false)
const failed = ref(false)
const refresh = ref(0)
const after = ref<string[]>([])
function reset() {
  after.value = []
  refresh.value++
}
function nextBatch() {
  const tail = data.value?.items.at(-1)
  if (tail && data.value?.truncated) after.value = [...after.value, tail.request_id]
}
const page = ref(1)
const size = 6
const rows = computed(() => data.value?.items.slice((page.value - 1) * size, page.value * size) ?? [])

watch(() => session.account?.id, () => { visible.value = false }, { flush: 'sync' })
watch([visible, refresh, after], async ([open], _, cleanup) => {
  data.value = undefined
  if (!open) {
    if (after.value.length) after.value = []
    return
  }
  const controller = new AbortController()
  cleanup(() => controller.abort())
  failed.value = false
  loading.value = true
  page.value = 1
  try {
    const result = await getChargeChecks({ silent: true, signal: controller.signal }, after.value.at(-1))
    if (!controller.signal.aborted) data.value = result
  } catch {
    if (!controller.signal.aborted) failed.value = true
  } finally {
    if (!controller.signal.aborted) loading.value = false
  }
})

function review(item: ChargeCheck) {
  visible.value = false
  emit('review', item)
}
</script>

<template>
  <a-button @click="visible = true">核对扣费</a-button>
  <a-drawer v-model:visible="visible" title="核对扣费" width="min(620px, 100vw)" :footer="false" unmount-on-close>
    <section class="checks">
      <div class="checks__line">
        <b>{{ loading ? '正在核对扣费…' : failed ? '暂时无法继续核对，请刷新列表' : `${after.length ? '本批待核对' : '待核对'} · ${data?.items.length ?? 0}${data?.truncated ? '+' : ''} 笔` }}</b>
        <a-button size="small" :loading="loading" @click="reset">{{ failed ? '重试' : '刷新' }}</a-button>
      </div>
      <template v-if="data">
        <p>{{ beijingShort(data.from) }} 至 {{ beijingShort(data.as_of) }} · 全部 Key · 北京时间</p>
        <p>按结束时间列出争议期内、未发起过争议的扣费。中断前可能已有内容送达，请先核对账单。</p>
        <p v-if="data.truncated || after.length">按截止时间排序 · 第 {{ after.length + 1 }} 批 · 每批最多 100 笔</p>
        <a-empty v-if="!rows.length" description="这段时间没有发现需要核对的扣费" />
        <article v-for="item in rows" :key="item.request_id + item.request_time">
          <div class="checks__line">
            <b>{{ item.model_code }}</b>
            <Money :value="item.cost_micros" detail />
          </div>
          <div class="checks__line checks__meta">
            <span>{{ beijingShort(item.request_time) }} · 请求 {{ item.request_id.length > 10 ? '…' + item.request_id.slice(-8) : item.request_id }}</span>
            <span v-for="label in checkLabels(item)" :key="label" class="checks__label">{{ label }}</span>
          </div>
          <div>{{ item.detail }}</div>
          <div class="checks__line checks__action">
            <span>争议期至 {{ beijingShort(item.dispute_deadline) }}</span>
            <a-button type="outline" size="small" @click="review(item)">查看账单</a-button>
          </div>
        </article>
        <a-pagination v-if="data.items.length > size" v-model:current="page" :total="data.items.length" :page-size="size" simple size="small" />
        <div v-if="after.length || data.truncated" class="checks__line checks__action">
          <a-link v-if="after.length" @click="after = after.slice(0, -1)">上一批</a-link>
          <a-link v-if="data.truncated" @click="nextBatch">下一批</a-link>
        </div>
      </template>
    </section>
  </a-drawer>
</template>

<style scoped>
.checks { font-size: 13px; line-height: 1.65; color: var(--st-text-2); overflow-wrap: anywhere; }
.checks b { color: var(--st-text-1); font-size: 15px; }
.checks p { color: var(--st-text-3); margin: 6px 0; }
.checks article { margin-top: 14px; padding: 14px 0 0; border-top: 1px solid var(--st-table-line); }
.checks__line { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: center; gap: 6px 12px; }
.checks__action, .checks__meta { color: var(--st-text-3); font-size: 12px; margin-top: 8px; }
.checks__meta { justify-content: flex-start; margin: 5px 0; }
.checks__label { color: var(--st-primary); background: rgb(var(--primary-1)); border-radius: 4px; padding: 1px 6px; }
.checks :deep(.arco-pagination) { justify-content: center; margin-top: 16px; }
</style>
