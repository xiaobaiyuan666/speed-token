<script setup lang="ts">
import { computed } from 'vue'
import type { GradeBadge, SellerRecord } from '@/api/trust'
import { formatNumber, formatTime } from '@/utils/format'
import { ppmPct } from '@/utils/trust'
import { afterSaleText } from './record'

const props = defineProps<{ record?: SellerRecord | null; grade?: GradeBadge }>()
const rates = computed(() => [
  { label: '请求成功率', rate: props.record?.success },
  { label: '计量一致率', rate: props.record?.metering },
  { label: '抽检通过率', rate: props.record?.sampling },
])
</script>

<template>
  <section class="sr">
    <header>
      <b>卖家整体表现</b>
      <span v-if="record">近 {{ record.window_days }} 天<template v-if="grade?.computed_at"> · {{ formatTime(grade.computed_at, 'MM-DD HH:mm') }} 评定</template></span>
    </header>
    <template v-if="record">
      <div class="sr__rates">
        <div v-for="{ label, rate } in rates" :key="label">
          <span>{{ label }}</span>
          <strong :class="{ muted: rate?.ppm == null }">{{ rate?.ppm != null ? ppmPct(rate.ppm) : rate ? '样本不足' : '暂无统计' }}</strong>
          <small v-if="rate">{{ formatNumber(rate.n) }} 次</small>
        </div>
      </div>
      <div class="sr__cases"><span>售后争议</span><b>{{ afterSaleText(record.disputes) }}</b></div>
      <p v-if="record.disputes?.upheld != null">按卖家全部报价统计，部分或全额退款的结案计为成立。</p>
    </template>
    <p v-else>暂无公开评定数据，可在可信报告里查看挂牌的验真记录。</p>
  </section>
</template>

<style scoped>
.sr { font-size: 13px; color: var(--st-text-1); }
.sr header, .sr__cases { display: flex; flex-wrap: wrap; align-items: baseline; justify-content: space-between; gap: 5px 12px; }
.sr header b { font-size: 15px; }
.sr header span, small, p { font-size: 12px; color: var(--st-text-3); }
.sr__rates { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); margin: 13px 0; gap: 4px; }
.sr__rates div { display: flex; flex-direction: column; gap: 4px; }
.sr__rates span, .sr__cases span { color: var(--st-text-2); }
strong { font-size: 17px; font-weight: 600; font-variant-numeric: tabular-nums; }
.muted { font-size: 13px; font-weight: 400; line-height: 22px; color: var(--st-text-3); }
.sr__cases { justify-content: flex-start; }
.sr__cases b { font-weight: 500; }
p { margin: 7px 0 0; line-height: 1.6; }
@media(max-width: 420px) { .sr__rates { font-size: 12px; } }
</style>
