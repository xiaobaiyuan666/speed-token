<script setup lang="ts">
import { computed, nextTick, ref, shallowRef, watch } from 'vue'
import { getMarketDelivery, type DeliveryReport, type DeliveryWindow, type ModelDelivery } from '@/api/admin/models'
import { formatNumber } from '@/utils/format'
import { beijingShort } from '@/utils/keyBudget'
import ChargeReview from './ChargeReview.vue'
import { attempts, chargeTotals, deliveryRows, deliveryScopes, deliverySummary, issues, rate, rejectionNote, singleSeller, type DeliveryScope } from './delivery'
import { reviewLink } from './supply'
import ListingDeliveryReport from './ListingDeliveryReport.vue'

defineEmits<{ inspect: [code: string] }>()
const report = shallowRef<DeliveryReport>()
const period = ref<DeliveryWindow>('24h')
const refresh = ref(0)
const loading = ref(false)
const failed = ref(false)
const search = ref('')
const scope = ref<DeliveryScope>('all')
const page = ref(1)
const size = 8
type Detail = 'delivery' | 'retry'
const selected = shallowRef<{ row: ModelDelivery; view: Detail }>()
let previous: HTMLElement | null = null

function inspectListings(row: ModelDelivery, view: Detail, event: MouseEvent) {
  previous = event.currentTarget as HTMLElement
  selected.value = { row, view }
}

function back(reload = false) {
  selected.value = undefined
  const origin = previous
  previous = null
  if (reload) refresh.value++
  else nextTick(() => origin?.focus())
}

const items = computed(() => report.value?.items ?? [])
const totals = computed(() => deliverySummary(items.value))
const charges = computed(() => chargeTotals(items.value))
const models = computed(() => deliveryRows(items.value, scope.value, search.value))
const shown = computed(() => models.value.slice((page.value - 1) * size, page.value * size))
watch([scope, search, period], () => { page.value = 1 })

watch([period, refresh], async ([window], _, cleanup) => {
  const controller = new AbortController()
  cleanup(() => controller.abort())
  failed.value = false
  loading.value = true
  try {
    const next = await getMarketDelivery(window, { silent: true, signal: controller.signal })
    if (controller.signal.aborted) return
    report.value = next
    page.value = Math.min(page.value, Math.max(1, Math.ceil(models.value.length / size)))
  } catch {
    if (!controller.signal.aborted) failed.value = true
  } finally {
    if (!controller.signal.aborted) loading.value = false
  }
}, { immediate: true })
</script>

