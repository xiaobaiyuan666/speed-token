<script setup lang="ts">
/**
 * 运营总览
 * 「大盘」：GET /admin/overview?range=（金额类卡片、交易趋势金额维度、模型成交 TOP 5、卖家成交排行只给财务、超管；
 * 挂牌健康度、验真与抽检只给运营、超管；待办按角色），「引擎与对账」：Overview/EngineTab.vue。
 * 时间范围控制除「待办事项」「验真与抽检」和「引擎与对账」以外的区块。
 * 待办在工作台（/admin/workbench）处理，本页不再重复列出。统计卡片抽成 Overview/StatCards.vue，与工作台「经营数据」共用。
 * 本页不在菜单里，从工作台「查看报表」进入，地址不变；「引擎与对账」移到运行状态（/admin/system-status?tab=engine），
 * 旧地址 ?tab=engine 由路由重定向（utils/admin-nav.ts overviewEngineTarget）。
 */
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import Money from '@/components/Money.vue'
import SourceTag from '@/components/SourceTag.vue'
import StatusTag from '@/components/StatusTag.vue'
import { getAdminOverview, type AbnormalListing, type AdminOverview, type OverviewRange } from '@/api/admin/overview'
import { forcePauseListing } from '@/api/admin/reviews'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatFromNow, formatLatency, formatNumber, formatTime } from '@/utils/format'
import TrendChart from './Overview/TrendChart.vue'
import StatCards from './Overview/StatCards.vue'
import FunnelCard from './Overview/FunnelCard.vue'
import GiftFlowDrawer from './Overview/GiftFlowDrawer.vue'
import MarketCashDrawer from './Overview/MarketCashDrawer.vue'
import type { TrendDim } from './Overview/trend'
import EngineTab from './Overview/EngineTab.vue'
import ReasonModal from '@/components/ReasonModal.vue'
import { QUALITY_TIER, REVIEWABLE_PAUSE, VERDICT_LABEL, kycTypeLabel, ppmPct, up } from './Reviews/helpers'
import { successPct } from '@/utils/trust'

const route = useRoute()
const router = useRouter()
const admin = useAdminSessionStore()

const tab = ref<'board' | 'engine'>(route.query.tab === 'engine' ? 'engine' : 'board')
watch(tab, (t) => router.replace({ query: { ...route.query, tab: t === 'engine' ? 'engine' : undefined } }))
watch(
  () => route.query.tab,
  (t) => (tab.value = t === 'engine' ? 'engine' : 'board'),
)

const initialRange = route.query.range
const range = ref<OverviewRange>(initialRange === '7d' || initialRange === '30d' ? initialRange : 'today')
const custom = ref<string[]>([])
const data = ref<AdminOverview | null>(null)
const loading = ref(false)
const error = ref('')
const engineRef = ref<InstanceType<typeof EngineTab> | null>(null)

const money = computed(() => (data.value ? data.value.cards.gross_micros !== null : admin.hasRole(['finance'])))
const ops = computed(() => (data.value ? data.value.health !== null : admin.hasRole(['ops'])))

let latestLoad = 0
async function load() {
  const id = ++latestLoad
  if (range.value === 'custom' && custom.value?.length !== 2) {
    loading.value = false
    return
  }
  loading.value = true
  error.value = ''
  try {
    const report = await getAdminOverview({
      silent: true,
      query: { range: range.value, from: range.value === 'custom' ? custom.value[0] : undefined, to: range.value === 'custom' ? custom.value[1] : undefined },
    })
    if (id === latestLoad) data.value = report
  } catch (e) {
    if (id !== latestLoad) return
    error.value = (e as { display?: string }).display ?? '加载失败'
  } finally {
    if (id === latestLoad) loading.value = false
  }
}
function onRefresh() {
  if (tab.value === 'engine') engineRef.value?.refresh(true)
  else load()
}
watch(range, (r) => {
  const next = r === '7d' || r === '30d' ? r : undefined
  if (route.query.range !== next) void router.replace({ query: { ...route.query, range: next } })
  load()
})
onMounted(load)

/** 体验额度没发的原因（防薅，只记录不处置） */
const TRIAL_SKIP: Record<string, string> = { device: '同设备', ip_daily: '同 IP 超当天上限', daily_total: '当天合计到顶', no_device: '无设备标识', disabled: '已关闭', related: '关联账号' }
const trialSkipText = computed(() =>
  Object.entries(data.value?.trial_credit?.skipped ?? {})
    .filter(([, n]) => n > 0)
    .map(([k, n]) => `${TRIAL_SKIP[k] ?? k} ${n} 次`)
    .join('，'),
)
function go(to?: string) {
  if (to) router.push(to)
}

