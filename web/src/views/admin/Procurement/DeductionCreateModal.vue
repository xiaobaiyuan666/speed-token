<script setup lang="ts">
/**
 * 发起质量扣款（运营）：选规则 → 填认定时段与实测数据 → 试算（不落库）→ 附证据提交，进「待财务复核」。
 * 金额一律按「时段采购成本 × 比例」由后端算（Calc），页面只展示；可以填一个不高于计算值的金额（要写原因），「其他约定」必须手填金额。
 * 证据：文字说明必填其一；附件上传接口（POST /api/admin/files）目前只开放给财务、超管，运营只写文字说明。
 * 可用性扣款选好时段后点「按平台数据计算」，自动带出平台探活与网关成功率算的可用率、明细（填进证据说明），不用自己算、截图；
 * 每个考核期结束系统也会按同一口径自动起草（见采购单详情「可用率考核」）。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import dayjs from 'dayjs'
import Money from '@/components/Money.vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import {
  createDeduction,
  previewAvailability,
  previewDeduction,
  type AvailabilityPreview,
  type DeductionCalc,
  type DeductionInput,
  type PODeductionRule,
  type PODeduction,
  type POQualityRules,
} from '@/api/admin/procurement'
import type { AdminUploadedFile } from '@/api/admin/files'
import { fourEyesText, toastErr } from '../admin2/helpers'
import AdminUpload from '../admin2/AdminUpload.vue'
import { breachText, DED_RULE_MANUAL, DED_RULE_HINT, pctToPpm, ppmPct, PO_DEDUCTION_SUPER_THRESHOLD, yuanFenToMicros } from './labels'

const props = defineProps<{ visible: boolean; poId: string; poNo?: string; rules?: POQualityRules | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; done: [PODeduction] }>()
const admin = useAdminSessionStore()
const canUpload = computed(() => admin.hasRole(['finance']))

const TIME_FMT = 'YYYY-MM-DD HH:mm'
const form = reactive({
  rule: 'availability' as PODeductionRule,
  range: [] as string[],
  measured_pct: undefined as number | undefined,
  incident_at: '',
  responded_at: '',
  plan_at: '',
  fixed_at: '',
  amount: '',
  reason: '',
  evidence_text: '',
})
const files = ref<AdminUploadedFile[]>([])
const errors = reactive<Record<string, string>>({})
const calc = ref<DeductionCalc | null>(null)
const previewing = ref(false)
const loading = ref(false)
const avail = ref<AvailabilityPreview | null>(null)
const measuring = ref(false)

/** 按平台数据算认定时段的可用率，填进实测值与证据说明 */
async function measure() {
  const [a, b] = form.range
  if (!a || !b) {
    errors.range = '请先选认定时段'
    return
  }
  measuring.value = true
  try {
    const r = await previewAvailability(props.poId, { period_from: iso(a)!, period_to: iso(b)! }, { silent: true })
    avail.value = r
    if (r.measure.measured_ppm !== null) form.measured_pct = r.measure.measured_ppm / 10_000
    form.evidence_text = `系统按平台数据核算：${r.evidence_text}`
    if (!form.reason && r.calc) form.reason = `认定时段平台实测可用率 ${ppmPct(r.measure.measured_ppm ?? 0)}，低于合同目标 ${ppmPct(r.measure.target_ppm)}`
    if (r.note) Message.warning(r.note)
  } catch (e) {
    toastErr(e)
  } finally {
    measuring.value = false
  }
}

watch(
  () => props.visible,
  (v) => {
    if (!v) return
    Object.assign(form, {
      rule: 'availability',
      range: [dayjs().subtract(7, 'day').startOf('day').format(TIME_FMT), dayjs().startOf('hour').format(TIME_FMT)],
      measured_pct: undefined,
      incident_at: '',
      responded_at: '',
      plan_at: '',
      fixed_at: '',
      amount: '',
      reason: '',
      evidence_text: '',
    })
    files.value = []
    calc.value = null
    avail.value = null
    Object.keys(errors).forEach((k) => delete errors[k])
  },
)
watch(
  () => [form.rule, form.range, form.measured_pct, form.incident_at, form.responded_at, form.plan_at, form.fixed_at],
  () => (calc.value = null),
  { deep: true },
)

