<script setup lang="ts">
/**
 * 暂停待复核：计量、对账暂停只能运营复核解除；指纹、附加量暂停由系统自动重测、按条件自动恢复，
 * 只有系统判了例外（30 天内第二次、重测灰区或失败、认定程序进行中、卖家等级为观察、买家承担附加量且仍偏大或附加量不固定；卖家承担的附加量波动不再转人工）才要人工，
 * 卡片写明原因；系统自动重测中的排在最后、标「系统自动重测中」，也可以人工提前处理。系统把两轮指纹结论、前后附加量、
 * 暂停前成功率、同时段风控事件、卖家说明整理成一张复核单；附加量暂停在卖家已补说明且复测回到基线 20% 以内的标「建议解除」排最前。
 * 要对卖家采取冲正等措施的，点「发起违约认定」：带出挂牌和暂停时间立案，立案后跳到违约认定详情整理证据包。
 * 违约认定和挂牌暂停是两件事：立案后这里照旧可以解除或维持暂停。
 */
import { onMounted, ref } from 'vue'
import { useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import EmptyState from '@/components/EmptyState.vue'
import { forcePauseListing, listPausedReviews, unpauseListing, type PausedReview } from '@/api/admin/reviews'
import { PAUSE_REASON } from '@/utils/status'
import { formatTime } from '@/utils/format'
import { ppmPct } from './helpers'
import { successPct } from '@/utils/trust'
import { riskRuleLabel } from '../admin2/helpers'
import ReasonModal from '@/components/ReasonModal.vue'
import CreateCaseModal, { type CreateCasePrefill } from '../Cases/CreateCaseModal.vue'
import type { CaseDTO } from '@/api/admin/cases'

const emit = defineEmits<{ (e: 'changed'): void }>()
const rows = ref<PausedReview[]>([])
const loading = ref(false)
const loadError = ref('')

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    rows.value = (await listPausedReviews({ silent: true })).items ?? []
  } catch (e) {
    rows.value = []
    // 出错不能显示成「没有待复核的暂停」，否则会以为队列已经清空
    loadError.value = (e as { display?: string }).display ?? '加载失败'
  } finally {
    loading.value = false
  }
}
onMounted(load)

const pauseLabel = (x: string) => (PAUSE_REASON as Record<string, string>)[x] ?? x
const verdictText = (v: string | null) => (v === 'pass' ? '通过' : v === 'fail' ? '未通过' : v === 'gray' ? '存疑' : '—')
const hoursText = (h: number) => (h < 48 ? `${h} 小时` : `${Math.floor(h / 24)} 天 ${h % 24} 小时`)
const modal = ref({ visible: false, title: '', ok: '', danger: false, tip: '', action: async (_r: string) => undefined as unknown })
function onLift(r: PausedReview) {
  modal.value = {
    visible: true, title: `解除暂停　${r.listing_name} / ${r.model_code}`, ok: '解除暂停', danger: false,
    tip: r.pause_reason === 'overhead' ? '解除后以最近实测值作为附加提示词标准值，挂牌恢复上架。' : '解除后挂牌恢复上架。',
    action: async (x: string) => { await unpauseListing(r.listing_id, { reason: x }); Message.success('已解除暂停') },
  }
}
function onKeep(r: PausedReview) {
  modal.value = {
    visible: true, title: `维持暂停　${r.listing_name} / ${r.model_code}`, ok: '维持暂停', danger: true,
    tip: '改记为运营暂停（只有运营能解除），卖家会看到原因。暂停满 30 天自动下架。',
    action: async (x: string) => { await forcePauseListing(r.listing_id, { reason: x }); Message.success('已维持暂停') },
  }
}
function onDone() {
  load()
  emit('changed')
}

const router = useRouter()
const caseVisible = ref(false)
const casePrefill = ref<CreateCasePrefill | null>(null)
function onOpenCase(r: PausedReview) {
  casePrefill.value = {
    listing_id: r.listing_id,
    listing_label: `${r.listing_name} / ${r.model_code}${r.listing_short_code ? ' · ' + r.listing_short_code : ''}（${r.seller_name ?? r.seller_id}）`,
    paused_at: r.paused_at,
    pause_reason: r.pause_reason,
    pause_note: r.pause_note,
  }
  caseVisible.value = true
}
function onCaseCreated(c: CaseDTO) {
  void router.push({ path: '/admin/cases', query: { tab: 'active', id: c.id } })
}
</script>