/* ---------------- 交易趋势 ---------------- */
const dim = ref<TrendDim>('req_n')
const dimOptions = computed(() => {
  const all: { label: string; value: TrendDim; money: boolean }[] = [
    { label: '成交额', value: 'gross_micros', money: true },
    { label: '服务费', value: 'platform_fee_micros', money: true },
    { label: '充值额', value: 'recharge_micros', money: true },
    { label: '转入余额', value: 'income_transfer_micros', money: true },
    { label: '请求数', value: 'req_n', money: false },
  ]
  return all.filter((d) => !d.money || money.value)
})
// 首次拿到数据：有金额权限默认看成交额，否则看请求数
watch(data, (d, old) => {
  if (d && !old) dim.value = money.value ? 'gross_micros' : 'req_n'
})

/* ---------------- 挂牌健康度 ---------------- */
const health = computed(() => data.value?.health ?? null)
function seg(n: number) {
  const t = health.value?.total || 0
  return t ? `${(n / t) * 100}%` : '0%'
}
function abnormalState(a: AbnormalListing) {
  if (a.status === 'paused') return null
  return QUALITY_TIER[a.quality_tier] ?? { label: a.quality_tier, color: 'gray' }
}
const pauseModal = ref(false)
const pausing = ref<AbnormalListing | null>(null)
function onForcePause(a: AbnormalListing) {
  pausing.value = a
  pauseModal.value = true
}
async function doPause(reason: string) {
  if (!pausing.value) return
  await forcePauseListing(pausing.value.listing_id, { reason })
  Message.success('已暂停')
  load()
}
function toListing(a: AbnormalListing) {
  router.push({ path: '/admin/reviews', query: { tab: a.status === 'paused' ? 'paused' : 'listed', model: a.model_code, q: a.asset_name } })
}

/* ---------------- TOP 5 / 排行 ---------------- */
const topModels = computed(() => data.value?.top_models ?? [])
const maxShare = computed(() => Math.max(1, ...topModels.value.map((m) => m.share_ppm ?? 0)))
/** 最大单一买家占比超过此值标红（「超过阈值」）：后端按配置 buyer_concentration_max_ppm 返回，旧后端没有时按默认 50% */
const CONCENTRATION_WARN_PPM = computed(() => data.value?.buyer_concentration_max_ppm ?? 500_000)

const rangeLabel = computed(() => {
  const d = data.value
  if (!d) return ''
  return d.from === d.to ? d.from : `${d.from} ~ ${d.to}`
})
</script>