<template>
  <ListingDeliveryReport v-if="selected && report" :row="selected.row" :retry-origins="selected.view === 'retry'" :parent="report" :window="period"
    :scope="scope" @back="back()" @reload="back(true)" />
  <section v-show="!selected" class="delivery" aria-label="模型调用结果">
    <div class="delivery__line">
      <a-radio-group v-model="period" size="small" type="button" aria-label="统计时段">
        <a-radio value="1h">近 1 小时</a-radio>
        <a-radio value="24h">近 24 小时</a-radio>
        <a-radio value="7d">近 7 天</a-radio>
      </a-radio-group>
      <a-button size="small" :loading="loading" @click="refresh++">{{ failed ? '重试' : '刷新' }}</a-button>
    </div>
    <p v-if="loading" role="status">正在汇总调用结果…</p>
    <a-alert v-else-if="failed" type="error">调用结果读取失败，请重试</a-alert>
    <template v-else-if="report">
      <p>{{ beijingShort(report.from) }} 至 {{ beijingShort(report.as_of) }}（北京时间）</p>
      <a-empty v-if="!items.length" description="这段时间暂无已记录的买家调用" />
      <template v-else>
        <div class="delivery__totals">
          <button type="button" :aria-pressed="scope === 'all'" @click="scope = 'all'">
            完整交付率
            <b>{{ rate(totals.delivered, totals.calls) }}</b>
            <small v-if="totals.calls">交付 {{ formatNumber(totals.delivered) }} / {{ formatNumber(totals.calls) }} 次</small>
            <small v-else>暂无可统计调用</small>
          </button>
          <button type="button" :aria-pressed="scope === 'issues'" @click="scope = 'issues'">
            交付异常
            <b>{{ formatNumber(totals.issues) }} 次</b>
            <small>其中限流 {{ formatNumber(totals.limited) }} 次</small>
          </button>
          <button type="button" :aria-pressed="scope === 'retried'" @click="scope = 'retried'">
            重试恢复率
            <b>{{ rate(totals.recovered, totals.retried) }}</b>
            <small v-if="totals.retried">恢复 {{ formatNumber(totals.recovered) }} / {{ formatNumber(totals.retried) }} 次</small>
            <small v-else>暂无重试记录</small>
          </button>
          <button type="button" :aria-pressed="scope === 'single'" @click="scope = 'single'">
            单家交付
            <b>{{ formatNumber(totals.single) }} 个模型</b>
            <small>共 {{ formatNumber(totals.served) }} 个模型有交付</small>
          </button>
        </div>
        <ChargeReview :charges="charges" :scope="scope" @select="scope = $event; search = ''" />
        <div class="delivery__line">
          <a-select v-model="scope" aria-label="筛选调用结果" size="small">
            <a-option v-for="(label, key) in deliveryScopes" :key="key" :value="key">{{ label }}</a-option>
          </a-select>
          <a-input v-model="search" allow-clear placeholder="模型名 / 展示名" :input-attrs="{ 'aria-label': '查找调用模型' }" size="small" />
          <small>{{ models.length }} 个模型</small>
        </div>
        <div class="delivery__grid delivery__head">
          <span>模型</span><span>完整交付</span><span>异常及其他结果</span><span>恢复 / 重试</span><span>交付卖家</span><span>联查</span>
        </div>
        <div v-for="row in shown" :key="row.model_code" class="delivery__grid delivery__row">
          <div class="delivery__model">
            <b>{{ row.model_code }}</b>
            <small v-if="row.affected_buyers">异常影响 {{ formatNumber(row.affected_buyers) }} 位买家</small>
          </div>
          <div>
            <small class="mobile">完整交付</small>
            <button v-if="attempts(row) || row.charge_review?.incomplete" type="button" class="delivery__inspect"
              :aria-label="row.model_code + ' 按挂牌查看交付'" @click="inspectListings(row, 'delivery', $event)">
              {{ rate(row.delivered, attempts(row)) }} <span>按挂牌</span>
            </button>
            <b v-else>—</b>
            <small v-if="attempts(row)">{{ formatNumber(row.delivered) }} / {{ formatNumber(attempts(row)) }} 次</small>
          </div>
          <div class="delivery__causes">
            <div v-if="issues(row)" class="delivery__counts">
              <span v-if="row.limited">限流 {{ formatNumber(row.limited) }}</span>
              <span v-if="row.service_errors">服务异常 {{ formatNumber(row.service_errors) }}</span>
              <span v-if="row.stream_errors">流式中断 {{ formatNumber(row.stream_errors) }}</span>
            </div>
            <small v-if="row.disconnected || row.other" class="delivery__counts">
              <span v-if="row.disconnected">客户端断开 {{ formatNumber(row.disconnected) }}</span>
              <span v-if="row.other">其他失败 {{ formatNumber(row.other) }}</span>
            </small>
            <small v-if="row.charge_review?.incomplete" class="delivery__counts">
              <span>扣费未完整交付 {{ formatNumber(row.charge_review.incomplete) }}</span>
              <span v-if="row.charge_review.full_refund">全退 {{ formatNumber(row.charge_review.full_refund) }}</span>
              <span v-if="row.charge_review.partial_refund">部分退 {{ formatNumber(row.charge_review.partial_refund) }}</span>
              <span v-if="row.charge_review.pending_dispute">争议中 {{ formatNumber(row.charge_review.pending_dispute) }}</span>
            </small>
            <small v-if="row.blocked">平台拦截 {{ formatNumber(row.blocked) }}{{ rejectionNote(row) }}</small>
            <small v-else-if="row.delivered === attempts(row)">无异常</small>
          </div>
          <div>
            <small class="mobile">恢复 / 重试</small>
            <button v-if="row.retried" type="button" class="delivery__inspect"
              :aria-label="row.model_code + ' 查看重试来源'" @click="inspectListings(row, 'retry', $event)">
              {{ formatNumber(row.recovered) }} / {{ formatNumber(row.retried) }} <span>重试来源</span>
            </button>
            <span v-else>—</span>
          </div>
          <div>
            <small class="mobile">交付卖家</small>
            <span v-if="singleSeller(row)" class="delivery__single">仅 1 家</span>
            <span v-else-if="row.sellers">{{ row.sellers }} 家</span>
            <span v-else-if="!row.delivered">—</span>
            <small v-if="row.unknown_seller">{{ formatNumber(row.unknown_seller) }} 次不明</small>
          </div>
          <div class="delivery__links">
            <a-link @click="$emit('inspect', row.model_code)">看供需</a-link>
            <router-link :to="reviewLink(row, 'listed')" target="_blank" rel="noopener">查挂牌</router-link>
          </div>
        </div>
        <a-empty v-if="!shown.length" description="没有符合当前筛选的模型" />
        <a-pagination v-if="models.length > size" v-model:current="page" :page-size="size" :total="models.length" simple size="small" />
        <p>交付异常含最终限流、服务异常和流式中断。客户端断开和其他失败也计入交付率分母。平台拦截 {{ formatNumber(totals.blocked) }} 次，单独统计。</p>
        <details>
          <summary>统计口径</summary>
          <p>按启用模型的最终用量记录统计，入账可能延迟。已计费、状态正常且没有错误或断开的调用计为完整交付。平台拦截含内容检查未通过或不可用。</p>
          <p>通道不可用可能是没有可选挂牌，也可能是账号通道未就绪。路由条件不符含来源、协议或附加提示词等限制。两项和转发前限流都属于平台拦截。</p>
          <p>异常影响人数按模型去重。限流和服务异常可能来自平台或上游。重试按有首次失败记录的多次尝试计，每次调用只计一次，最终完整交付计为恢复。</p>
          <p>单家交付表示时段内全部成功记录来自同一家卖家，含自营。请结合调用量和「看供需」中的当前已验真报价判断是否需要补充供给。</p>
        </details>
      </template>
    </template>
  </section>
