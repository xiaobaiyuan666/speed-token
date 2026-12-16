<script setup lang="ts">
/**
 * 请求详情抽屉（右侧 560px）：交付回执、基本信息、计量、计费、结果；底部「发起争议」。
 * 接口：GET /api/console/buy/logs/{request_id}。平台不存正文，只有元数据（内容安全命中的那一次加密留存 6 个月，不在这里展示）。
 */
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import Money from '@/components/Money.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import StatusTag from '@/components/StatusTag.vue'
import CopyText from '@/components/CopyText.vue'
import { getLog, type CallLogDetail, type ChargeCheck, type LogLineItem } from '@/api/console/usage'
import { disputeTagValue } from '@/api/console/disputes'
import { checkMatches, responseIssue } from './chargeCheck'
import { beijingShort } from '@/utils/keyBudget'
import { errorText, isApiError } from '@/api/errors'
import { BODY_RETENTION_NOTE } from '@/utils/legal'
import { CONTENT_BLOCKED_HINT, CONTENT_BLOCKED_LABEL, isContentBlocked } from '@/utils/content-safety'
import { formatFromNow, formatMs, formatTime, formatTokens } from '@/utils/format'
import { billingTag, errMsg } from './util'
import { endpointOf } from '@/utils/apiExamples'
import DeliveryReceipt from './DeliveryReceipt.vue'
import { cacheSavedMicros } from '@/utils/routePrefs'

const router = useRouter()
const props = defineProps<{ visible: boolean; requestId: string | null; recent?: boolean; check?: ChargeCheck }>()
const emit = defineEmits<{ 'update:visible': [v: boolean]; dispute: [d: CallLogDetail]; posted: [] }>()

const detail = ref<CallLogDetail | null>(null)
const loading = ref(false)
const loadError = ref('')

// 只对刚结束的试调等待入账。关闭或切换请求时立即停止轮询。
const waiting = ref(false)
let timer: ReturnType<typeof setTimeout> | undefined
let active: AbortController | undefined
function cancelLoad() {
  clearTimeout(timer)
  active?.abort()
  active = undefined
  waiting.value = false
}
onBeforeUnmount(cancelLoad)

function load() {
  cancelLoad()
  const id = props.requestId
  detail.value = null
  loadError.value = ''
  loading.value = !!id && props.visible
  if (!id || !props.visible) return
  active = new AbortController()
  const { signal } = active
  const delays = props.recent ? [800, 1500, 2500, 3500] : []
  const read = async () => {
    try {
      const result = await getLog(id, { silent: true, signal })
      if (signal.aborted) return
      detail.value = result
      if (waiting.value) emit('posted')
    } catch (e) {
      if (signal.aborted) return
      if (props.recent && isApiError(e) && e.status === 404) {
        const delay = delays.shift()
        if (delay !== undefined) {
          waiting.value = true
          timer = setTimeout(read, delay)
          return
        }
        loadError.value = '暂未查到这次调用的账单，请稍后重试。'
      } else {
        loadError.value = errMsg(e, '加载失败，请重试')
      }
    }
    loading.value = false
    waiting.value = false
  }
  void read()
}
watch(() => [props.visible, props.requestId, props.recent] as const, load, { immediate: true })

const ITEM_LABEL: Record<LogLineItem['item'], string> = {
  input: '输入 token',
  output: '输出 token',
  cache_read: '缓存读取 token',
  cache_write: '缓存写入 token',
}

/** 缓存为你节省 = 缓存读取 token 按非缓存输入价要多付的钱（缓存读 token × (输入单价 − 缓存读单价)） */
const cacheSaved = computed(() =>
  cacheSavedMicros(
    (detail.value?.items ?? []).map((x) => ({ item: x.item, tokens: Number(x.tokens), unit_price_micros_per_m: Number(x.unit_price_micros_per_m) })),
  ),
)

const USAGE_SOURCE_LABEL: Record<string, string> = {
  upstream: '上游返回',
  estimated: '平台估算',
  platform: '平台计量（上游数据偏差较大）',
  platform_estimated: '平台估算',
}

