<script setup lang="ts">
/**
 * 全站状态页 /status（游客可看）：GET /api/market/status（后端缓存 60 秒，页面每 60 秒静默刷新）。
 * - 顶部：全站一句话（有进行中的 major / outage 事故或有模型异常时降档）
 * - 事故公告：进行中的在前，近 14 天恢复的在后；每条有影响程度、受影响模型、开始 / 恢复时间、进展更新
 * - 模型：近 24 小时、近 7 天可用率与首字延迟，近 7 天每日色条；点开看各在售挂牌（短码进可信报告）
 * 可用率 = 成功率（不含 429）；样本不足显示「样本不足」，不当作故障。
 */
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { IconDown, IconRight, IconSearch } from '@arco-design/web-vue/es/icon'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import SourceTag from '@/components/SourceTag.vue'
import ProbeMark from '@/components/ProbeMark.vue'
import { getStatusPage, type Incident, type StatusModel, type StatusPage } from '@/api/market'
import { isApiError } from '@/api/errors'
import { formatClock, formatDateTimeShort, formatLatency, formatNumber } from '@/utils/format'
import { IMPACT_COLOR, IMPACT_TEXT, LEVEL_TEXT, OVERALL_TEXT, availText, dayTip } from '@/utils/status-page'

const router = useRouter()
const data = ref<StatusPage | null>(null)
const loading = ref(true)
const err = ref('')
const kw = ref('')
const open = ref<Set<string>>(new Set())

async function load(silent = false) {
  if (!silent) loading.value = true
  try {
    data.value = await getStatusPage({ silent: true })
    err.value = ''
  } catch (e) {
    if (!data.value) err.value = isApiError(e) ? e.display : '状态加载失败'
  } finally {
    loading.value = false
  }
}
let timer: ReturnType<typeof setInterval> | undefined
onMounted(() => {
  load()
  timer = setInterval(() => {
    if (document.visibilityState === 'visible') load(true)
  }, 60_000)
})
onBeforeUnmount(() => timer && clearInterval(timer))

const models = computed(() => {
  const k = kw.value.trim().toLowerCase()
  const all = data.value?.models ?? []
  return k ? all.filter((m) => [m.model_code, m.display_name, m.vendor].some((s) => (s || '').toLowerCase().includes(k))) : all
})
const active = computed(() => (data.value?.incidents ?? []).filter((x) => x.active))
const past = computed(() => (data.value?.incidents ?? []).filter((x) => !x.active))
const incidentById = computed(() => new Map((data.value?.incidents ?? []).map((x) => [x.id, x])))

function toggle(code: string) {
  const s = new Set(open.value)
  if (s.has(code)) s.delete(code)
  else s.add(code)
  open.value = s
}
const scopeText = (x: Incident) => (x.models.length ? x.models.join('、') : '全站')
function modelIncidents(m: StatusModel): Incident[] {
  return m.incident_ids.map((id) => incidentById.value.get(id)).filter((x): x is Incident => !!x)
}
</script>

