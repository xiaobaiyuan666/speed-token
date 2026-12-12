<script lang="ts">
export interface CreateCasePrefill {
  listing_id: string
  /** 只用于显示：「名称 / 模型 · 短码」 */
  listing_label?: string
  paused_at?: string | null
  pause_reason?: string | null
  pause_note?: string | null
}
</script>

<script setup lang="ts">
/**
 * 发起违约认定（立案草稿）：选挂牌、违约类别、涉事时段、立案摘要。
 * 从「需复核暂停」复核单进来时带出挂牌和暂停时间（涉事时段默认 = 暂停前 7 天到暂停时，运营按证据改）。
 * 立案即给该挂牌涉事时段内的成交明细加 investigation 暂挂；证据包在详情抽屉里整理，披露前卖家看不到。
 * 同一挂牌已有未结案件、平台自营（采购）挂牌，后端 409；时段不对 400。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { openCase, type CaseDTO, type CaseKind } from '@/api/admin/cases'
import { CASE_KIND_OPTIONS, MAX_CASE_DAYS, periodError, periodFromPause } from '@/utils/cases'
import { fourEyesText, toastErr } from '../admin2/helpers'
import ListingPicker from '@/components/ListingPicker.vue'

const props = defineProps<{ visible: boolean; prefill?: CreateCasePrefill | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; created: [CaseDTO] }>()

/** 暂停原因 → 默认违约类别（运营可改） */
const KIND_BY_PAUSE: Record<string, CaseKind> = { fingerprint: 'adulteration', metering: 'metering', reconcile: 'metering', overhead: 'metering', address: 'address' }

const form = reactive({ listing_id: '', kind: 'adulteration' as CaseKind, range: [] as number[], summary: '' })
const errors = reactive<Record<string, string>>({})
const submitting = ref(false)
const locked = computed(() => !!props.prefill?.listing_id)

watch(
  () => props.visible,
  (v) => {
    if (!v) return
    Object.keys(errors).forEach((k) => delete errors[k])
    const pf = props.prefill
    form.listing_id = pf?.listing_id ?? ''
    form.kind = (pf?.pause_reason && KIND_BY_PAUSE[pf.pause_reason]) || 'adulteration'
    const p = pf?.paused_at ? periodFromPause(pf.paused_at) : periodFromPause(new Date().toISOString())
    form.range = [new Date(p.from).getTime(), new Date(p.to).getTime()]
    form.summary = pf?.pause_note ? `暂停原因：${pf.pause_note}` : ''
  },
  { immediate: true },
)

const disabledDate = (d?: Date) => !!d && d.getTime() > Date.now()

async function submit() {
  Object.keys(errors).forEach((k) => delete errors[k])
  const lid = form.listing_id.trim()
  if (!/^lst_/.test(lid)) errors.listing_id = '请选择挂牌'
  const [f, t] = form.range
  const from = f ? new Date(f).toISOString() : null
  const to = t ? new Date(t).toISOString() : null
  const pe = periodError(from, to)
  if (pe) errors.range = pe
  const summary = form.summary.trim()
  if ([...summary].length < 5) errors.summary = '立案摘要至少 5 个字：写明疑点和来源（验真报告、抽检、争议样本）'
  if (Object.keys(errors).length) return false
  submitting.value = true
  try {
    const c = await openCase({ listing_id: lid, kind: form.kind, period_from: from!, period_to: to!, summary }, { silent: true })
    Message.success(`已立案（草稿）：涉事时段内 ${c.entries.held_count} 条成交明细已暂挂，整理证据包后披露给卖家`)
    emit('created', c)
    emit('update:visible', false)
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <a-modal :mask-closable="false"
    :visible="visible"
    title="发起违约认定"
    :width="600"
    ok-text="立案（草稿）"
    :ok-loading="submitting"
    :on-before-ok="submit"
    unmount-on-close
    @cancel="emit('update:visible', false)"
  >
    <a-alert type="info" class="cc-tip">
      立案后该挂牌涉事时段内的成交明细即暂挂；证据披露后卖家有 5 个工作日申诉期。认定成立并{{ fourEyesText('经超管复核', '核对确认') }}后，对相关明细全额冲正。
    </a-alert>
    <a-form :model="form" layout="vertical">
      <a-form-item label="挂牌" required :validate-status="errors.listing_id ? 'error' : undefined" :help="errors.listing_id || prefill?.listing_label">
        <ListingPicker v-model="form.listing_id" :disabled="locked" />
      </a-form-item>
      <a-form-item label="违约类别" required>
        <a-select v-model="form.kind" :options="CASE_KIND_OPTIONS" />
      </a-form-item>
      <a-form-item
        label="涉事时段（证据覆盖范围）"
        required
        :validate-status="errors.range ? 'error' : undefined"
        :help="errors.range || `按请求时间；最长 ${MAX_CASE_DAYS} 天，不能晚于现在。${prefill?.paused_at ? '默认取暂停前 7 天到暂停时。' : ''}出结论时只能收窄，不能放大。`"
      >
        <a-range-picker v-model="form.range" show-time value-format="timestamp" :disabled-date="disabledDate" style="width: 100%" />
      </a-form-item>
      <a-form-item label="立案摘要" required :validate-status="errors.summary ? 'error' : undefined" :help="errors.summary || '披露后卖家可见；写明疑点、来源，不写买家身份'">
        <a-textarea v-model="form.summary" :max-length="2000" show-word-limit :auto-size="{ minRows: 3, maxRows: 8 }" />
      </a-form-item>
    </a-form>
  </a-modal>
</template>

<style scoped>
.cc-tip { margin-bottom: 12px; }
</style>