<template>
  <div>
    <a-alert v-if="loadError" type="error" class="pr-error">
      加载失败：{{ loadError }}
      <template #action><a-button size="mini" @click="load">重试</a-button></template>
    </a-alert>
    <EmptyState v-else-if="!loading && !rows.length" title="没有待复核的暂停" />
    <a-spin :loading="loading" class="pr-list">
      <div v-for="r in rows" :key="r.listing_id" class="pr-card">
        <div class="pr-head">
          <a-tag v-if="r.auto_retest" size="small" class="st-tag st-tag--blue">系统自动重测中</a-tag>
          <a-tag v-else-if="r.suggest === 'lift'" size="small" class="st-tag st-tag--green">建议解除</a-tag>
          <b>{{ r.listing_name }}</b>
          <span class="st-num pr-sub">{{ r.model_code }}<span v-if="r.listing_short_code"> · {{ r.listing_short_code }}</span></span>
          <span class="pr-sub">{{ r.seller_name ?? '—' }}</span>
          <a-tag size="small" class="st-tag st-tag--orange">{{ pauseLabel(r.pause_reason) }}</a-tag>
          <span class="pr-sub">已暂停 {{ hoursText(r.paused_hours) }}（{{ formatTime(r.paused_at, 'MM-DD HH:mm') }} 起）</span>
          <span class="pr-ops">
            <a-button size="small" type="primary" @click="onLift(r)">解除暂停</a-button>
            <a-button size="small" status="danger" @click="onKeep(r)">维持暂停</a-button>
            <a-tooltip content="需冲正卖家收入时发起违约认定">
              <a-button size="small" @click="onOpenCase(r)">发起违约认定</a-button>
            </a-tooltip>
          </span>
        </div>
        <div v-if="r.auto_retest" class="pr-why">{{ r.pause_reason === 'fingerprint' ? '模型一致性需连续两次全量验真通过，且相隔至少 2 小时' : '系统将自动重测，通过后恢复上架' }}</div>
        <div v-else-if="r.human_reason" class="pr-why">转人工原因：{{ r.human_reason }}</div>
        <div v-else class="pr-why">系统建议：{{ r.suggest_reason }}</div>
        <a-descriptions :column="2" size="small" bordered>
          <a-descriptions-item label="最近两次模型一致性检测">
            <span v-if="!r.fingerprint_reports.length">—</span>
            <div v-for="f in r.fingerprint_reports" :key="f.report_id" class="st-num">
              {{ formatTime(f.finished_at, 'MM-DD HH:mm') }} {{ verdictText(f.verdict) }}<span v-if="f.suspicion_score !== null">（异常评分 {{ f.suspicion_score }}）</span>
            </div>
          </a-descriptions-item>
          <a-descriptions-item label="暂停前 24 小时成功率">{{ successPct(r.success_rate_ppm_before) }}</a-descriptions-item>
          <a-descriptions-item v-if="r.overhead" label="附加提示词（标准值 / 生效值 / 最近实测）">
            <span class="st-num">{{ r.overhead.baseline_tokens ?? '—' }} / {{ r.overhead.effective_tokens ?? '—' }} / {{ r.overhead.last_tokens ?? '—' }}</span>
            <span v-if="r.overhead.deviation_ppm !== null" class="pr-sub">（较标准值 {{ r.overhead.deviation_ppm >= 0 ? '+' : '' }}{{ ppmPct(r.overhead.deviation_ppm, 0) }}）</span>
            <span class="pr-sub">{{ r.overhead.retested_after_pause ? '暂停后已复测' : '暂停后未复测' }}</span>
          </a-descriptions-item>
          <a-descriptions-item label="同时段风控事件">
            <span v-if="!r.risk_events.length">—</span>
            <div v-for="(e, i) in r.risk_events" :key="i" class="pr-sub">{{ formatTime(e.created_at, 'MM-DD HH:mm') }} {{ riskRuleLabel(e.rule_code) }}</div>
          </a-descriptions-item>
          <a-descriptions-item label="卖家说明" :span="2">
            <span v-if="!r.seller_note" class="pr-sub">卖家未提交说明</span>
            <span v-else>{{ r.seller_note.note }}<span class="pr-sub">（{{ formatTime(r.seller_note.created_at, 'MM-DD HH:mm') }}，附件 {{ r.seller_note.file_keys.length }} 个）</span></span>
          </a-descriptions-item>
        </a-descriptions>
      </div>
    </a-spin>
    <ReasonModal
      :min-length="2"
      audit
      v-model:visible="modal.visible"
      :title="modal.title"
      :tip="modal.tip"
      label="复核结论"
      :ok-text="modal.ok"
      :danger="modal.danger"
      :quick="['复核无异常', '卖家说明合理、复测正常', '证据不足以解除']"
      :action="modal.action"
      @done="onDone"
    />
    <CreateCaseModal v-model:visible="caseVisible" :prefill="casePrefill" @created="onCaseCreated" />
  </div>
</template>

<style scoped>
.pr-error {
  margin-bottom: 12px;
}
.pr-list { display: block; }
.pr-card { border: 1px solid var(--st-border); border-radius: 8px; padding: 12px; margin-bottom: 12px; }
.pr-head { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; margin-bottom: 6px; }
.pr-ops { margin-left: auto; display: inline-flex; gap: 8px; }
.pr-why { font-size: 13px; margin-bottom: 8px; color: var(--st-text-2); }
.pr-sub { font-size: 12px; color: var(--st-text-3); }
</style>
