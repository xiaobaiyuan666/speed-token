<script setup lang="ts">
/**
 * 验真徽章：盾牌 + 「已验真 / 复验中」+ 灰字相对时间；悬停气泡按需读 GET /api/market/listings/{short_code}
 * 列出检测组结果。官方直连挂牌显示「官方直连，无需身份检测」。
 */
import { computed, ref } from 'vue'
import { IconSafe } from '@arco-design/web-vue/es/icon'
import StatusTag from '@/components/StatusTag.vue'
import { getPublicListing, type PublicListingDetail, type QuoteRow } from '@/api/market'
import { formatFromNow, formatTime } from '@/utils/format'
import { overheadSpan } from '@/utils/overhead'
import { ppmPercent } from '../Hall/shared'

const props = defineProps<{ quote: QuoteRow }>()

const GROUPS: { code: string; label: string }[] = [
  { code: 'address', label: '地址安全' },
  { code: 'connectivity', label: '连通性' },
  { code: 'streaming', label: '流式输出' },
  { code: 'capability', label: '功能声明' },
  { code: 'long_context', label: '长上下文' },
  { code: 'identity', label: '模型身份' },
  { code: 'metering', label: '计量与计费' },
]
const RESULT_LABEL: Record<string, string> = {
  pass: '通过',
  fail: '未通过',
  gray: '待复核',
  skipped: '本次未检测',
  pending: '等待中',
  running: '检测中',
  info: '已记录',
}

const detail = ref<PublicListingDetail | null>(null)
const loading = ref(false)
const failed = ref(false)

async function onVisible(v: boolean) {
  if (!v || detail.value || loading.value) return
  loading.value = true
  failed.value = false
  try {
    detail.value = await getPublicListing(props.quote.short_code, { silent: true })
  } catch {
    failed.value = true
  } finally {
    loading.value = false
  }
}

const groups = computed(() => {
  const g = detail.value?.verification?.groups ?? {}
  // 计量组上面已单独一行（显示 24h 偏差），这里不重复
  return GROUPS.filter((x) => x.code !== 'metering' && g[x.code]).map((x) => ({ ...x, result: g[x.code] }))
})
const verifiedAt = computed(() => detail.value?.verification?.finished_at ?? props.quote.last_verified_at)
const tone = computed(() => (props.quote.verify_status === 'verified' ? 'ok' : props.quote.verify_status === 'rechecking' ? 'warn' : 'muted'))
</script>

<template>
  <a-popover position="left" trigger="hover" @popup-visible-change="onVisible">
    <span class="vb">
      <span class="vb__line">
        <IconSafe class="vb__icon" :class="tone" />
        <StatusTag v-if="quote.verify_status !== 'none'" kind="verify" :value="quote.verify_status" />
        <span v-else class="vb__muted">未验真</span>
      </span>
      <span class="vb__time">{{ formatFromNow(quote.last_verified_at) }}</span>
    </span>
    <template #content>
      <div class="vb__pop">
        <div class="vb__row">
          <span>最近验真</span><span>{{ formatTime(verifiedAt) }}（{{ formatFromNow(verifiedAt) }}）</span>
        </div>
        <div v-if="quote.fingerprint_exempt" class="vb__row"><span>模型身份</span><span>官方直连，无需身份检测</span></div>
        <div class="vb__row">
          <span>计量与计费</span>
          <span>{{ quote.meter_dev_ratio_24h_ppm === null ? '近 24 小时样本不足' : `偏差 ${ppmPercent(quote.meter_dev_ratio_24h_ppm)}` }}</span>
        </div>
        <div v-if="quote.overhead_in_tokens !== null && quote.overhead_in_tokens !== undefined" class="vb__row">
          <span>上游自带提示词（附加提示词）</span>
          <span>{{ quote.overhead_in_tokens ? `实测每次约 ${overheadSpan(quote.overhead_min_tokens, quote.overhead_in_tokens)} token（${quote.overhead_bearer === 'buyer' ? '计入' : '已扣除'}${quote.overhead_unstable ? '，不固定' : ''}）` : '实测无附加' }}</span>
        </div>
        <a-spin v-if="loading" :size="14" />
        <template v-else-if="groups.length">
          <a-divider :margin="6" />
          <div v-for="g in groups" :key="g.code" class="vb__row">
            <span>{{ g.label }}</span>
            <span :class="{ 'vb__bad': g.result === 'fail', 'vb__gray': g.result === 'gray' }">
              {{ g.code === 'identity' && quote.fingerprint_exempt ? '官方直连，无需身份检测' : RESULT_LABEL[g.result] ?? g.result }}
            </span>
          </div>
        </template>
        <div v-else-if="detail?.verification" class="vb__row">
          <span>结论</span><span>{{ RESULT_LABEL[detail.verification.verdict] ?? detail.verification.verdict }}</span>
        </div>
        <div v-if="failed" class="vb__muted">检测明细暂时读不到</div>
        <div class="vb__muted">验真与抽检请求不向买家收费。</div>
      </div>
    </template>
  </a-popover>
</template>

<style scoped>
.vb { display: inline-flex; flex-direction: column; align-items: flex-start; gap: 2px; white-space: nowrap; cursor: default; }
.vb__line { display: inline-flex; align-items: center; gap: 4px; }
.vb__icon { font-size: 14px; }
.vb__icon.ok { color: var(--st-success); }
.vb__icon.warn { color: var(--st-warning); }
.vb__icon.muted { color: var(--st-text-4); }
.vb__time { font-size: 12px; color: var(--st-text-3); }
.vb__pop { width: 260px; font-size: 12px; display: flex; flex-direction: column; gap: 4px; }
.vb__row { display: flex; justify-content: space-between; gap: 12px; }
.vb__row > span:first-child { color: var(--st-text-3); }
.vb__bad { color: var(--st-danger); }
.vb__gray { color: var(--st-warning); }
.vb__muted { color: var(--st-text-3); font-size: 12px; }
</style>