const iso = (v: string) => (v ? dayjs(v, TIME_FMT).toISOString() : undefined)

/** 规则参数说明（来自本单 quality_rules） */
const ruleText = computed(() => {
  const r = props.rules
  switch (form.rule) {
    case 'availability': {
      const a = r?.availability
      return a
        ? `目标可用率 ${ppmPct(a.target_ppm)}，每低 ${ppmPct(a.step_ppm)} 扣时段采购成本的 ${ppmPct(a.deduct_ppm_per_step)}，最多扣 ${ppmPct(a.cap_ppm)}`
        : DED_RULE_HINT.availability
    }
    case 'response': {
      const x = r?.response
      return x
        ? `响应 ${x.respond_hours} 小时、方案 ${x.plan_hours} 小时、修复 ${x.fix_hours} 小时；超时分别扣故障前 ${x.window_days} 天采购成本的 ${ppmPct(x.respond_ppm)}、${ppmPct(x.plan_ppm)}、${ppmPct(x.fix_ppm)}，可叠加；未填写的时间视为尚未完成`
        : DED_RULE_HINT.response
    }
    case 'substitution': {
      const x = r?.substitution
      return `认定时段的采购成本全额扣回${x?.penalty_ppm ? `，另加罚 ${ppmPct(x.penalty_ppm)}` : ''}`
    }
    default:
      return DED_RULE_HINT.other
  }
})

function build(forSubmit: boolean): DeductionInput | null {
  Object.keys(errors).forEach((k) => delete errors[k])
  const body: DeductionInput = { rule: form.rule, inputs: {}, reason: form.reason.trim(), evidence: { text: form.evidence_text.trim(), files: files.value.map((f) => f.key) } }
  if (form.rule === 'response') {
    if (!form.incident_at) errors.incident_at = '请填故障发生（通知供应商）时刻'
    body.inputs.incident_at = iso(form.incident_at)
    body.inputs.responded_at = iso(form.responded_at)
    body.inputs.plan_at = iso(form.plan_at)
    body.inputs.fixed_at = iso(form.fixed_at)
  } else {
    const [a, b] = form.range
    if (!a || !b) errors.range = '请选认定时段'
    else if (!dayjs(b, TIME_FMT).isAfter(dayjs(a, TIME_FMT))) errors.range = '结束要晚于开始'
    body.period_from = iso(a)
    body.period_to = iso(b)
  }
  if (form.rule === 'availability') {
    const v = pctToPpm(form.measured_pct)
    if (v === null || v < 0 || v > 1_000_000) errors.measured = '请填实测可用率（0～100%）'
    else body.inputs.measured_availability_ppm = v
  }
  if (form.amount !== '') {
    const m = yuanFenToMicros(form.amount)
    if (!m) errors.amount = '金额格式不对，精确到分'
    else body.amount_micros = m
  } else if (form.rule === 'other' && forSubmit) errors.amount = '「其他约定」要手填金额'
  if (forSubmit) {
    if (!body.reason) errors.reason = '请写扣款原因'
    if (!body.evidence.text && !body.evidence.files.length) errors.evidence = '请附证据（文字说明或附件）'
  }
  return Object.keys(errors).length ? null : body
}

async function preview() {
  const body = build(false)
  if (!body) return
  previewing.value = true
  try {
    calc.value = await previewDeduction(props.poId, { ...body, reason: body.reason || '试算' }, { silent: true })
  } catch (e) {
    toastErr(e)
    calc.value = null
  } finally {
    previewing.value = false
  }
}

const finalAmount = computed(() => {
  const m = form.amount !== '' ? yuanFenToMicros(form.amount) : null
  return m ?? calc.value?.calc_amount_micros ?? null
})

async function onOk() {
  const body = build(true)
  if (!body) return false
  if (calc.value && body.amount_micros && form.rule !== 'other' && body.amount_micros > calc.value.calc_amount_micros) {
    errors.amount = '不能高于计算值'
    return false
  }
  loading.value = true
  try {
    const d = await createDeduction(props.poId, body, { silent: true })
    Message.success(admin.singleAdmin ? `已发起扣款 ${d.deduction_no}` : `已发起扣款 ${d.deduction_no}，待财务复核`)
    emit('done', d)
    emit('update:visible', false)
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    loading.value = false
  }
}
</script>

