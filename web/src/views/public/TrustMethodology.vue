<script setup lang="ts">
/**
 * 可信报告方法说明（路由 /trust/methodology，游客可看）。
 * 文字、规则与阈值全部来自 GET /api/market/trust-methodology：文字里的参数名（如 ttft_slower_ppm）由 fillParams 代入当前系统设置值，
 * 运营改阈值不用改前端。另列卖家等级阈值表（grade_rules）与偏差规则表（rules）。
 */
import { computed, onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import { getMethodology, type Methodology } from '@/api/trust'
import { isApiError } from '@/api/errors'
import { GRADE_LABEL, GRADE_ORDER, GRADE_TONE, fillParams, ppmPct } from '@/utils/trust'

const router = useRouter()
const m = ref<Methodology | null>(null)
const loading = ref(true)
const err = ref('')

async function load() {
  loading.value = true
  err.value = ''
  try {
    m.value = await getMethodology({ silent: true })
  } catch (e) {
    err.value = isApiError(e) ? e.display : '加载失败'
  } finally {
    loading.value = false
  }
}
onMounted(load)

const params = computed<Record<string, number>>(() => ({
  ...((m.value?.grade_rules ?? {}) as Record<string, number>),
  ...((m.value?.params ?? {}) as unknown as Record<string, number>),
  min_samples: m.value?.min_samples ?? 0,
  metering_mismatch_warn_ppm: m.value?.meter_mismatch_warn_ppm ?? 20_000,
  watch_weight_ppm: m.value?.watch_weight_ppm ?? 500_000,
}))
const fill = (t: string, section?: string) => fillParams(t, section === 'grade' ? { ...params.value, ...gr.value } : params.value)

const gr = computed(() => (m.value?.grade_rules ?? {}) as Record<string, number>)
/** 等级阈值表：观察线（任一命中）与优选线（全部满足） */
const thresholds = computed(() => {
  const g = gr.value
  const pct = (k: string) => (g[k] !== undefined ? ppmPct(g[k]) : '—')
  const n = (k: string) => (g[k] !== undefined ? String(g[k]) : '—')
  return [
    { item: `成功率（${n('window_days')} 天）`, watch: `低于 ${pct('watch_success_below_ppm')}`, preferred: `≥ ${pct('preferred_success_ppm')}` },
    { item: '计量一致率', watch: `低于 ${pct('watch_meter_below_ppm')}`, preferred: `≥ ${pct('preferred_meter_ppm')}` },
    { item: '例行抽检通过率', watch: `低于 ${pct('watch_sampling_below_ppm')}`, preferred: `≥ ${pct('preferred_sampling_ppm')}，且抽检 ≥ ${n('min_checks')} 次` },
    { item: '成立的争议', watch: `超过 ${n('watch_dispute_upheld_above')} 笔，或比例超过 ${pct('watch_dispute_rate_above_ppm')}（已结案 ≥ ${n('min_disputes')} 笔）`, preferred: `不超过 ${n('preferred_dispute_upheld_max')} 笔` },
    { item: '经确认的违规处置', watch: `超过 ${n('watch_violations_above')} 次`, preferred: '没有' },
    { item: '首次上架至今', watch: '—', preferred: `满 ${n('preferred_min_days')} 天` },
    { item: '有效请求', watch: '—', preferred: `≥ ${n('preferred_min_requests')} 次（单个买家最多按 ${pct('buyer_share_ppm')} 计入）` },
    { item: '有成交的买家', watch: '—', preferred: `≥ ${n('preferred_min_buyers')} 个，且无待核实的异常交易` },
  ]
})
const rules = computed(() => Object.entries(m.value?.rules ?? {}).map(([code, text]) => ({ code, text: fill(text), info: text.startsWith('信息') })))
const flagRules = computed(() => rules.value.filter((r) => !r.info))
const infoRules = computed(() => rules.value.filter((r) => r.info))
</script>

<template>
  <div class="st-page tm">
    <PageHeader title="可信报告方法说明" :breadcrumb="['帮助中心', '可信报告方法说明']" description="可信报告各项指标的计算口径、偏差标注规则与卖家等级规则，阈值以平台当前设置为准。">
      <template #extra>
        <a-button @click="router.push('/sellers')">卖家列表</a-button>
      </template>
    </PageHeader>

    <a-skeleton v-if="loading" animation class="st-card"><a-skeleton-line :rows="8" /></a-skeleton>
    <div v-else-if="err || !m" class="st-card">
      <EmptyState title="加载失败" :description="err"><a-button type="primary" @click="load">重试</a-button></EmptyState>
    </div>

    <template v-else>
      <div class="st-card tm__box">
        <div class="st-section-title">原则</div>
        <ul class="tm__ul">
          <li v-for="(t, i) in m.principles" :key="i">{{ fill(t) }}</li>
        </ul>
      </div>

      <div v-for="s in m.sections" :id="s.key" :key="s.key" class="st-card">
        <div class="st-section-title">{{ s.title }}</div>
        <dl class="tm__dl">
          <template v-for="it in s.items" :key="it.key">
            <dt>{{ it.name }}</dt>
            <dd>{{ fill(it.how, s.key) }}</dd>
          </template>
        </dl>
        <template v-if="s.key === 'grade'">
          <div class="tm__labels">
            <span v-for="g in GRADE_ORDER" :key="g" class="tm__g" :class="`is-${GRADE_TONE[g]}`">{{ m.grade_labels?.[g] ?? GRADE_LABEL[g] }}</span>
          </div>
          <div class="tm__scroll">
            <table class="tm__table">
              <thead><tr><th>指标（近 {{ gr.window_days ?? 30 }} 天）</th><th>观察线（任一命中即观察）</th><th>优选线（全部满足才优选）</th></tr></thead>
              <tbody>
                <tr v-for="t in thresholds" :key="t.item"><td>{{ t.item }}</td><td>{{ t.watch }}</td><td>{{ t.preferred }}</td></tr>
              </tbody>
            </table>
          </div>
          <p class="tm__muted">
            新上架：首次上架不满 {{ gr.new_days ?? 14 }} 天或有效请求不足 {{ gr.min_requests ?? 200 }} 次。观察期间智能路由将降低该卖家挂牌的分配比例（× {{ ppmPct(m.watch_weight_ppm, 0) }}）。
          </p>
        </template>
      </div>

      <div class="st-card">
        <div class="st-section-title">偏差规则（报告里标出的项）</div>
        <div class="tm__scroll">
          <table class="tm__table">
            <thead><tr><th>标注条件</th></tr></thead>
            <tbody>
              <tr v-for="r in flagRules" :key="r.code"><td>{{ r.text }}</td></tr>
            </tbody>
          </table>
        </div>
        <div class="st-section-title tm__mt">说明项（不算偏差）</div>
        <ul class="tm__ul">
          <li v-for="r in infoRules" :key="r.code">{{ r.text.replace(/^信息：/, '') }}</li>
        </ul>
      </div>
    </template>
  </div>
</template>

<style scoped>
.tm { max-width: 1120px; width: 100%; margin: 0 auto; box-sizing: border-box; min-width: 0; }
.tm__box { border-left: 3px solid var(--st-primary-fill); }
.tm__ul { margin: 0; padding-left: 20px; font-size: 13px; line-height: 22px; display: flex; flex-direction: column; gap: 4px; }
.tm__dl { margin: 0; display: grid; grid-template-columns: 220px minmax(0, 1fr); gap: 8px 16px; font-size: 13px; line-height: 22px; }
.tm__dl dt { color: var(--st-text-2); font-weight: 600; }
.tm__dl dd { margin: 0; }
.tm__labels { display: flex; gap: 8px; margin: 12px 0 8px; flex-wrap: wrap; }
.tm__g { font-size: 12px; padding: 0 8px; border-radius: 3px; line-height: 20px; }
.tm__g.is-success { color: var(--st-success); background: var(--st-success-light); }
.tm__g.is-info { color: var(--st-text-2); background: var(--st-info-light); }
.tm__g.is-warning { color: var(--st-warning); background: var(--st-warning-light); }
.tm__g.is-danger { color: var(--st-danger); background: var(--st-danger-light); }
.tm__scroll { overflow-x: auto; -webkit-overflow-scrolling: touch; }
.tm__table { width: 100%; min-width: 520px; border-collapse: collapse; font-size: 13px; line-height: 20px; }
.tm__table th, .tm__table td { border-bottom: 1px solid var(--st-table-line); padding: 8px 10px; text-align: left; vertical-align: top; }
.tm__table th { background: var(--st-bg-page); color: var(--st-text-2); font-weight: 600; white-space: nowrap; }
.tm__muted { font-size: 12px; color: var(--st-text-3); margin: 8px 0 0; }
.tm__mt { margin-top: 16px; }
code { font-family: var(--st-mono); font-size: 12px; background: var(--st-bg-page); padding: 0 4px; border-radius: 3px; word-break: break-all; }
@media (max-width: 640px) {
  .tm__dl { grid-template-columns: minmax(0, 1fr); gap: 2px; }
  .tm__dl dd { margin-bottom: 8px; }
}
</style>
