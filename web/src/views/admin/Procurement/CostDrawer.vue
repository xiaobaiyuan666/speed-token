<script setup lang="ts">
import { onMounted, onUnmounted, ref } from 'vue'
import { getPurchaseCosts, type PurchaseCosts, type PurchaseFocus } from '@/api/admin/procurement'
import { adminCallLink } from '@/utils/trade-links'
import { formatTime } from '@/utils/format'
import Money from '@/components/Money.vue'
import { errMsg } from '../admin2/helpers'
import { purchaseDifferences, purchaseStatus } from './costs'

const props = defineProps<{ order: string; orderNo: string; focus?: PurchaseFocus | null }>()
defineEmits<{ close: []; ledger: [] }>()
const data = ref<PurchaseCosts>()
const error = ref('')
const controller = new AbortController()
onUnmounted(() => controller.abort())
async function load() {
  if (props.focus === null) {
    error.value = '调用定位参数不完整，请从逐笔成交重新进入。'
    return
  }
  error.value = ''
  try {
    data.value = await getPurchaseCosts(props.order, props.focus, { silent: true, signal: controller.signal })
  } catch (e) {
    error.value = errMsg(e)
  }
}
onMounted(load)
</script>

<template>
  <a-drawer :visible="true" width="min(560px, 100vw)" title="核对采购成本" :footer="false" @cancel="$emit('close')">
    <div class="costs">
      <strong>{{ orderNo }}</strong>
      <a-alert v-if="error" type="error">
        {{ error }} <a-link v-if="focus !== null" @click="load">重试</a-link>
      </a-alert>
      <a-skeleton v-else-if="!data" animation><a-skeleton-line :rows="5" /></a-skeleton>
      <template v-else>
        <div v-if="data.focus" class="costs__focus">
          <b>本次调用 · {{ data.focus.model_code }}</b>
          <div>
            <router-link :to="adminCallLink(data.focus.request_id, data.focus.request_time)" target="_blank" rel="noopener">{{ data.focus.request_id }}</router-link>
            · {{ formatTime(data.focus.request_time) }}
          </div>
          <div>买家原扣款 <Money :value="data.focus.gross_micros" detail />　采购成本 <Money v-if="data.focus.cost_micros != null" :value="data.focus.cost_micros" detail /><span v-else class="costs__warning">缺失</span></div>
        </div>
        <div class="costs__head">
          <b>整单累计 · {{ data.records }} 笔调用</b>
          <span :class="{ 'costs__warning': purchaseStatus(data) === '待核查' }">{{ purchaseStatus(data) }}</span>
        </div>
        <div v-if="data.missing_cost_records || data.service_fee_records" class="costs__warning" role="status">
          <div v-if="data.missing_cost_records">{{ data.missing_cost_records }} 笔已计费用量缺少采购成本，未计入合计。</div>
          <div v-if="data.service_fee_records">{{ data.service_fee_records }} 笔采购调用出现非零平台服务费。</div>
        </div>
        <div v-for="row in purchaseDifferences(data)" :key="row.label" class="costs__row">
          <strong>{{ row.label }}</strong>
          <span>{{ row.source }} <Money :value="row.recorded" trim /></span>
          <span>台账 <Money :value="row.ledger" trim /></span>
          <small v-if="row.delta" class="costs__warning">{{ row.source }}与台账相差 <Money :value="row.delta" trim signed /></small>
        </div>
        <div class="costs__parts">
          <b>采购台账成本构成</b>
          <div><span>预付抵扣</span><Money :value="data.prepaid_micros" trim /></div>
          <div><span>新增应付</span><Money :value="data.payable_micros" trim /></div>
          <div><span>预付用完后的穿透应付</span><Money :value="data.overshoot_micros" trim /></div>
          <div><strong>合计</strong><Money :value="data.ledger_cost_micros" trim /></div>
        </div>
        <p>采购成本按入账时的采购价累计。每批调用合并抵扣预付或新增应付，结清应付只影响余额。供应商款项按采购单核对，第三方卖家的分账另查。</p>
        <a-link @click="$emit('ledger')">查看预付与应付台账 ›</a-link>
      </template>
    </div>
  </a-drawer>
</template>

<style scoped>
.costs { display: grid; gap: 14px; font-size: 14px; line-height: 1.6; overflow-wrap: anywhere; }
.costs__focus, .costs__parts { padding: 12px; background: var(--st-bg-page); border-radius: 6px; }
.costs a { color: var(--st-primary); }
.costs__head, .costs__parts div { display: flex; gap: 8px; justify-content: space-between; flex-wrap: wrap; }
.costs__parts div { margin-top: 5px; }
.costs__row { display: grid; grid-template-columns: 1fr 1.5fr 1.5fr; gap: 4px 10px; border-bottom: 1px solid var(--st-card-line); padding-bottom: 10px; }
.costs__warning { color: rgb(var(--danger-6)); }
.costs__row small { grid-column: 1 / -1; }
.costs p { margin: 0; color: var(--st-text-3); font-size: 13px; }
@media (max-width: 520px) {
  .costs__row { grid-template-columns: 1fr; }
}
</style>
