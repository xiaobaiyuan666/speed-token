<script setup lang="ts">
/**
 * 退回全部可退余额（「退回全部可退余额弹窗」，宽 560px）。
 * 后端按充值时间从新到旧把此刻可退的充值所得摊到各笔充值上，每笔一张退款单、原路退回，同一批只等一次在途结算。
 * 申请后余额仍高于低余额阈值的不停 Key（申请额当场冻结）；否则 Key 暂停约 15 分钟。争议中的金额先扣掉、暂不可退。
 */
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import { applyRefundAll, getRefundAllPreview, type RefundAllPreview, type RefundAllResult } from '@/api/console/wallet'
import { formatTime } from '@/utils/format'
import { CHANNEL_LABEL, errText } from './helpers'

const props = defineProps<{ visible: boolean }>()
const emit = defineEmits<{
  (e: 'update:visible', v: boolean): void
  (e: 'done', r: RefundAllResult): void
}>()

const preview = ref<RefundAllPreview | null>(null)
const loading = ref(false)
const loadError = ref('')
const submitting = ref(false)
const errorMsg = ref('')

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    preview.value = await getRefundAllPreview({ silent: true })
  } catch (e) {
    loadError.value = errText(e)
  } finally {
    loading.value = false
  }
}

watch(
  () => props.visible,
  (v) => {
    if (!v) return
    preview.value = null
    errorMsg.value = ''
    void load()
  },
  { immediate: true },
)

const canSubmit = computed(() => !!preview.value && !preview.value.blocked && preview.value.total_micros > 0 && !submitting.value)

function close() {
  emit('update:visible', false)
}

async function submit() {
  submitting.value = true
  errorMsg.value = ''
  try {
    const r = await applyRefundAll({ silent: true })
    Message.success(
      r.keys_paused
        ? `已提交 ${r.refunds.length} 笔退款，Key 暂停调用，等待在途请求结算`
        : `已提交 ${r.refunds.length} 笔退款，申请额已冻结，Key 照常调用`,
    )
    emit('done', r)
    close()
  } catch (e) {
    errorMsg.value = errText(e)
    void load()
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <a-modal :visible="visible" title="退回全部可退余额" :width="560" :footer="false" :mask-closable="false" unmount-on-close @cancel="close">
    <a-spin :loading="loading" class="ra">
      <a-alert v-if="loadError" type="error">{{ loadError }} <a-link @click="load">重试</a-link></a-alert>
      <template v-else-if="preview">
        <a-descriptions :column="1" :label-style="{ width: '120px', color: 'var(--st-text-3)' }">
          <a-descriptions-item label="充值所得"><Money :value="preview.cash_refundable_micros" /></a-descriptions-item>
          <a-descriptions-item v-if="preview.disputed_micros > 0" label="争议中">
            <Money :value="preview.disputed_micros" /><span class="ra__muted ra__inline">暂不可退，争议结束后可再申请</span>
          </a-descriptions-item>
          <a-descriptions-item v-if="preview.pending_micros > 0" label="其他退款中"><Money :value="preview.pending_micros" /></a-descriptions-item>
          <a-descriptions-item label="这次退回"><b><Money :value="preview.total_micros" /></b></a-descriptions-item>
          <a-descriptions-item v-if="preview.gift_clawback_micros > 0" label="预计扣回赠送">
            <Money :value="preview.gift_clawback_micros" /><span class="ra__muted ra__inline">这些充值附带的赠送，结算时按比例扣回</span>
          </a-descriptions-item>
        </a-descriptions>

        <div v-if="preview.orders.length" class="ra__orders">
          <div class="ra__sub">按充值时间从新到旧拆成 {{ preview.orders.length }} 笔，各自原路退回</div>
          <a-table :data="preview.orders" row-key="order_no" size="small" :pagination="false" :scroll="{ y: 220 }">
            <template #columns>
              <a-table-column title="充值订单" data-index="order_no">
                <template #cell="{ record }"><span class="st-num">{{ record.order_no }}</span></template>
              </a-table-column>
              <a-table-column title="充值时间" :width="140">
                <template #cell="{ record }">{{ record.paid_at ? formatTime(record.paid_at, 'MM-DD HH:mm') : '—' }}</template>
              </a-table-column>
              <a-table-column title="方式" :width="90">
                <template #cell="{ record }">{{ CHANNEL_LABEL[record.channel] ?? record.channel }}</template>
              </a-table-column>
              <a-table-column title="退回" :width="110" align="right">
                <template #cell="{ record }"><Money :value="record.amount_micros" /></template>
              </a-table-column>
            </template>
          </a-table>
          <div v-if="preview.more_orders" class="ra__muted">单次最多处理 50 笔充值订单，其余可在结算后再次提交。</div>
        </div>

        <a-alert v-if="preview.blocked" type="warning">{{ preview.blocked }}</a-alert>
        <template v-else>
          <a-alert v-if="preview.keep_keys" type="info" class="ra__tip">
            提交后金额先冻结，约 {{ preview.settle_wait_minutes }} 分钟后提交财务审核，按原支付方式退回。
          </a-alert>
          <a-alert v-else type="warning" class="ra__tip">
            提交后所有 Key 将暂停调用约 {{ preview.settle_wait_minutes }} 分钟，之后提交财务审核，按原支付方式退回。
          </a-alert>
          <div class="ra__muted">
            可退金额以结算后为准，卖出收入转入的余额不可退款，附带的赠送余额将按规则扣回。
          </div>
        </template>
        <a-alert v-if="errorMsg" type="error">{{ errorMsg }}</a-alert>
      </template>
      <div class="ra__foot">
        <a-button @click="close">取消</a-button>
        <a-button type="primary" status="danger" :loading="submitting" :disabled="!canSubmit" @click="submit">确认退回</a-button>
      </div>
    </a-spin>
  </a-modal>
</template>

<style scoped>
.ra { display: flex; flex-direction: column; gap: 10px; width: 100%; }
.ra__orders { display: flex; flex-direction: column; gap: 6px; }
.ra__sub { font-size: 13px; color: var(--st-text-2); }
.ra__muted { font-size: 12px; color: var(--st-text-3); }
.ra__inline { margin-left: 8px; }
.ra__tip { font-size: 12px; line-height: 20px; }
.ra__foot { display: flex; justify-content: flex-end; gap: 8px; margin-top: 4px; }
</style>
