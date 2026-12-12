<script setup lang="ts">
/**
 * 请求详情抽屉（右侧 560px）：基本信息、路由、计量、计费、结果；底部「发起争议」。
 * 接口：GET /api/console/buy/logs/{request_id}。平台不存正文，只有元数据（内容安全命中的那一次加密留存 6 个月，不在这里展示）。
 */
import { computed, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import Money from '@/components/Money.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import SourceTag from '@/components/SourceTag.vue'
import StatusTag from '@/components/StatusTag.vue'
import CopyText from '@/components/CopyText.vue'
import { getLog, type CallLogDetail, type LogLineItem } from '@/api/console/usage'
import { errorText } from '@/api/errors'
import { BODY_RETENTION_NOTE } from '@/utils/legal'
import { CONTENT_BLOCKED_HINT, CONTENT_BLOCKED_LABEL, isContentBlocked } from '@/utils/content-safety'
import { formatFromNow, formatMs, formatTime, formatTokens } from '@/utils/format'
import { billingTag, errMsg } from './util'
import { endpointOf } from '@/utils/apiExamples'
import { cacheSavedMicros } from '@/utils/routePrefs'

const router = useRouter()
const props = defineProps<{ visible: boolean; requestId: string | null }>()
const emit = defineEmits<{ 'update:visible': [v: boolean]; dispute: [d: CallLogDetail] }>()

const detail = ref<CallLogDetail | null>(null)
const loading = ref(false)
const loadError = ref('')

async function load() {
  if (!props.requestId) return
  loading.value = true
  loadError.value = ''
  detail.value = null
  try {
    detail.value = await getLog(props.requestId, { silent: true })
  } catch (e) {
    loadError.value = errMsg(e, '加载失败，请重试')
  } finally {
    loading.value = false
  }
}

watch(
  () => [props.visible, props.requestId] as const,
  ([v]) => {
    if (v) load()
  },
)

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
const attempts = computed(() => (Array.isArray(d.value?.attempts) ? d.value!.attempts! : []))
const payFrom = computed(() => {
  if (!d.value) return []
  const out: { label: string; v: number }[] = []
  if (d.value.paid_by_cash_micros) out.push({ label: '充值余额', v: d.value.paid_by_cash_micros })
  if (d.value.paid_by_gift_micros) out.push({ label: '赠送余额', v: d.value.paid_by_gift_micros })
  return out
})

function attemptText(a: { listing_short_code: string | null; status_code: number | null; error_code?: string | null }, last: boolean) {
  const who = a.listing_short_code ?? '挂牌'
  if (last && (a.status_code ?? 0) < 400) return `${who} 成功`
  return `${who} ${a.status_code ?? a.error_code ?? '失败'}`
}
</script>

<template>
  <a-drawer
    :visible="visible"
    :width="560"
    title="请求详情"
    :footer="!!d?.can_dispute"
    unmount-on-close
    @cancel="emit('update:visible', false)"
  >
    <div class="ld__privacy">{{ BODY_RETENTION_NOTE }}请求内容经「路由」中所列卖家接口处理。</div>

    <a-alert v-if="loadError" type="error">
      {{ loadError }}
      <template #action><a-button size="mini" @click="load">重试</a-button></template>
    </a-alert>
    <a-skeleton v-else-if="loading" animation><a-skeleton-line :rows="10" /></a-skeleton>

    <template v-else-if="d">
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
        <div class="ld__title">路由</div>
        <a-descriptions :column="1" size="small" :label-style="{ width: '96px' }">
          <a-descriptions-item label="模型"><span class="st-num">{{ d.model_code }}</span></a-descriptions-item>
          <a-descriptions-item label="卖家">
            <span v-if="d.seller_name" class="ld__seller">{{ d.seller_name }} <SourceTag :source="d.source_tag" :self-operated="d.self_operated" /></span>
            <span v-else class="ld__muted">未命中挂牌</span>
          </a-descriptions-item>
          <a-descriptions-item label="挂牌短码">
            <CopyText v-if="d.listing_short_code" :text="d.listing_short_code" />
            <span v-else>—</span>
          </a-descriptions-item>
          <a-descriptions-item label="路由方式">{{ d.route_mode === 'pinned' ? '指定挂牌' : '智能路由' }}</a-descriptions-item>
          <a-descriptions-item v-if="attempts.length > 1" label="尝试链路">
            <span class="st-num">{{ attempts.map((a, i) => attemptText(a, i === attempts.length - 1)).join(' → ') }}</span>
          </a-descriptions-item>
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
        <div v-else class="ld__muted">未计费，费用 <Money :value="d.cost_micros" detail /></div>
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
        <span class="ld__muted">争议期至 {{ formatTime(d.dispute_deadline, 'MM-DD HH:mm') }}（{{ formatFromNow(d.dispute_deadline) }}截止）</span>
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
.ld__seller { display: inline-flex; gap: 6px; align-items: center; }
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
.ld__foot { display: flex; align-items: center; justify-content: space-between; gap: 12px; }
</style>