<template>
  <div class="st-page status">
    <PageHeader title="服务状态" description="各模型近 24 小时、近 7 天的可用率与首字延迟，以及平台发布的事故公告。" />

    <a-alert v-if="err" type="error">
      {{ err }}
      <template #action><a-button size="mini" @click="load()">重试</a-button></template>
    </a-alert>

    <a-skeleton v-if="loading && !data" animation>
      <a-skeleton-line :rows="6" :line-height="36" />
    </a-skeleton>

    <template v-else-if="data">
      <!-- 全站 -->
      <div class="st-card status__overall" :class="`status__overall--${data.level}`">
        <span class="status__dot" :class="`status__dot--${data.level}`" />
        <span class="status__overall-text">{{ OVERALL_TEXT[data.level] ?? data.level }}</span>
        <span class="status__updated">更新于 {{ formatClock(data.computed_at) }}</span>
      </div>

      <!-- 事故公告 -->
      <div v-if="active.length || past.length" class="st-card">
        <div class="status__h">事故公告</div>
        <div v-for="x in [...active, ...past]" :key="x.id" class="status__inc">
          <div class="status__inc-head">
            <a-tag size="small" :class="`st-tag st-tag--${x.active ? IMPACT_COLOR[x.impact] : 'green'}`">
              {{ x.active ? IMPACT_TEXT[x.impact] : '已恢复' }}
            </a-tag>
            <span class="status__inc-title">{{ x.title }}</span>
          </div>
          <div class="status__inc-meta">
            影响：{{ scopeText(x) }} · 开始 {{ formatDateTimeShort(x.started_at) }}
            <template v-if="x.resolved_at"> · 恢复 {{ formatDateTimeShort(x.resolved_at) }}</template>
          </div>
          <div v-if="x.body" class="status__inc-body">{{ x.body }}</div>
          <ul v-if="x.updates.length" class="status__inc-updates">
            <li v-for="u in x.updates" :key="u.id">
              <span class="status__inc-time">{{ formatDateTimeShort(u.created_at) }}</span>{{ u.body }}
            </li>
          </ul>
        </div>
      </div>

      <!-- 模型 -->
      <div class="st-card">
        <div class="status__toolbar">
          <div class="status__h">模型</div>
          <a-input v-model="kw" allow-clear placeholder="搜索模型名、厂商" class="status__search">
            <template #prefix><IconSearch /></template>
          </a-input>
        </div>
        <EmptyState v-if="!models.length" compact :title="kw ? '没有匹配的模型' : '暂无在售模型'" />
        <div v-else class="status__table">
          <div class="status__row status__row--head">
            <span>模型</span>
            <span class="r">24 小时可用率</span>
            <span class="r">24 小时首字延迟</span>
            <span class="r">7 天可用率</span>
            <span class="r">7 天首字延迟</span>
            <span>近 7 天</span>
          </div>
          <template v-for="m in models" :key="m.model_code">
            <div class="status__row status__row--model" @click="toggle(m.model_code)">
              <span class="status__model">
                <component :is="open.has(m.model_code) ? IconDown : IconRight" class="status__caret" />
                <span class="status__dot" :class="`status__dot--${m.level}`" />
                <span class="status__name">{{ m.model_code }}</span>
                <span class="status__vendor">{{ m.vendor }}</span>
                <a-tooltip v-for="x in modelIncidents(m)" :key="x.id" :content="x.title" mini>
                  <a-tag size="small" :class="`st-tag st-tag--${IMPACT_COLOR[x.impact]}`">事故</a-tag>
                </a-tooltip>
              </span>
              <span class="r st-num" data-label="24 小时可用率">
                <a-tooltip :content="`${formatNumber(m.sample_n_24h)} 次请求${m.err_429_n_24h ? `（其中 ${formatNumber(m.err_429_n_24h)} 次 429）` : ''}；可用率不含 429`" mini>
                  <span :class="`lv--${m.level}`">{{ m.availability_24h_ppm === null ? '样本不足' : availText(m.availability_24h_ppm) }}</span>
                </a-tooltip>
                <ProbeMark v-if="m.source_24h === 'probe'" :n="m.probe_n_24h" />
              </span>
              <span class="r st-num" data-label="24 小时首字延迟">{{ formatLatency(m.ttft_p50_24h_ms) }}</span>
              <span class="r st-num" data-label="7 天可用率">{{ m.availability_7d_ppm === null ? '样本不足' : availText(m.availability_7d_ppm) }}<ProbeMark v-if="m.source_7d === 'probe'" :n="m.probe_n_7d" window="近 7 天" /></span>
              <span class="r st-num" data-label="7 天首字延迟">{{ formatLatency(m.ttft_p50_7d_ms) }}</span>
              <span class="status__bars">
                <a-tooltip v-for="d in m.daily" :key="d.day" :content="dayTip(d)" mini>
                  <span class="status__bar" :class="`status__bar--${d.sample_n || d.source === 'probe' ? d.level : 'none'}`" />
                </a-tooltip>
              </span>
            </div>
            <template v-if="open.has(m.model_code)">
              <div v-for="l in m.listings" :key="l.short_code" class="status__row status__row--listing">
                <span class="status__listing">
                  <span class="status__dot" :class="`status__dot--${l.level}`" />
                  <a-link @click.stop="router.push(`/trust/${l.short_code}`)">{{ l.short_code }}</a-link>
                  <span class="status__vendor">{{ l.asset_name }}</span>
                  <SourceTag :source="l.source_tag" />
                </span>
                <span class="r st-num" data-label="24 小时可用率">{{ l.availability_24h_ppm === null ? '样本不足' : availText(l.availability_24h_ppm) }}<ProbeMark v-if="l.source_24h === 'probe'" :n="l.probe_n_24h" /></span>
                <span class="r st-num" data-label="24 小时首字延迟">{{ formatLatency(l.ttft_p50_24h_ms) }}</span>
                <span class="r st-num" data-label="7 天可用率">{{ l.availability_7d_ppm === null ? '样本不足' : availText(l.availability_7d_ppm) }}<ProbeMark v-if="l.source_7d === 'probe'" :n="l.probe_n_7d" window="近 7 天" /></span>
                <span class="r st-num" data-label="7 天首字延迟">{{ formatLatency(l.ttft_p50_7d_ms) }}</span>
                <span class="status__vendor">{{ LEVEL_TEXT[l.level] }}</span>
              </div>
              <div v-if="!m.listings.length" class="status__row status__row--listing"><span class="status__vendor">没有在售挂牌</span></div>
            </template>
          </template>
        </div>
      </div>

      <div class="status__foot">
        可用率 = 成功请求 ÷（请求 − 被限流 429），优先按真实买家请求计算（不含验真与抽检）；买家请求少于 {{ data.min_samples }} 次时改用平台探测（存活探测与例行抽检）的结果，数字后标「探测」；两者都不足显示「样本不足」。
        档位：≥ 95% <span class="lv--ok">{{ LEVEL_TEXT.ok }}</span>，80%～95% <span class="lv--degraded">{{ LEVEL_TEXT.degraded }}</span>，&lt; 80%
        <span class="lv--poor">{{ LEVEL_TEXT.poor }}</span>。首字延迟取中位数（P50）。每日统计按北京时间自然日。
      </div>
    </template>
  </div>
