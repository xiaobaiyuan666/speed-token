<script setup lang="ts">
import { onMounted, ref } from 'vue'
import { getGiftReview, type GiftReviewRow } from '@/api/admin/overview'
import Money from '@/components/Money.vue'
import { searchTarget } from '@/utils/admin-search'

const props = defineProps<{ days: 7 | 30 }>()
const reasons: Record<GiftReviewRow['reasons'][number], string> = {
  seller: '卖家当前非自营',
  missing: '缺少原结算明细',
  parties: '买卖双方与结算明细不符',
  refund: '退回金额超出抵扣范围',
}
const bjTime = new Intl.DateTimeFormat('zh-CN', {
  timeZone: 'Asia/Shanghai', dateStyle: 'short', timeStyle: 'medium', hour12: false,
})
const items = ref<GiftReviewRow[]>([])
const cursor = ref<string>()
const busy = ref(false)
const failed = ref(false)
async function more() {
  if (busy.value) return
  busy.value = true
  failed.value = false
  try {
    const page = await getGiftReview(props.days, cursor.value)
    items.value.push(...page.items)
    cursor.value = page.next_cursor
  } catch {
    failed.value = true
  } finally {
    busy.value = false
  }
}
onMounted(more)
</script>

<template>
  <div class="gift-review">
    <p>按请求时间从近到远排列。点击请求 ID 查看调用记录，核对时请留意卖家身份变更。</p>
    <article v-for="row in items" :key="row.request_id + row.request_time">
      <div class="review-head">
        <b>{{ row.model_code }}</b>
        <time :datetime="row.request_time">{{ bjTime.format(new Date(row.request_time)) }}</time>
      </div>
      <router-link :to="searchTarget({ type: 'request', id: row.request_id, at: row.request_time })">{{ row.request_id }}</router-link>
      <div class="review-amount">
        <span>抵扣 <Money :value="row.spent_micros" trim /></span>
        <span>已退回 <Money :value="row.returned_micros" trim /></span>
      </div>
      <div class="review-reason">{{ row.reasons.map(code => reasons[code] ?? '请核对结算明细').join('、') }}</div>
    </article>
    <a-empty v-if="!busy && !failed && !items.length" description="当前没有待核对的请求" />
    <a-alert v-if="failed" type="error">待核对明细加载失败，请重试。</a-alert>
    <a-button v-if="cursor || failed || busy" :loading="busy" @click="more">{{ failed ? '重试' : '加载更多' }}</a-button>
  </div>
</template>

<style scoped>
.gift-review { font-size: 13px; line-height: 1.6; overflow-wrap: anywhere; }
.gift-review p, .gift-review time { color: var(--st-text-2); }
.gift-review article { display: grid; gap: 4px; padding: 14px 0; border-top: 1px solid var(--st-table-line); }
.gift-review b { font-weight: 500; }
.gift-review a { width: fit-content; color: var(--st-primary); }
.review-head, .review-amount { display: flex; flex-wrap: wrap; gap: 4px 16px; }
.review-head { justify-content: space-between; }
.review-reason { color: rgb(var(--orange-7)); }
.gift-review button { margin-top: 12px; }
</style>