<template>
  <div class="st-page">
    <PageHeader title="运营总览" description="看大盘、挂牌健康度。引擎实例、同步任务、对账水位与差异在「运行监控 › 运行与对账」。">
      <template #extra>
        <a-space class="ov-tools" wrap>
          <template v-if="tab === 'board'">
            <a-radio-group v-model="range" type="button">
              <a-radio value="today">今天</a-radio>
              <a-radio value="yesterday">昨天</a-radio>
              <a-radio value="7d">近7天</a-radio>
              <a-radio value="30d">近30天</a-radio>
              <a-radio value="custom">自定义</a-radio>
            </a-radio-group>
            <a-range-picker v-if="range === 'custom'" v-model="custom" style="width: 240px" :disabled-date="(d?: Date) => !!d && d.getTime() > Date.now()" @change="load" />
          </template>
          <a-button :loading="loading" @click="onRefresh"><template #icon><icon-refresh /></template>刷新</a-button>
        </a-space>
      </template>
    </PageHeader>

    <template v-if="tab === 'board'">
      <a-alert v-if="error" type="error">{{ error }}<template #action><a-button size="mini" @click="load">重试</a-button></template></a-alert>

      <a-spin :loading="loading && !data" class="ov-spin">
        <div v-if="data" class="ov">
          <!-- 统计卡片 -->
          <StatCards :data="data" />
          <div class="ov-range">
            <span>统计区间：{{ rangeLabel }}（北京时间）</span>
            <MarketCashDrawer v-if="money" :key="data.from + data.to" :from="data.from" :to="data.to" />
          </div>
          <!-- 转化漏斗（自带 7 / 30 / 90 天切换，不跟上面的统计区间） -->
          <FunnelCard />
          <div v-if="data.trial_credit" class="ov-trial">
            近 7 天体验额度：发放 {{ formatNumber(data.trial_credit.granted_users) }} 人 / <Money :value="data.trial_credit.granted_micros" />，
            已用 <Money :value="data.trial_credit.used_micros" />，其中充值转化 {{ formatNumber(data.trial_credit.converted_users) }} 人
            <span v-if="trialSkipText" class="ov-muted">（没发：{{ trialSkipText }}）</span>
            <GiftFlowDrawer v-if="money" />
          </div>

          <!-- 交易趋势 -->
          <div class="ov-row">
            <div class="st-card ov-main">
              <div class="st-section-title ov-head">
                <span>交易趋势</span>
                <a-radio-group v-model="dim" type="button" size="small">
                  <a-radio v-for="o in dimOptions" :key="o.value" :value="o.value">{{ o.label }}</a-radio>
                </a-radio-group>
              </div>
              <TrendChart v-if="data.trend.length" :points="data.trend" :dim="dim" />
              <EmptyState v-else compact title="该时间范围内没有数据" />
            </div>
          </div>

          <!-- 挂牌健康度 + 模型成交 TOP 5 -->
          <div v-if="ops || money" class="ov-row">
            <div v-if="ops && health" class="st-card ov-main">
              <div class="st-section-title ov-head">
                <span>挂牌健康度</span>
                <a-link @click="go('/admin/reviews?tab=listed')">查看全部 ></a-link>
              </div>
              <div class="ov-health-sum">
                未下架的挂牌 <b>{{ health.total }}</b> 个：正常 {{ health.normal }}、降权 {{ health.degraded }}、已暂停 {{ health.paused }}
                <span class="ov-muted">　来源分布：官方直连 {{ health.official }} · 中转 {{ health.relay }}</span>
              </div>
              <div class="ov-bar">
                <span class="ov-bar__seg ov-bar__seg--green" :style="{ width: seg(health.normal) }" />
                <span class="ov-bar__seg ov-bar__seg--orange" :style="{ width: seg(health.degraded) }" />
                <span class="ov-bar__seg ov-bar__seg--gray" :style="{ width: seg(health.paused) }" />
              </div>
              <a-table :data="health.abnormal" :pagination="false" size="small" row-key="listing_id" :scroll="{ x: 1240 }">
                <template #empty><EmptyState compact title="全部挂牌运行正常" /></template>
                <template #columns>
                  <a-table-column title="资产 / 模型" :width="190"><template #cell="{ record }"><div class="ov-ellipsis">{{ record.asset_name }}</div><div class="ov-muted st-num">{{ record.model_code }}</div></template></a-table-column>
                  <a-table-column title="卖家" :width="150"><template #cell="{ record }"><div class="ov-ellipsis ov-small" :title="record.seller_id">{{ record.seller_name || record.seller_id }}</div><div class="ov-muted ov-small">{{ kycTypeLabel(record.seller_kyc_type) }}</div></template></a-table-column>
                  <a-table-column title="来源" :width="80"><template #cell="{ record }"><SourceTag :source="record.source_tag" /></template></a-table-column>
                  <a-table-column title="近 1 小时成功率" :width="136" align="right"><template #cell="{ record }"><span class="st-num">{{ successPct(record.success_rate_1h_ppm) }}</span></template></a-table-column>
                  <a-table-column title="7 天成功率" :width="104" align="right"><template #cell="{ record }"><span class="st-num">{{ successPct(record.success_rate_7d_ppm) }}</span></template></a-table-column>
                  <a-table-column title="首字延迟" :width="92" align="right"><template #cell="{ record }"><span class="st-num">{{ formatLatency(record.ttft_p50_1h_ms) }}</span></template></a-table-column>
                  <a-table-column title="状态" :width="200">
                    <template #cell="{ record }">
                      <StatusTag v-if="record.status === 'paused'" kind="listing" :value="up(record.status)" :pause-reason="record.pause_reason" />
                      <a-tag v-else size="small" :class="['st-tag', `st-tag--${abnormalState(record)?.color}`]">{{ abnormalState(record)?.label }}</a-tag>
                    </template>
                  </a-table-column>
                  <a-table-column title="最近验真" :width="130">
                    <template #cell="{ record }">
                      <span v-if="record.last_verdict" :class="`ov-v-${VERDICT_LABEL[record.last_verdict]?.color}`">{{ VERDICT_LABEL[record.last_verdict]?.label }}</span>
                      <span v-else>—</span>
                      <span class="ov-muted ov-small"> · {{ record.last_verified_at ? formatFromNow(record.last_verified_at) : '—' }}</span>
                    </template>
                  </a-table-column>
                  <a-table-column title="操作" :width="140" fixed="right">
                    <template #cell="{ record }">
                      <a-space :size="2">
                        <a-button type="text" size="small" @click="toListing(record)">{{ record.status === 'paused' && REVIEWABLE_PAUSE.includes(record.pause_reason ?? '') ? '去复核' : '详情' }}</a-button>
                        <a-button v-if="record.status === 'listed'" type="text" size="small" status="danger" @click="onForcePause(record)">强制暂停</a-button>
                      </a-space>
                    </template>
                  </a-table-column>
                </template>
              </a-table>
            </div>
            <div v-if="money" class="st-card" :class="ops ? 'ov-side' : 'ov-main'">
              <div class="st-section-title">模型成交 TOP 5</div>
              <EmptyState v-if="!topModels.length" compact title="该时间范围内没有成交" />
              <div v-for="m in topModels" :key="m.model_code" class="ov-top">
                <div class="ov-top__row">
                  <span class="st-num">{{ m.model_code }}</span>
                  <span><Money :value="m.gross_micros" /> <span class="ov-muted ov-small">{{ ppmPct(m.share_ppm) }}</span></span>
                </div>
                <div class="ov-top__bar"><span :style="{ width: `${((m.share_ppm ?? 0) / maxShare) * 100}%` }" /></div>
              </div>
            </div>
          </div>

          <!-- 卖家成交排行 + 验真与抽检 -->
          <div v-if="money || ops" class="ov-row">
            <div v-if="money" class="st-card ov-main">
              <div class="st-section-title">卖家成交排行 TOP 10</div>
              <a-table :data="data.top_sellers ?? []" :pagination="false" size="small" row-key="seller_id" :scroll="{ x: 850 }">
                <template #empty><EmptyState compact title="该时间范围内没有成交" /></template>
                <template #columns>
                  <a-table-column title="排名" data-index="rank" :width="60" />
                  <a-table-column title="卖家" :width="170">
                    <template #cell="{ record }"><span v-if="record.self_operated">SpeedToken 自营</span><span v-else-if="record.seller_name" :title="record.seller_id">{{ record.seller_name }}</span><span v-else class="st-num">{{ record.seller_id }}</span></template>
                  </a-table-column>
                  <a-table-column title="实名" :width="70"><template #cell="{ record }">{{ record.self_operated ? '—' : kycTypeLabel(record.kyc_type) }}</template></a-table-column>
                  <a-table-column title="成交额" align="right" :width="100"><template #cell="{ record }"><Money :value="record.gross_micros" /></template></a-table-column>
                  <a-table-column title="平台服务费" align="right" :width="112"><template #cell="{ record }"><span v-if="record.self_operated" class="ov-muted">—（自营）</span><Money v-else :value="record.platform_fee_micros" /></template></a-table-column>
                  <a-table-column title="请求数" align="right" :width="80"><template #cell="{ record }"><span class="st-num">{{ formatNumber(record.req_n) }}</span></template></a-table-column>
                  <a-table-column title="7 天成功率" align="right" :width="104"><template #cell="{ record }"><span class="st-num">{{ successPct(record.success_rate_7d_ppm) }}</span></template></a-table-column>
                  <a-table-column title="最大单一买家占比" align="right" :width="152">
                    <template #cell="{ record }">
                      <span class="st-num" :class="{ 'ov-danger': (record.top_buyer_share_ppm ?? 0) > CONCENTRATION_WARN_PPM }">{{ ppmPct(record.top_buyer_share_ppm, 0) }}</span>
                    </template>
                  </a-table-column>
                </template>
              </a-table>
            </div>
            <div v-if="ops && data.verification" class="st-card" :class="money ? 'ov-side' : 'ov-main'">
              <div class="st-section-title">验真与抽检（今日）</div>
              <div class="ov-vs">
                <div class="ov-vs__item"><span>验真次数</span><b class="st-num">{{ formatNumber(data.verification.verify_runs) }}</b><span :class="data.verification.verify_failed ? 'ov-danger' : 'ov-muted'">失败 {{ data.verification.verify_failed }}</span></div>
                <div class="ov-vs__item"><span>在售挂牌抽检覆盖（24 小时）</span><b class="st-num">{{ data.verification.sampled_listings_24h }} / {{ data.verification.listed_listings }}</b></div>
                <div class="ov-vs__item"><span>模型一致性命中</span><b class="st-num" :class="{ 'ov-warn': data.verification.fingerprint_hits }">{{ data.verification.fingerprint_hits }}</b></div>
                <div class="ov-vs__item"><span>计量偏差告警</span><b class="st-num" :class="{ 'ov-warn': data.verification.meter_alerts }">{{ data.verification.meter_alerts }}</b></div>
                <div class="ov-vs__item"><span>按平台计数计费的请求</span><b class="st-num">{{ formatNumber(data.verification.platform_billed_n) }}</b></div>
                <div class="ov-vs__item"><span>按估算计费的请求</span><b class="st-num">{{ formatNumber(data.verification.estimated_n) }}</b></div>
              </div>
            </div>
          </div>
          <div class="ov-muted ov-small">数据更新于 {{ formatTime(new Date(), 'HH:mm:ss') }}；金额类区块只对财务、超管显示，挂牌健康度与验真抽检只对运营、超管显示。</div>
        </div>
      </a-spin>
    </template>

    <ReasonModal :min-length="2" audit v-model:visible="pauseModal" :title="`强制暂停　${pausing?.asset_name ?? ''} / ${pausing?.model_code ?? ''}`" label="暂停原因" ok-text="强制暂停" danger
      tip="仅暂停此挂牌，立即停止接单，卖家将收到暂停原因。"
      :quick="['模型一致性存疑，暂停复核', '计量偏差复核', '成功率持续过低', '卖家违规']" :action="doPause" />
  </div>