</template>

<style scoped>
.status { display: flex; flex-direction: column; gap: 16px; }
.status__overall { display: flex; align-items: center; gap: 10px; padding: 16px 20px; }
.status__overall-text { font-size: 16px; font-weight: 600; color: var(--st-text-1); }
.status__updated { margin-left: auto; font-size: 12px; color: var(--st-text-3); }
.status__overall--ok { background: var(--st-success-light); }
.status__overall--degraded { background: var(--st-warning-light); }
.status__overall--poor { background: var(--st-danger-light); }
.status__h { font-size: 15px; font-weight: 600; color: var(--st-text-1); margin-bottom: 8px; }
.status__dot { width: 8px; height: 8px; border-radius: 50%; display: inline-block; flex: none; background: var(--st-text-4); }
.status__dot--ok { background: var(--st-success); }
.status__dot--degraded { background: var(--st-warning); }
.status__dot--poor { background: var(--st-danger); }
.status__inc { padding: 10px 0; border-top: 1px solid var(--st-table-line); }
.status__inc:first-of-type { border-top: none; }
.status__inc-head { display: flex; align-items: center; gap: 8px; }
.status__inc-title { font-weight: 600; color: var(--st-text-1); }
.status__inc-meta { font-size: 12px; color: var(--st-text-3); margin-top: 4px; }
.status__inc-body { font-size: 13px; color: var(--st-text-2); margin-top: 6px; white-space: pre-wrap; }
.status__inc-updates { margin: 6px 0 0; padding-left: 16px; font-size: 13px; color: var(--st-text-2); }
.status__inc-time { color: var(--st-text-3); margin-right: 8px; }
.status__toolbar { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-bottom: 8px; }
.status__search { width: 240px; }
.status__table { overflow-x: auto; }
.status__row {
  display: grid;
  grid-template-columns: minmax(260px, 2fr) repeat(4, minmax(96px, 1fr)) 140px;
  align-items: center;
  gap: 8px;
  padding: 10px 8px;
  border-top: 1px solid var(--st-table-line);
  min-width: 820px;
  font-size: 13px;
}
.status__row--head { font-size: 12px; color: var(--st-text-3); border-top: none; }
.status__row--model { cursor: pointer; }
.status__row--model:hover { background: var(--st-row-hover); }
.status__row--listing { background: var(--st-bg-page); padding-left: 40px; }
.status__model, .status__listing { display: flex; align-items: center; gap: 8px; min-width: 0; }
.status__caret { color: var(--st-text-3); flex: none; }
.status__name { font-weight: 600; color: var(--st-text-1); }
.status__vendor { font-size: 12px; color: var(--st-text-3); }
.r { text-align: right; }
.status__bars { display: inline-flex; gap: 3px; }
.status__bar { width: 14px; height: 22px; border-radius: 3px; background: var(--st-table-line); display: inline-block; }
.status__bar--ok { background: var(--st-success); }
.status__bar--degraded { background: var(--st-warning); }
.status__bar--poor { background: var(--st-danger); }
.status__bar--unknown { background: var(--st-text-4); }
.lv--ok { color: var(--st-success); }
.lv--degraded { color: var(--st-warning); }
.lv--poor { color: var(--st-danger); }
.lv--unknown { color: var(--st-text-3); }
.status__foot { font-size: 12px; color: var(--st-text-3); line-height: 20px; }
@media (max-width: 767px) {
  .status__search { width: 100%; }
  .status__toolbar { flex-direction: column; align-items: stretch; }
  /* 手机上每行改两行卡片（第一行模型与近 7 天色条，第二行四项指标、指标名写在数值上方），不再左右滑动 */
  .status__table { overflow-x: visible; }
  .status__row {
    min-width: 0;
    grid-template-columns: repeat(4, minmax(0, 1fr));
    grid-template-areas: 'main main main side' 'm1 m2 m3 m4';
    row-gap: 6px;
  }
  .status__row--head { display: none; }
  .status__row--listing { padding-left: 16px; }
  .status__row > :nth-child(1) { grid-area: main; flex-wrap: wrap; }
  .status__row > :nth-child(2) { grid-area: m1; }
  .status__row > :nth-child(3) { grid-area: m2; }
  .status__row > :nth-child(4) { grid-area: m3; }
  .status__row > :nth-child(5) { grid-area: m4; }
  .status__row > :nth-child(6) { grid-area: side; justify-self: end; }
  .status__row > .r { text-align: left; }
  .status__row > .r::before { content: attr(data-label); display: block; font-size: 11px; line-height: 16px; color: var(--st-text-3); }
  .status__bars { gap: 2px; }
  .status__bar { width: 7px; height: 18px; }
}
</style>
