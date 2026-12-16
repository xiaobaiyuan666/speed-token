<script setup lang="ts">
/**
 * 卖家报价上方的「平台实测归纳」三张卡：价格最低、最稳定、响应最快，各带「选用」。
 * 评选口径见 picks.ts（可调用、纯净计费、质量正常；后两项还要近 7 天样本充足）。可调用挂牌不到 3 份时不显示。
 */
import UnitPrice from '@/components/UnitPrice.vue'
import type { QuoteRow } from '@/api/market'
import { formatLatency } from '@/utils/format'
import { sellerGroupLabel } from '@/utils/seller-group'
import { ppmPercent } from '../Hall/shared'
import { PICK_MIN_SAMPLES, pickTitle, aboveLowestText, pickBasis, pickSuccess, pickTtft, type SellerPick } from './picks'

defineProps<{ picks: SellerPick<QuoteRow>[]; filtered?: boolean; selected?: string | null; embed?: boolean }>()
const emit = defineEmits<{ buy: [shortCode: string]; inspect: [q: QuoteRow] }>()
</script>

<template>
  <div v-if="picks.length" class="sp">
    <div class="sp__head">
      {{ filtered ? '筛选结果对比' : '在售报价对比' }}
      <span class="sp__note">近 7 天 · 仅计可选、纯净计费、质量正常的报价。成功率与延迟各需至少 {{ PICK_MIN_SAMPLES }} 个样本，优先用买家请求。</span>
    </div>
    <div class="sp__grid">
      <div v-for="p in picks" :key="p.kind" class="sp__card" :class="{ on: p.row.short_code === selected }">
        <div class="sp__kind">{{ pickTitle(p) }}</div>
        <div class="sp__name" :title="sellerGroupLabel(p.row)">{{ sellerGroupLabel(p.row) }}</div>
        <div class="sp__main st-num">
          <template v-if="p.kind === 'lowest'">
            <UnitPrice :value="p.row.price_in_micros_per_m" bare /><template v-if="!embed"> / <UnitPrice :value="p.row.price_out_micros_per_m" bare /></template>
          </template>
          <template v-else-if="p.kind === 'stable'">成功率 {{ ppmPercent(pickSuccess(p.row)) }}</template>
          <template v-else>首字 {{ formatLatency(pickTtft(p.row)) }}</template>
        </div>
        <div class="sp__sub">
          <template v-if="p.kind === 'lowest'">{{ pickSuccess(p.row) == null ? '成功率样本不足' : '成功率 ' + ppmPercent(pickSuccess(p.row)) }}</template>
          <template v-else>{{ aboveLowestText(p.aboveLowestPpm) || '同时是价格最低' }}</template>
        </div>
        <div class="sp__actions">
          <a-link @click="emit('inspect', p.row)">{{ pickBasis(p) }} ›</a-link>
          <a-button size="mini" :type="p.row.short_code === selected ? 'primary' : 'outline'" @click="emit('buy', p.row.short_code)">选用</a-button>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.sp { margin-bottom: 14px; }
.sp__head { font-size: 13px; font-weight: 500; margin-bottom: 8px; }
.sp__note { margin-left: 8px; font-size: 12px; font-weight: 400; color: var(--st-text-3); }
.sp__grid { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 8px; }
.sp__card { border: 1px solid var(--st-table-line); border-radius: 6px; padding: 10px 12px; display: flex; flex-direction: column; gap: 2px; align-items: flex-start; min-width: 0; }
.sp__actions { display: flex; align-items: center; flex-wrap: wrap; justify-content: space-between; width: 100%; margin-top: auto; gap: 6px; }
.sp__actions :deep(.arco-link) { font-size: 12px; padding: 0; }
.sp__card.on { border-color: var(--st-primary-fill); background: var(--st-primary-light); }
.sp__kind { font-size: 12px; color: var(--st-text-3); }
.sp__name { max-width: 100%; font-weight: 500; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.sp__main { font-size: 13px; }
.sp__sub { font-size: 12px; color: var(--st-text-3); margin-bottom: 6px; }
@media (max-width: 640px) {
  .sp__grid { grid-template-columns: minmax(0, 1fr); }
  .sp__note { display: block; margin: 2px 0 0; }
}
</style>