</template>

<style scoped>
.ov-tabs { margin-top: -4px; }
.ov-spin { display: block; min-height: 300px; }
.ov { display: flex; flex-direction: column; gap: 16px; }
.ov-range { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 8px; font-size: 12px; color: var(--st-text-3); margin-top: -8px; }
.ov-row { display: grid; grid-template-columns: minmax(0, 2fr) minmax(0, 1fr); gap: 16px; }
.ov-row > .ov-main:only-child { grid-column: 1 / -1; }
.ov-main, .ov-side { min-width: 0; }
.ov-head { display: flex; justify-content: space-between; align-items: center; }
.ov-health-sum { font-size: 13px; margin-bottom: 8px; }
.ov-bar { display: flex; height: 10px; border-radius: 5px; overflow: hidden; background: var(--st-table-line); margin-bottom: 12px; }
.ov-bar__seg--green { background: var(--st-success); }
.ov-bar__seg--orange { background: var(--st-warning); }
.ov-bar__seg--gray { background: var(--st-text-4); }
.ov-top { margin-bottom: 12px; }
.ov-top__row { display: flex; justify-content: space-between; font-size: 13px; margin-bottom: 4px; }
.ov-top__bar { height: 8px; background: var(--st-table-line); border-radius: 4px; overflow: hidden; }
.ov-top__bar span { display: block; height: 100%; background: var(--st-primary); border-radius: 4px; }
.ov-vs { display: grid; grid-template-columns: 1fr 1fr; gap: 12px; }
.ov-vs__item { display: flex; flex-direction: column; gap: 2px; font-size: 12px; color: var(--st-text-3); padding: 10px 12px; border: 1px solid var(--st-table-line); border-radius: 6px; }
.ov-vs__item b { font-size: 18px; font-weight: 400; color: var(--st-text-1); }
.ov-muted { color: var(--st-text-3); }
.ov-trial { margin: -6px 0 14px; font-size: 13px; color: var(--st-text-2); }
.ov-small { font-size: 12px; }
.ov-danger { color: var(--st-danger); }
@media (max-width: 767px) {
  .ov-tools { width: 100%; }
  .ov-tools :deep(.arco-radio-button-content) { padding: 0 6px; white-space: nowrap; }
  .ov-head { flex-wrap: wrap; gap: 6px; }
  .ov-row { grid-template-columns: minmax(0, 1fr); }
}
@media (max-width: 375px) {
  .ov-tools :deep(.arco-radio-button-content) { padding: 0 3px; font-size: 13px; }
}
.ov-warn { color: var(--st-warning) !important; }
.ov-ellipsis { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ov-v-green { color: var(--st-success); }
.ov-v-orange { color: var(--st-warning); }
.ov-v-red { color: var(--st-danger); }
</style>