const d = computed(() => detail.value)
const estimated = computed(() => d.value?.usage_source === 'estimated' || d.value?.usage_source === 'platform_estimated')
const platformCounted = computed(() => d.value?.usage_source === 'platform')
const endpoint = computed(() => endpointOf(d.value?.call_type))
function paymentSources(recharge: number, transfer: number, gift: number) {
  return [{ label: '充值余额', v: recharge }, { label: '收入转入', v: transfer }, { label: '赠送余额', v: gift }].filter(p => p.v)
}
const payFrom = computed(() => d.value ? paymentSources(d.value.paid_by_cash_refundable_micros ?? d.value.paid_by_cash_micros,
  d.value.paid_by_cash_transferred_micros, d.value.paid_by_gift_micros) : [])
const returnedTo = computed(() => {
  const ref = d.value?.refund
  return ref ? paymentSources(ref.cash_refundable_micros, ref.cash_transferred_micros, ref.gift_micros) : []
})
</script>

<template>
  <a-drawer
    :visible="visible"
    width="min(560px, 100vw)"
    title="请求详情"
    :footer="!!d?.can_dispute"
    unmount-on-close
    @cancel="emit('update:visible', false)"
  >
    <a-alert v-if="waiting" type="info" role="status">正在等待账单入账，页面会自动更新。</a-alert>
    <a-alert v-else-if="loadError" type="error">
      {{ loadError }}
      <template #action><a-button size="mini" @click="load">重试</a-button></template>
    </a-alert>
    <a-skeleton v-else-if="loading" animation><a-skeleton-line :rows="10" /></a-skeleton>

    <template v-else-if="d">
      <div v-if="d.latest_dispute" class="ld__case">
        <span>{{ d.latest_dispute.active ? '进行中的争议' : '最近一笔争议' }}</span>
        <StatusTag kind="dispute" :value="disputeTagValue(d.latest_dispute.status)" />
        <router-link :to="{ path: '/buy/disputes', query: { id: d.latest_dispute.id } }">查看 {{ d.latest_dispute.dispute_no }}</router-link>
      </div>
      <div v-else-if="check" class="ld__case">
        {{ checkMatches(check, d) ? check.detail : '账单或争议状态有变化，请以当前账单为准。' }}
      </div>
      <DeliveryReceipt :detail="d" />
      <div class="ld__privacy">{{ BODY_RETENTION_NOTE }}</div>
      <section class="ld__sec">
        <div class="ld__title">基本信息</div>
        <a-descriptions :column="1" size="small" :label-style="{ width: '96px' }">
          <a-descriptions-item label="请求 ID"><CopyText :text="d.request_id" /></a-descriptions-item>
          <a-descriptions-item label="请求时间">{{ formatTime(d.request_time) }}</a-descriptions-item>
          <a-descriptions-item label="完成时间">{{ formatTime(d.ended_at) }}</a-descriptions-item>
          <a-descriptions-item label="接口"><span class="st-num">{{ endpoint }}</span></a-descriptions-item>
          <a-descriptions-item label="是否流式">{{ d.stream ? '流式' : '非流式' }}<span v-if="d.client_disconnected" class="ld__muted">（客户端已断开）</span></a-descriptions-item>
          <a-descriptions-item label="API Key">{{ d.api_key_name ?? '—' }}</a-descriptions-item>
          <!-- 买家自带的追踪号与用量标签（只你自己可见，不转发给卖家） -->
          <a-descriptions-item v-if="d.client_request_id" label="自定义请求 ID"><CopyText :text="d.client_request_id" mono /></a-descriptions-item>
          <a-descriptions-item v-if="d.tag" label="标签">{{ d.tag }}</a-descriptions-item>
          <a-descriptions-item label="耗时 / 首 Token">{{ formatMs(d.duration_ms) }} / {{ formatMs(d.ttft_ms) }}</a-descriptions-item>
        </a-descriptions>
      </section>

      <section class="ld__sec">
        <div class="ld__title">计量</div>
        <a-descriptions :column="2" size="small" :label-style="{ width: '96px' }">
          <a-descriptions-item label="输入"><span class="st-num">{{ formatTokens(d.input_tokens) }}</span></a-descriptions-item>
          <a-descriptions-item label="输出"><span class="st-num">{{ formatTokens(d.output_tokens) }}</span></a-descriptions-item>
          <a-descriptions-item label="缓存读取"><span class="st-num">{{ d.cache_read_tokens ? formatTokens(d.cache_read_tokens) : '—' }}</span></a-descriptions-item>
          <a-descriptions-item label="缓存写入"><span class="st-num">{{ d.cache_write_tokens ? formatTokens(d.cache_write_tokens) : '—' }}</span></a-descriptions-item>
          <a-descriptions-item label="用量来源" :span="2">{{ USAGE_SOURCE_LABEL[d.usage_source] ?? d.usage_source }}</a-descriptions-item>
        </a-descriptions>
        <div v-if="estimated" class="ld__warn">上游未返回用量，本次按平台计量计费。</div>
        <!-- 附加提示词：seller 方式附加部分不计费；buyer 方式附加部分计入 -->
        <div v-if="d.overhead_tokens && d.overhead_bearer === 'seller'" class="ld__info">
          附加提示词约 {{ formatTokens(d.overhead_tokens) }} Token，不计费
        </div>
        <div v-else-if="d.overhead_tokens && d.overhead_bearer === 'buyer'" class="ld__info">
          附加提示词约 {{ formatTokens(d.overhead_tokens) }} Token，已计入费用
        </div>
        <template v-if="platformCounted">
          <div class="ld__warn">上游用量与平台计量偏差较大，本次按平台计量计费。</div>
          <table class="ld__table ld__table--meter">
            <thead><tr><th></th><th>上游上报</th><th>平台计数</th></tr></thead>
            <tbody>
              <tr>
                <td>输入</td>
                <td class="st-num">{{ formatTokens(d.meter.upstream_input_tokens) }}</td>
                <td class="st-num">{{ formatTokens(d.meter.platform_input_tokens) }}</td>
              </tr>
              <tr>
                <td>输出</td>
                <td class="st-num">{{ formatTokens(d.meter.upstream_output_tokens) }}</td>
                <td class="st-num">{{ formatTokens(d.meter.platform_output_tokens) }}</td>
              </tr>
            </tbody>
          </table>
        </template>
      </section>

      <section class="ld__sec">
        <div class="ld__title">计费</div>
        <table v-if="d.items.length" class="ld__table">
          <thead>
            <tr><th>计费项</th><th class="r">数量</th><th class="r">单价（¥ / 百万）</th><th class="r">小计</th></tr>
          </thead>
          <tbody>
            <tr v-for="it in d.items" :key="it.item">
              <td>{{ ITEM_LABEL[it.item] ?? it.item }}</td>
              <td class="r st-num">{{ formatTokens(it.tokens) }}</td>
              <td class="r"><UnitPrice :value="it.unit_price_micros_per_m" bare /></td>
              <td class="r"><Money :value="it.subtotal_micros" detail /></td>
            </tr>
            <tr class="ld__sum">
              <td colspan="3">合计</td>
              <td class="r"><Money :value="d.cost_micros" detail /></td>
            </tr>
          </tbody>
        </table>
        <div v-else class="ld__muted">{{ d.billing_state.startsWith('charged') ? '原扣费' : '未计费' }} <Money :value="d.cost_micros" detail /></div>
        <div v-if="d.price_id || d.price_effective_from" class="ld__pay">
          <span class="ld__k">成交价格</span>
          <span v-if="d.price_effective_from">{{ formatTime(d.price_effective_from) }} 生效</span>
          <CopyText v-if="d.price_id" :text="d.price_id" mono />
        </div>
        <div v-if="cacheSaved > 0" class="ld__pay">
          <span class="ld__k">缓存为你节省</span>
          <Money :value="cacheSaved" detail />
          <span class="ld__muted">缓存读取的 token 按缓存价计费，比按输入价少付的部分</span>
        </div>
        <div class="ld__pay">
          <span class="ld__k">计费状态</span>
          <StatusTag v-if="billingTag(d.billing_state)" kind="billing" :value="billingTag(d.billing_state)" />
          <span v-else>平台承担</span>
        </div>
        <div v-if="returnedTo.length" class="ld__pay">
          <span class="ld__k">退回账户</span>
          <span v-for="p in returnedTo" :key="p.label" class="ld__payitem">{{ p.label }} <Money :value="p.v" detail /></span>
        </div>
        <div v-if="payFrom.length" class="ld__pay">
          <span class="ld__k">支付来源</span>
          <span v-for="p in payFrom" :key="p.label" class="ld__payitem">{{ p.label }} <Money :value="p.v" detail /></span>
        </div>
      </section>

      <section class="ld__sec">
        <div class="ld__title">结果</div>
        <a-descriptions :column="1" size="small" :label-style="{ width: '96px' }">
          <a-descriptions-item label="状态">
            <a-tooltip v-if="isContentBlocked(d.error_code)" :content="CONTENT_BLOCKED_HINT">
              <a-tag size="small" class="st-tag st-tag--orange">{{ CONTENT_BLOCKED_LABEL }}</a-tag>
            </a-tooltip>
            <a-tag v-else-if="responseIssue(d)" size="small" class="st-tag st-tag--orange">{{ responseIssue(d) }}</a-tag>
            <a-tag v-else size="small" class="st-tag" :class="d.success ? 'st-tag--green' : 'st-tag--red'">{{ d.success ? '成功' : '失败' }}</a-tag>
            <span class="st-num ld__code">{{ d.status_code ?? '—' }}</span>
          </a-descriptions-item>
          <a-descriptions-item v-if="d.error_code" label="平台错误码">
            <span class="st-num">{{ d.error_code }}</span>
            <span class="ld__muted">　{{ errorText(d.error_code, d.status_code ?? 0) }}</span>
          </a-descriptions-item>
          <a-descriptions-item v-if="d.fix" label="处理建议">
            {{ d.fix }}
            <a-link v-if="d.help" :hoverable="false" @click="router.push(d.help)">去处理</a-link>
          </a-descriptions-item>
        </a-descriptions>
      </section>
    </template>

    <template #footer>
      <div v-if="d?.can_dispute" class="ld__foot">
        <span v-if="d.dispute_deadline" class="ld__muted">争议期至 {{ beijingShort(d.dispute_deadline) }}（北京时间，{{ formatFromNow(d.dispute_deadline) }}截止）</span>
        <a-button type="primary" @click="emit('dispute', d)">发起争议</a-button>
      </div>
    </template>
  </a-drawer>