<template>
  <a-modal :mask-closable="false"
    :visible="visible"
    :title="`发起质量扣款${poNo ? ` · ${poNo}` : ''}`"
    :width="720"
    :ok-text="fourEyesText('提交（待财务复核）', '提交')"
    :ok-loading="loading"
    :on-before-ok="onOk"
    unmount-on-close
    @cancel="emit('update:visible', false)"
  >
    <a-alert class="dc-gap">
      供应商可在 7 日内申辩；扣款依次从预付余额、应付款中抵扣，不足部分转为追偿。
      <template v-if="!admin.singleAdmin">扣款由运营发起、财务复核，超过 ¥{{ (PO_DEDUCTION_SUPER_THRESHOLD / 1e6).toLocaleString() }} 须经超管审批；有申辩的由财务裁定。</template>
    </a-alert>
    <a-form layout="vertical" :model="form">
      <a-form-item label="扣款规则" required>
        <a-radio-group v-model="form.rule" type="button">
          <a-radio v-for="(l, k) in DED_RULE_MANUAL" :key="k" :value="k">{{ l }}</a-radio>
        </a-radio-group>
        <template #extra>{{ ruleText }}</template>
      </a-form-item>

      <template v-if="form.rule !== 'response'">
        <a-form-item label="认定时段" required :validate-status="errors.range ? 'error' : undefined" :help="errors.range || '按这段时间的采购成本（平台计量 × 采购价）算基数'">
          <a-range-picker v-model="form.range" show-time :time-picker-props="{ format: 'HH:mm' }" format="YYYY-MM-DD HH:mm" value-format="YYYY-MM-DD HH:mm" style="width: 100%" />
        </a-form-item>
      </template>
      <a-form-item v-if="form.rule === 'availability'" label="认定时段实测可用率" required :validate-status="errors.measured ? 'error' : undefined" :help="errors.measured || '点击「按平台数据计算」自动填入'">
        <a-space>
          <a-input-number v-model="form.measured_pct" :min="0" :max="100" :precision="4" style="width: 220px">
            <template #suffix>%</template>
          </a-input-number>
          <a-button size="small" type="primary" :loading="measuring" @click="measure">按平台数据计算</a-button>
        </a-space>
        <div v-if="avail" class="dc-s dc-gap2">
          统计时段 {{ avail.measure.observed_slots }} / {{ avail.measure.expected_slots }} 个（每段 {{ avail.measure.slot_minutes }} 分钟，已剔除平台故障 {{ avail.measure.excluded_slots }} 个）；
          检测 {{ avail.measure.probe_calls }} 次 / 成功 {{ avail.measure.probe_success }} 次，调用成功 {{ avail.measure.gateway_success }} 次，上游失败 {{ avail.measure.gateway_upstream_failed }} 次
          <a-tag v-if="!avail.measure.sample_ok" size="small" class="st-tag st-tag--orange">样本不足</a-tag>
          <div v-for="f in avail.measure.platform_faults" :key="f.kind + f.from">已剔除：{{ f.label }} {{ dayjs(f.from).format('MM-DD HH:mm') }} ~ {{ dayjs(f.to).format('MM-DD HH:mm') }}</div>
        </div>
      </a-form-item>
      <template v-if="form.rule === 'response'">
        <a-row :gutter="12">
          <a-col :span="12">
            <a-form-item label="故障发生（通知供应商）" required :validate-status="errors.incident_at ? 'error' : undefined" :help="errors.incident_at || undefined">
              <a-date-picker v-model="form.incident_at" show-time format="YYYY-MM-DD HH:mm" value-format="YYYY-MM-DD HH:mm" style="width: 100%" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item label="供应商响应">
              <a-date-picker v-model="form.responded_at" show-time format="YYYY-MM-DD HH:mm" value-format="YYYY-MM-DD HH:mm" style="width: 100%" placeholder="未填写视为尚未响应" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item label="给出方案">
              <a-date-picker v-model="form.plan_at" show-time format="YYYY-MM-DD HH:mm" value-format="YYYY-MM-DD HH:mm" style="width: 100%" placeholder="未填写视为尚未提供" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item label="修复">
              <a-date-picker v-model="form.fixed_at" show-time format="YYYY-MM-DD HH:mm" value-format="YYYY-MM-DD HH:mm" style="width: 100%" placeholder="未填写视为尚未修复" />
            </a-form-item>
          </a-col>
        </a-row>
      </template>

      <div class="dc-calc">
        <a-button size="small" :loading="previewing" @click="preview">试算</a-button>
        <template v-if="calc">
          <div class="dc-kv"><span>时段</span><b class="st-num">{{ dayjs(calc.period_from).format('YYYY-MM-DD HH:mm') }} ~ {{ dayjs(calc.period_to).format('YYYY-MM-DD HH:mm') }}</b></div>
          <div class="dc-kv"><span>时段采购成本（基数）</span><b><Money :value="calc.base_cost_micros" trim /></b><span class="dc-s">{{ calc.base_records }} 条用量</span></div>
          <div class="dc-kv"><span>扣款比例</span><b class="st-num">{{ ppmPct(calc.ratio_ppm) }}</b>
            <span v-if="calc.availability_steps !== undefined" class="dc-s">低于目标 {{ calc.availability_steps }} 档</span>
            <span v-if="calc.response_breached?.length" class="dc-s">{{ breachText(calc.response_breached) }}</span>
          </div>
          <div class="dc-kv"><span>计算金额</span><b><Money :value="calc.calc_amount_micros" /></b></div>
          <div class="dc-s">{{ calc.explain }}</div>
        </template>
        <span v-else class="dc-s">提交前建议先试算，确认基数与比例。</span>
      </div>

      <a-form-item
        :label="form.rule === 'other' ? '扣款金额（元）' : '扣款金额（元，选填）'"
        :required="form.rule === 'other'"
        :validate-status="errors.amount ? 'error' : undefined"
        :help="errors.amount || (form.rule === 'other' ? '按合同约定填写' : '不填按计算金额；可以填低于计算值的金额（在原因里写明）')"
      >
        <a-input v-model="form.amount" placeholder="精确到分" style="width: 220px" />
        <span v-if="finalAmount !== null" class="dc-s dc-ml">本次扣款 <Money :value="finalAmount" /></span>
      </a-form-item>
      <a-form-item label="扣款原因（供应商可见）" required :validate-status="errors.reason ? 'error' : undefined" :help="errors.reason || undefined">
        <a-textarea v-model="form.reason" :max-length="1000" show-word-limit :auto-size="{ minRows: 2, maxRows: 5 }" />
      </a-form-item>
      <a-form-item label="证据说明" :validate-status="errors.evidence ? 'error' : undefined" :help="errors.evidence || '验真 / 抽检报告编号、可用性检测记录、工单往来时间等'">
        <a-textarea v-model="form.evidence_text" :max-length="5000" show-word-limit :auto-size="{ minRows: 3, maxRows: 8 }" />
      </a-form-item>
      <a-form-item v-if="canUpload" label="证据附件（选填）">
        <AdminUpload v-model="files" purpose="payout_voucher" :max="10" />
      </a-form-item>
      <div v-else-if="!admin.singleAdmin" class="dc-s">证据附件仅财务、超管可上传，请在证据说明中注明材料编号与存放位置。</div>
    </a-form>
  </a-modal>
</template>

<style scoped>
.dc-gap { margin-bottom: 12px; }
.dc-calc { background: var(--st-bg-page); border-radius: var(--st-radius-input); padding: 10px 12px; margin-bottom: 16px; display: flex; flex-direction: column; gap: 4px; align-items: flex-start; }
.dc-kv { display: flex; gap: 10px; align-items: baseline; font-size: 13px; color: var(--st-text-2); }
.dc-kv b { color: var(--st-text-1); font-weight: 600; }
.dc-s { font-size: 12px; color: var(--st-text-3); }
.dc-ml { margin-left: 12px; }
.dc-gap2 { margin-top: 6px; line-height: 1.7; }
</style>
