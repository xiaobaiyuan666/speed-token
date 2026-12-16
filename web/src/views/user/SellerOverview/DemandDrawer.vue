<script setup lang="ts">
import { computed, onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import { isApiError } from '@/api/errors'
import {
  getDemandCandidates, getSellerDemands, respondToDemand, setDemandAlerts,
  type DemandCandidates, type SellerDemand, type SellerDemandOffer, type SellerDemands,
} from '@/api/console/sell-demands'
import type { SellerOpportunity } from '@/api/console/sell-opportunities'
import { formatMoneyTrim } from '@/utils/format'
import { beijingShort } from '@/utils/keyBudget'
import { isEmbedLike } from '@/utils/model-kind'
import { actionLabel, opportunityTarget } from './opportunities'
import { canRespond, demandPage, demandQuery, eligibleCandidates, offerStatus } from './demands'

const props = defineProps<{ frozen: boolean; initialFilter: 'all' | 'ready' | 'stale'; opportunities: SellerOpportunity[] }>()
defineEmits<{ close: [] }>()
const query = ref('')
const model = ref('')
const filter = ref<'all' | 'mine' | 'stale'>(props.initialFilter === 'stale' ? 'stale' : 'all')
const ready = ref(props.initialFilter === 'ready')
const alerts = ref(false)
const saving = ref(false)
const saveError = ref('')
const page = ref(1)
const size = 8
const refresh = ref(0)
const report = shallowRef<SellerDemands>()
const item = shallowRef<SellerDemand>()
const candidates = shallowRef<DemandCandidates>()
const choice = ref('')
const receipt = shallowRef<SellerDemandOffer>()
const loading = ref(false)
const error = ref('')
const expired = ref(false)
const sending = ref(false)
const frozen = computed(() => props.frozen || !!report.value?.frozen)
const empty = computed(() => {
  if (model.value) return '没有匹配的求购'
  if (filter.value === 'stale') return ready.value ? '暂无可重报的失效报价' : '进行中的求购里暂无失效报价'
  if (filter.value === 'mine') return ready.value ? '已回应的求购里暂无可重报的需求' : '进行中的求购里暂无我的回应'
  return ready.value ? '当前没有可回应的求购' : '暂无买家求购'
})
const rows = computed(() => item.value && candidates.value ? eligibleCandidates(item.value, candidates.value.items) : [])
const selected = computed(() => rows.value.find(q => q.price_id === choice.value))
const opportunity = computed(() => {
  const link = props.opportunities.find(row => row.model_code === item.value?.model_code)
  const to = link && opportunityTarget(link, frozen.value)
  return to ? { to, label: actionLabel[link.action] } : null
})

function search(value: string) {
  model.value = query.value = value.trim()
  page.value = 1
  refresh.value++
}

watch([item, page, refresh], async ([target], _, cleanup) => {
  const controller = new AbortController()
  const opts = { silent: true, signal: controller.signal }
  let timer: ReturnType<typeof setTimeout> | undefined
  cleanup(() => {
    clearTimeout(timer)
    controller.abort()
  })
  loading.value = true
  error.value = choice.value = ''
  candidates.value = receipt.value = undefined
  expired.value = false
  try {
    if (!target) {
      const next = await getSellerDemands(demandQuery(page.value, size, model.value,
        filter.value === 'mine', ready.value, filter.value === 'stale'), opts)
      if (opts.signal.aborted) return
      report.value = next
      alerts.value = next.alerts_enabled
      page.value = demandPage(page.value, next.total, size)
    } else if (!frozen.value) {
      const data = await getDemandCandidates(target.id, opts)
      if (opts.signal.aborted) return
      if (!canRespond(target, false, data.as_of)) {
        expired.value = true
        return
      }
      candidates.value = data
      timer = setTimeout(() => { expired.value = true }, Date.parse(target.expires_at) - Date.parse(data.as_of))
    }
  } catch (e) {
    if (!opts.signal.aborted) error.value = isApiError(e) ? e.display : '暂时无法读取，请重试。'
  } finally {
    if (!opts.signal.aborted) loading.value = false
  }
}, { immediate: true })

const submission = new AbortController()
onBeforeUnmount(() => submission.abort())
async function toggleAlerts() {
  if (saving.value || loading.value || !report.value || (frozen.value && !alerts.value)) return
  saving.value = true
  saveError.value = ''
  try {
    const result = await setDemandAlerts(!alerts.value, { silent: true, signal: submission.signal })
    alerts.value = result.enabled
    refresh.value++
  } catch (e) {
    if (!submission.signal.aborted) saveError.value = isApiError(e) ? e.display : '未能确认提醒设置，请刷新核对。'
  } finally {
    saving.value = false
  }
}

async function submit() {
  const target = item.value
  const listing = selected.value
  if (!target || !listing || sending.value || receipt.value || expired.value || frozen.value || loading.value || error.value) return
  sending.value = true
  try {
    const offer = await respondToDemand(target.id, listing, { silent: true, signal: submission.signal })
    if (!submission.signal.aborted) receipt.value = offer
  } catch (e) {
    // 超时或变价后不沿用上次勾选的版本。返回需求列表可重新核对是否已成功回应。
    if (!submission.signal.aborted) {
      choice.value = ''
      error.value = isApiError(e) ? e.display : '提交结果待确认，请返回列表核对。'
    }
  } finally {
    sending.value = false
  }
}

function price(kind: SellerDemand['kind'], input: number, output: number) {
  const base = '输入 ' + formatMoneyTrim(input)
  return isEmbedLike(kind) ? base : base + ' · 输出 ' + formatMoneyTrim(output)
}
</script>

<template>
  <a-drawer :visible="true" title="买家求购" width="min(620px, 100vw)" :footer="false" :closable="!sending"
    :mask-closable="!sending" :esc-to-close="!sending" @cancel="!sending && $emit('close')">
    <section class="demands">
      <div v-if="!item" class="demands__search">
        <a-input v-model="query" placeholder="搜索模型" aria-label="搜索求购模型" allow-clear @clear="search('')" @press-enter="search(query)" />
        <a-button @click="search(query)">搜索</a-button>
        <a-link :loading="loading" @click="refresh++">刷新</a-link>
      </div>
      <a-link v-else :disabled="sending" @click="item = undefined">‹ 返回求购列表</a-link>
      <p v-if="frozen">卖出已冻结，仅可查看。</p>
      <div class="demands__units">
        <small>元 / 百万 Token · 北京时间</small>
        <div v-if="!item" class="demands__filters">
          <a-radio-group v-model="filter" type="button" size="small" aria-label="我的报价" @change="search(query)">
            <a-radio value="all">全部</a-radio>
            <a-radio value="mine">我已回应</a-radio>
            <a-radio value="stale">报价失效</a-radio>
          </a-radio-group>
          <a-checkbox v-model="ready" @change="search(query)">可回应</a-checkbox>
        </div>
      </div>
      <div v-if="!item && report && !error" class="demands__units">
        <label for="ready-alert">可回应时提醒我 <small>站内信，每小时最多一条</small></label>
        <a-switch id="ready-alert" :model-value="alerts" :loading="saving" :disabled="loading || (frozen && !alerts)"
          aria-label="可回应时提醒我" @change="toggleAlerts" />
        <span v-if="saveError" role="alert" class="warn">{{ saveError }}</span>
      </div>
      <div v-if="loading" role="status">正在读取{{ item ? '符合要求的挂牌' : '买家求购' }}…</div>
      <a-alert v-else-if="error" type="error">{{ error }}</a-alert>
      <template v-else-if="!item && report">
        <a-empty v-if="!report.items.length" :description="empty" />
        <article v-for="d in report.items" :key="d.id" class="demands__row">
          <div>
            <b>{{ d.model_code }}</b> <small v-if="d.ready && !frozen && !ready" class="ok">{{ d.offer ? '可重报' : '可回应' }}</small>
            <div>上限 · {{ price(d.kind, d.max_in_micros_per_m, d.max_out_micros_per_m) }}</div>
            <div v-if="d.offer" :class="d.offer.active ? 'ok' : 'warn'">
              {{ offerStatus(d.offer) }} @{{ d.offer.short_code }} · {{ price(d.kind, d.offer.price_in_micros_per_m, d.offer.price_out_micros_per_m) }}
            </div>
            <small>{{ beijingShort(d.created_at) }} 发布 · {{ beijingShort(d.expires_at) }} 截止</small>
          </div>
          <a-button v-if="canRespond(d, frozen, report.as_of)" size="small" type="outline" @click="item = d">{{ !d.ready ? '查看条件' : d.offer ? '重新回应' : '选择报价' }}</a-button>
        </article>
        <a-pagination v-if="report.total > size" v-model:current="page" :page-size="size" :total="report.total" simple size="small" />
      </template>
      <template v-else-if="item">
        <article>
          <b>{{ item.model_code }}</b>
          <div>上限 · {{ price(item.kind, item.max_in_micros_per_m, item.max_out_micros_per_m) }}</div>
          <div v-if="item.offer && !receipt" class="warn">
            {{ offerStatus(item.offer) }} @{{ item.offer.short_code }} · {{ price(item.kind, item.offer.price_in_micros_per_m, item.offer.price_out_micros_per_m) }}
          </div>
          <small>{{ beijingShort(item.expires_at) }} 截止</small>
        </article>
        <a-alert v-if="receipt" :type="receipt.active ? 'success' : 'warning'">
          {{ receipt.active ? '已回应' : '报价已失效' }} @{{ receipt.short_code }} · {{ price(item.kind, receipt.price_in_micros_per_m, receipt.price_out_micros_per_m) }}
        </a-alert>
        <p v-else-if="expired">求购已到期，请返回列表查看其他需求。</p>
        <template v-else-if="!frozen && candidates">
          <b>我的在售报价</b>
          <p>仅列出已验真、符合价格上限且无需买家承担附加提示词费用的挂牌。</p>
          <template v-if="rows.length">
            <div class="demands__choices">
              <label v-for="q in rows" :key="q.price_id" class="demands__choice">
                <input v-model="choice" type="radio" name="demand-price" :value="q.price_id" :disabled="sending" />
                <span>@{{ q.short_code }} · {{ q.asset_name }}<br />{{ price(item.kind, q.price_in_micros_per_m, q.price_out_micros_per_m) }}</span>
              </label>
            </div>
            <small v-if="candidates.truncated">仅显示前 {{ candidates.items.length }} 份报价</small>
            <p>{{ item.offer ? '确认后替换原回应，将' : '将' }}{{ selected ? ' @' + selected.short_code + ' ' : '所选' }}报价发给买家，不改价、不锁价。变价后需重新回应。</p>
            <a-button type="primary" :disabled="!selected || sending" :loading="sending" @click="submit">确认回应</a-button>
          </template>
          <template v-else>
            <p>这个模型暂时没有符合条件的挂牌。</p>
            <router-link v-if="opportunity" :to="opportunity.to">{{ opportunity.label }}</router-link>
            <router-link v-else :to="{ path: '/sell/listings', query: { model: item.model_code } }">查看我的挂牌</router-link>
          </template>
        </template>
      </template>
    </section>
  </a-drawer>
</template>

<style scoped>
.demands { color: var(--st-text-2); line-height: 1.7; font-size: 13px; overflow-wrap: anywhere; font-variant-numeric: tabular-nums; }
.demands__search, .demands__row, .demands__choice, .demands__units { display: flex; align-items: center; gap: 8px 12px; }
.demands__search :deep(.arco-input-wrapper) { min-width: 0; flex: 1; }
.demands__row, .demands__units { flex-wrap: wrap; justify-content: space-between; }
.demands__units { margin: 10px 0; }
.demands__filters { display: flex; align-items: center; flex-wrap: wrap; gap: 6px; }
.demands__units .warn { flex-basis: 100%; }
.demands__units label { max-width: calc(100% - 60px); }
.demands article { border-top: 1px solid var(--st-table-line); padding: 14px 0; }
.demands b { font-size: 14px; color: var(--st-text-1); }
.demands p, .demands small { font-size: 12px; color: var(--st-text-3); }
.demands p { margin: 8px 0 14px; }
.demands__choices { max-height: min(44vh, 380px); overflow-y: auto; }
.demands__choice { cursor: pointer; border: 1px solid var(--st-table-line); padding: 10px 12px; border-radius: 6px; margin: 8px 0; }
.demands__choice:has(:checked) { border-color: var(--st-primary-fill); background: rgb(var(--primary-1)); }
.demands__choice input { flex-shrink: 0; accent-color: var(--st-primary-fill); }
.demands .ok { color: var(--st-success); }
.demands .warn { color: var(--st-warning); }
.demands a { color: var(--st-primary-fill); }
.demands :deep(.arco-pagination) { justify-content: center; }
</style>