</template>

<style scoped>
.ld__privacy { background: var(--st-info-light); color: var(--st-text-2); font-size: 12px; padding: 8px 12px; border-radius: 4px; margin-bottom: 16px; line-height: 18px; }
.ld__sec { margin-bottom: 20px; }
.ld__title { font-size: 14px; font-weight: 600; border-left: 3px solid var(--st-primary-fill); padding-left: 10px; margin-bottom: 10px; color: var(--st-text-1); }
.ld__muted { color: var(--st-text-3); font-size: 12px; }
.ld__warn { margin-top: 8px; font-size: 12px; color: var(--st-warning); background: var(--st-warning-light); padding: 6px 10px; border-radius: 4px; }
.ld__table { width: 100%; border-collapse: collapse; font-size: 13px; }
.ld__table th { text-align: left; font-weight: 600; color: var(--st-text-2); padding: 6px 8px; border-bottom: 1px solid var(--st-table-line); }
.ld__table td { padding: 6px 8px; border-bottom: 1px solid var(--st-table-line); }
.ld__table .r { text-align: right; }
.ld__table--meter { margin-top: 8px; }
.ld__info { margin-top: 8px; font-size: 12px; color: var(--st-text-2); background: var(--st-bg-page); padding: 6px 10px; border-radius: 4px; }
.ld__sum td { font-weight: 600; }
.ld__pay { display: flex; align-items: center; gap: 8px; margin-top: 10px; font-size: 13px; flex-wrap: wrap; }
.ld__k { color: var(--st-text-3); width: 64px; }
.ld__payitem { display: inline-flex; gap: 4px; }
.ld__code { margin-left: 6px; }
.ld__case { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; margin-bottom: 12px; padding: 10px 12px; background: var(--st-info-light); color: var(--st-text-2); border-radius: 6px; line-height: 1.6; overflow-wrap: anywhere; }
.ld__case a { color: var(--st-primary); margin-left: auto; }
.ld__foot { display: flex; align-items: center; justify-content: space-between; gap: 12px; }
@media (max-width: 500px) {
  .ld__table { font-size: 12px; }
  .ld__table td, .ld__table th { padding: 6px 3px; overflow-wrap: anywhere; }
  .ld__foot { flex-wrap: wrap; gap: 6px; }
}
</style>
