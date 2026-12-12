<script setup lang="ts">
/**
 * 「异常待处理 › 重复支付」（第一步）：已支付的订单又收到另一笔渠道流水时，系统记一条「重复支付待退回」。
 * 一键原路退回只退那一笔多出来的流水（按它的渠道流水号），不会退到订单本身那一笔；渠道失败转「退回失败」可重试，
 * 渠道没接退款时在商户后台退回后点「已在商户后台退回」登记。
 */
import { ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import CopyText from '@/components/CopyText.vue'
import { listRechargeReturns, manualRechargeReturn, refundRechargeReturn, type RechargeReturn } from '@/api/admin/recharge'
import { formatTime } from '@/utils/format'
import { PAY_CHANNEL, toastErr } from '../admin2/helpers'
import { usePaged } from '../admin2/usePaged'

const emit = defineEmits<{ changed: [] }>()
const scope = ref<'open' | 'all'>('open')
const list = usePaged<RechargeReturn>((pq) => listRechargeReturns({ ...pq, kind: 'duplicate', status: scope.value === 'open' ? 'open' : undefined }))
watch(scope, () => list.reload(), { immediate: true })

const busy = ref('')
async function refund(r: RechargeReturn) {
  busy.value = r.id
  try {
    const x = await refundRechargeReturn(r.id, {}, { silent: true, idempotencyKey: true })
    if (x.status === 'done') Message.success('已原路退回，渠道已受理')
    else if (x.status === 'processing') Message.info('已提交渠道退款，结果稍后回写')
    else Message.warning(`渠道退款失败（${x.channel_error ?? '原因未知'}），可重试或在商户后台退回后登记`)
    list.reload()
    emit('changed')
  } catch (e) {
    toastErr(e)
  } finally {
    busy.value = ''
  }
}

const manualVisible = ref(false)
const manualCur = ref<RechargeReturn | null>(null)
const manualNote = ref('')
const manualNo = ref('')
function openManual(r: RechargeReturn) {
  manualCur.value = r
  manualNote.value = '已在商户后台把重复支付的这一笔全额退回付款账户。'
  manualNo.value = ''
  manualVisible.value = true
}
async function submitManual() {
  const r = manualCur.value
  if (!r || !manualNote.value.trim()) return false
  try {
    await manualRechargeReturn(r.id, { note: manualNote.value.trim(), channel_refund_no: manualNo.value.trim() || undefined }, { silent: true })
    Message.success('已登记')
    list.reload()
    emit('changed')
    return true
  } catch (e) {
    toastErr(e)
    return false
  }
}
const STATUS_COLOR: Record<RechargeReturn['status'], string> = { pending: 'orange', processing: 'arcoblue', done: 'green', failed: 'red', manual: 'green' }
</script>

<template>
  <div>
    <div class="dp-head">
      <a-radio-group v-model="scope" type="button" size="small">
        <a-radio value="open">待退回</a-radio>
        <a-radio value="all">全部</a-radio>
      </a-radio-group>
      <span class="dp-tip">同一订单重复支付时自动记录，仅退回重复支付的款项。</span>
    </div>
    <a-table size="small" row-key="id" :data="list.items.value" :loading="list.loading.value" :pagination="list.pager" :scroll="{ x: 1100 }"
      @page-change="list.onPageChange" @page-size-change="list.onPageSizeChange">
      <template #columns>
        <a-table-column title="订单号" :width="240"><template #cell="{ record }"><CopyText :text="record.order_no" /></template></a-table-column>
        <a-table-column title="重复支付流水" :width="260">
          <template #cell="{ record }">
            <div class="st-num">{{ record.channel_trade_no }}</div>
            <div class="dp-sub">{{ PAY_CHANNEL[record.channel] ?? record.channel }} · {{ formatTime(record.paid_at) }}</div>
          </template>
        </a-table-column>
        <a-table-column title="金额" align="right" :width="110"><template #cell="{ record }"><Money :value="record.amount_micros" /></template></a-table-column>
        <a-table-column title="状态" :width="200">
          <template #cell="{ record }">
            <a-tag size="small" :color="STATUS_COLOR[record.status as RechargeReturn['status']]">{{ record.status_text }}</a-tag>
            <a-tag v-if="record.auto_rule" size="small" color="arcoblue">系统自动退回</a-tag>
            <a-tag v-else-if="!record.created_by" size="small" class="dp-auto">系统记录</a-tag>
            <div v-if="record.channel_error" class="dp-err">渠道返回：{{ record.channel_error }}</div>
            <div v-if="record.suggestion" class="dp-sub">建议：{{ record.suggestion }}</div>
            <div v-if="record.note" class="dp-sub">{{ record.note }}</div>
          </template>
        </a-table-column>
        <a-table-column title="记录时间" :width="160"><template #cell="{ record }">{{ formatTime(record.created_at) }}</template></a-table-column>
        <a-table-column title="操作" :width="210" fixed="right">
          <template #cell="{ record }">
            <a-space v-if="record.status === 'pending' || record.status === 'failed'" :size="4">
              <a-popconfirm :content="`确认将重复支付的 ¥${(record.amount_micros / 1_000_000).toFixed(2)} 原路退回？`" @ok="refund(record)">
                <a-button type="text" size="small" :loading="busy === record.id">{{ record.status === 'failed' ? '重试退回' : '原路退回' }}</a-button>
              </a-popconfirm>
              <a-button type="text" size="small" @click="openManual(record)">已在商户后台退回</a-button>
            </a-space>
            <span v-else class="dp-sub">{{ record.channel_refund_no || '—' }}</span>
          </template>
        </a-table-column>
      </template>
      <template #empty>
        <EmptyState v-if="list.error.value" title="加载失败" description="请检查网络后重试"><a-button @click="list.load()">重试</a-button></EmptyState>
        <EmptyState v-else :title="scope === 'open' ? '没有待退回的重复支付' : '没有重复支付记录'" compact />
      </template>
    </a-table>

    <a-modal :mask-closable="false" v-model:visible="manualVisible" title="已在商户后台退回" :on-before-ok="submitManual" unmount-on-close>
      <a-form layout="vertical" :model="{}">
        <a-form-item label="处理说明" required>
          <a-textarea v-model="manualNote" :max-length="500" show-word-limit :auto-size="{ minRows: 2, maxRows: 4 }" />
        </a-form-item>
        <a-form-item label="商户后台退款单号（选填）"><a-input v-model="manualNo" :max-length="64" allow-clear /></a-form-item>
      </a-form>
    </a-modal>
  </div>
</template>

<style scoped>
.dp-head { display: flex; align-items: center; gap: 12px; margin-bottom: 12px; flex-wrap: wrap; }
.dp-tip, .dp-sub { font-size: 12px; color: var(--st-text-3); }
.dp-err { font-size: 12px; color: var(--st-danger); }
.dp-auto { margin-left: 4px; }
</style>