</template>

<style scoped>
.delivery { font-size: 13px; line-height: 1.6; color: var(--st-text-1); font-variant-numeric: tabular-nums; }
.delivery__line, .delivery__counts, .delivery__links { display: flex; flex-wrap: wrap; align-items: center; gap: 2px 10px; }
.delivery__line { gap: 8px; }
.delivery__line :deep(.arco-btn) { margin-left: auto; }
.delivery__line :deep(.arco-input-wrapper) { width: 190px; }
.delivery__line :deep(.arco-select) { width: 146px; }
.delivery__line small { margin-left: auto; }
.delivery p, .delivery small, .delivery__head { font-size: 12px; color: var(--st-text-3); }
.delivery p { margin: 8px 0; }
.delivery summary { cursor: pointer; color: var(--st-text-2); }
.delivery__totals { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 10px; margin: 12px 0 20px; }
.delivery__totals button { background: transparent; color: var(--st-text-2); font: inherit; text-align: left; border: 1px solid var(--st-table-line); border-radius: 8px; padding: 10px 14px; cursor: pointer; overflow-wrap: anywhere; }
.delivery__totals button:hover { border-color: var(--st-primary-fill); }
.delivery__totals button[aria-pressed=true] { color: var(--st-primary-fill); border-color: var(--st-primary-fill); background: rgb(var(--primary-1)); }
.delivery__totals b { display: block; font-size: 21px; font-weight: 500; }
.delivery__grid { display: grid; grid-template-columns: minmax(0, 1fr) 96px minmax(0, 1.6fr) 80px 70px 96px; gap: 8px; align-items: center; padding: 11px 10px; overflow-wrap: anywhere; }
.delivery__head { margin-top: 12px; padding-block: 7px; background: var(--st-bg-page); }
.delivery__row { border-bottom: 1px solid var(--st-table-line); }
.delivery__row b, .delivery__single { display: block; }
.delivery__inspect { display: flex; align-items: baseline; gap: 5px; flex-wrap: wrap; background: none; padding: 0; border: 0; font: inherit; font-weight: 600; color: inherit; cursor: pointer; }
.delivery__inspect span { font-size: 12px; font-weight: normal; color: var(--st-primary-fill); }
.delivery__inspect:hover span { text-decoration: underline; }
.delivery__single { color: var(--st-warning); }
.delivery__counts { color: var(--st-text-2); }
.delivery__links a { color: var(--st-primary-fill); }
.delivery__links :deep(.arco-link) { font-size: inherit; padding-inline: 0; }
.delivery :deep(.arco-pagination) { margin-top: 12px; justify-content: flex-end; }
.mobile { display: none; }
@media (max-width: 360px) {
  .delivery__line :deep(.arco-radio-button-content) { padding-inline: 6px; font-size: 12px; }
}
@media (max-width: 720px) {
  .delivery__totals { grid-template-columns: repeat(2, minmax(0, 1fr)); margin-block: 8px 14px; gap: 6px; }
  .delivery__totals button { padding: 6px 10px; }
  .delivery__totals b { font-size: 17px; }
  .delivery__line :deep(.arco-input-wrapper) { flex: 1; min-width: 130px; }
  .delivery__line :deep(.arco-select) { width: 124px; }
  .delivery__line small, .delivery__head { display: none; }
  .delivery__row { grid-template-columns: repeat(3, minmax(0, 1fr)); padding-inline: 0; align-items: start; }
  .delivery__model, .delivery__causes, .delivery__links { grid-column: 1 / -1; }
  .delivery__model { display: flex; flex-wrap: wrap; gap: 2px 8px; justify-content: space-between; }
  .delivery__causes { grid-row: 3; }
  .delivery__links { gap: 20px; }
  .mobile { display: block; }
}
</style>
