<script setup lang="ts">
/**
 * 认定程序详情（卖家端）：平台披露的证据包（样本、对照基线、附件）、申诉截止时间、
 * 我的申诉（文字 + 附件 + 可勾「要求复测」，截止前可改，再次提交覆盖）、复测结果、结案后的结论与处理结果。
 * 出结论、复核是平台内部步骤：结案前看不到结论。证据和复测附件经 /api/console/sell/cases/{id}/files/{fid} 鉴权查看。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import { appealCase, getSellerCase, type CaseDTO, type CaseFile } from '@/api/console/cases'
import type { UploadedFile } from '@/api/console/files'
import { formatTime } from '@/utils/format'
import { CASE_RESULT_LABEL, CASE_STEPS, RETEST_RESULT_LABEL, SELLER_CASE_STATUS, caseStep, deadlineText } from '@/utils/cases'
import EvidenceUpload from '../Disputes/EvidenceUpload.vue'
import { errMsg } from '../Usage/util'

const props = defineProps<{ visible: boolean; caseId: string | null; canSell: boolean }>()
const emit = defineEmits<{ 'update:visible': [boolean]; changed: [CaseDTO] }>()

const c = ref<CaseDTO | null>(null)
const loading = ref(false)
const loadError = ref('')

watch(
  () => [props.visible, props.caseId] as const,
  async ([v, id]) => {
    if (!v || !id) return
    loading.value = true
    loadError.value = ''
    try {
      set(await getSellerCase(id, { silent: true }))
    } catch (e) {
      c.value = null
      loadError.value = errMsg(e, '没有找到这条认定程序')
    } finally {
      loading.value = false
    }
  },
  { immediate: true },
)

const MAX_FILES = 10
const form = reactive({ text: '', files: [] as UploadedFile[], retest: false })
const formErr = ref('')
const editing = ref(false)
const submitting = ref(false)
const toUpload = (f: CaseFile): UploadedFile => ({ key: f.key, name: f.name, size: f.size, content_type: f.content_type, preview_url: f.preview_url })

function set(v: CaseDTO) {
  c.value = v
  form.text = v.appeal?.text ?? ''
  form.files = (v.appeal?.files ?? []).map(toUpload)
  form.retest = v.appeal?.request_retest ?? false
  formErr.value = ''
  // 能申诉且还没申诉过：直接展开表单
  editing.value = v.appeal_open && !v.appeal
}

const step = computed(() => (c.value ? caseStep(c.value.status, !!c.value.appeal) : 1))
const periodText = (f: string | null | undefined, t: string | null | undefined) => (f && t ? `${formatTime(f, 'YYYY-MM-DD HH:mm')} ~ ${formatTime(t, 'YYYY-MM-DD HH:mm')}` : '—')

function submit() {
  const cur = c.value
  if (!cur) return
  const text = form.text.trim()
  formErr.value = [...text].length < 5 ? '申诉说明至少 5 个字：针对哪几条样本、为什么不成立' : ''
  if (formErr.value) return
  Modal.confirm({
    title: cur.appeal ? '修改申诉？' : '提交申诉？',
    content: `${cur.appeal ? '会覆盖上一次提交的申诉。' : ''}${deadlineText(cur.appeal_deadline)}，截止前都可以再改；平台出结论后不能再改。${form.retest ? '你要求了复测：平台会在出结论前按卖家协议约定的方式复测并登记结果。' : ''}`,
    okText: '提交',
    onBeforeOk: async () => {
      submitting.value = true
      try {
        const r = await appealCase(cur.id, { text, file_keys: form.files.map((f) => f.key), request_retest: form.retest }, { silent: true })
        set(r)
        emit('changed', r)
        Message.success('申诉已提交')
        return true
      } catch (e) {
        const m = errMsg(e, '提交失败，请重试')
        if (m) Message.error(m)
        return false
      } finally {
        submitting.value = false
      }
    },
  })
}
</script>

<template>
  <a-drawer :visible="visible" :width="720" :footer="false" unmount-on-close @cancel="emit('update:visible', false)">
    <template #title>
      <div class="sc-title">
        认定程序<template v-if="c?.kind_label"> · {{ c.kind_label }}</template>
        <a-tag v-if="c" size="small" class="st-tag" :class="`st-tag--${SELLER_CASE_STATUS[c.status].color}`">{{ SELLER_CASE_STATUS[c.status].label }}</a-tag>
      </div>
    </template>
    <a-spin :loading="loading" class="sc-spin">
      <template v-if="c">
        <a-steps :current="step" size="small" class="sc-steps" label-placement="vertical">
          <a-step v-for="s in CASE_STEPS" :key="s">{{ s }}</a-step>
        </a-steps>

        <a-alert v-if="c.appeal_open" type="warning" class="sc-alert">
          {{ deadlineText(c.appeal_deadline) }}。请核对下面的证据包，有异议在截止前申诉（可附材料、可要求复测）；截止后没有申诉的，平台可直接出结论。
        </a-alert>
        <a-alert v-else-if="c.status === 'appealed' || c.status === 'concluded'" type="info" class="sc-alert">
          {{ c.retest_pending ? '你要求了复测，平台复测并登记结果后才会出结论。' : '平台正在处理，结论经复核后通知你。' }}
        </a-alert>
        <a-alert v-else-if="c.status === 'disclosed'" type="info" class="sc-alert">申诉已截止，平台出结论并经复核后通知你。</a-alert>

        <a-descriptions :column="2" size="small" bordered>
          <a-descriptions-item label="挂牌">{{ c.listing.name }} / <span class="st-num">{{ c.listing.model_code }}</span><span v-if="c.listing.short_code" class="sc-sub"> · {{ c.listing.short_code }}</span></a-descriptions-item>
          <a-descriptions-item label="类别">{{ c.kind_label }}</a-descriptions-item>
          <a-descriptions-item label="涉事时段" :span="2">{{ periodText(c.period_from, c.period_to) }}</a-descriptions-item>
          <a-descriptions-item label="涉事明细">{{ c.entries.count }} 条 · <Money :value="c.entries.gross_micros" /></a-descriptions-item>
          <a-descriptions-item label="暂挂中">{{ c.entries.held_count }} 条 · <Money :value="c.entries.held_gross_micros" /></a-descriptions-item>
          <a-descriptions-item label="披露时间">{{ formatTime(c.disclosed_at) }}</a-descriptions-item>
          <a-descriptions-item label="申诉截止">{{ formatTime(c.appeal_deadline) }}</a-descriptions-item>
        </a-descriptions>
        <div class="sc-sub sc-gap">
          涉事时段内该挂牌的结算明细暂挂：这部分不能申请结算、不能转余额，结案后按结论处理。认定不成立即解除暂挂；认定成立只对证据覆盖范围内的明细冲正。
        </div>

        <div class="st-section-title">平台说明</div>
        <div class="sc-block sc-pre">{{ c.summary }}</div>

        <div class="st-section-title">证据包（{{ c.evidence?.samples.length ?? 0 }} 条样本）</div>
        <div v-if="c.evidence?.baseline_version || c.evidence?.note || c.evidence?.files.length" class="sc-block">
          <div v-if="c.evidence?.baseline_version" class="sc-sub">参照标准版本：{{ c.evidence.baseline_version }}</div>
          <div v-if="c.evidence?.note" class="sc-pre">{{ c.evidence.note }}</div>
          <div v-if="c.evidence?.files.length" class="sc-files">
            附件：<a v-for="f in c.evidence.files" :key="f.key" :href="f.preview_url" target="_blank" rel="noopener"><icon-file /> {{ f.name }}</a>
          </div>
        </div>
        <div v-for="(s, i) in c.evidence?.samples ?? []" :key="i" class="sc-sample">
          <div class="sc-sample__head">
            <b>样本 {{ i + 1 }}</b>
            <span v-if="s.request_id" class="st-num sc-sub">{{ s.request_id }}</span>
            <span v-if="s.at" class="sc-sub">{{ formatTime(s.at, 'YYYY-MM-DD HH:mm') }}</span>
          </div>
          <div class="sc-grid st-m-cols-1">
            <div><div class="sc-label">请求摘要</div><div class="sc-pre">{{ s.request_summary }}</div></div>
            <div><div class="sc-label">你的接口响应摘要</div><div class="sc-pre">{{ s.response_summary }}</div></div>
            <div><div class="sc-label">参照结果</div><div class="sc-pre">{{ s.baseline }}</div></div>
            <div><div class="sc-label">差异说明</div><div class="sc-pre">{{ s.diff }}</div></div>
          </div>
        </div>

        <div class="st-section-title">我的申诉</div>
        <template v-if="!editing">
          <div v-if="c.appeal" class="sc-block">
            <div class="sc-sub">
              {{ formatTime(c.appeal.appealed_at) }}
              <a-tag v-if="c.appeal.request_retest" size="small" class="st-tag st-tag--orange">要求复测</a-tag>
            </div>
            <div class="sc-pre">{{ c.appeal.text }}</div>
            <div v-if="c.appeal.files.length" class="sc-files">
              附件：<a v-for="f in c.appeal.files" :key="f.key" :href="f.preview_url" target="_blank" rel="noopener"><icon-file /> {{ f.name }}</a>
            </div>
          </div>
          <div v-else class="sc-empty">{{ c.appeal_open ? '还没有申诉' : '申诉期内没有申诉' }}</div>
          <div v-if="c.appeal_open" class="sc-btns">
            <!-- 卖出能力被冻结也能申诉 -->
            <a-button type="primary" @click="editing = true">{{ c.appeal ? '修改申诉' : '去申诉' }}</a-button>
          </div>
        </template>
        <a-form v-else layout="vertical" :model="form" class="sc-form">
          <a-form-item label="申诉说明" required :validate-status="formErr ? 'error' : undefined" :help="formErr || '针对哪几条样本、为什么不成立；可附你这边的日志、配置截图'">
            <a-textarea v-model="form.text" :max-length="5000" show-word-limit :auto-size="{ minRows: 4, maxRows: 10 }" />
          </a-form-item>
          <a-form-item label="附件">
            <EvidenceUpload v-model="form.files" :max="MAX_FILES" />
          </a-form-item>
          <a-form-item>
            <a-checkbox v-model="form.retest">要求复测</a-checkbox>
            <div class="sc-sub">平台出结论前按卖家协议约定的方式复测并登记结果，复测结果会给你看。</div>
          </a-form-item>
          <div class="sc-btns">
            <a-button v-if="c.appeal" @click="set(c)">取消</a-button>
            <a-button type="primary" :loading="submitting" @click="submit">{{ c.appeal ? '提交修改' : '提交申诉' }}</a-button>
          </div>
        </a-form>

        <template v-if="c.retest">
          <div class="st-section-title">复测结果</div>
          <div class="sc-block">
            <b>{{ RETEST_RESULT_LABEL[c.retest.result] ?? c.retest.result }}</b>
            <span class="sc-sub">　{{ c.retest.performed_at ? `复测于 ${formatTime(c.retest.performed_at, 'YYYY-MM-DD HH:mm')}` : '' }}</span>
            <div class="sc-pre">{{ c.retest.note }}</div>
            <div v-if="c.retest.files.length" class="sc-files">
              附件：<a v-for="f in c.retest.files" :key="f.key" :href="f.preview_url" target="_blank" rel="noopener"><icon-file /> {{ f.name }}</a>
            </div>
          </div>
        </template>
        <div v-else-if="c.retest_pending" class="sc-sub">你要求了复测，平台还没登记复测结果。</div>

        <template v-if="c.status === 'closed' && c.conclusion">
          <div class="st-section-title">结论（{{ formatTime(c.closed_at) }} 结案）</div>
          <div class="sc-block">
            <a-tag size="small" class="st-tag" :class="c.conclusion.result === 'upheld' ? 'st-tag--red' : 'st-tag--green'">{{ CASE_RESULT_LABEL[c.conclusion.result] }}</a-tag>
            <div v-if="c.conclusion.result === 'upheld'" class="sc-sub sc-gap">冲正时段：{{ periodText(c.conclusion.period_from, c.conclusion.period_to) }}</div>
            <div class="sc-pre sc-gap">{{ c.conclusion.basis }}</div>
          </div>
          <a-descriptions v-if="c.outcome && c.conclusion.result === 'upheld'" :column="2" size="small" bordered>
            <a-descriptions-item label="冲正明细">{{ c.outcome.reversed_entries }} 条（成交额 <Money :value="c.outcome.reversed_gross_micros" />）</a-descriptions-item>
            <a-descriptions-item label="收入冲回"><Money :value="c.outcome.reversed_income_micros" /></a-descriptions-item>
            <a-descriptions-item label="记为欠款" :span="2">
              <Money :value="c.outcome.debt_added_micros" />
              <span class="sc-sub">　已进结算申请、已结算或已转入余额的部分不追回，记为欠款，从后续应结里抵扣</span>
            </a-descriptions-item>
          </a-descriptions>
          <div v-else class="sc-sub">认定不成立：涉事明细的暂挂已解除，照常结算。</div>
        </template>
      </template>
      <div v-else-if="!loading" class="sc-empty">{{ loadError || '没有找到这条认定程序' }}</div>
    </a-spin>
  </a-drawer>
</template>

<style scoped>
.sc-title { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.sc-spin { display: block; min-height: 200px; }
.sc-steps { margin-bottom: 16px; }
.sc-alert { margin-bottom: 12px; }
.sc-sub { font-size: 12px; color: var(--st-text-3); }
.sc-gap { margin-top: 6px; }
.sc-pre { white-space: pre-wrap; word-break: break-word; line-height: 1.6; }
.sc-label { font-size: 12px; color: var(--st-text-3); margin-bottom: 2px; }
.sc-block { background: var(--st-bg-page); border-radius: 6px; padding: 10px 12px; margin-bottom: 8px; }
.sc-files { display: flex; flex-wrap: wrap; gap: 4px 12px; font-size: 13px; margin-top: 6px; }
.sc-files a { color: var(--st-primary); text-decoration: none; }
.sc-sample { border: 1px solid var(--st-border); border-radius: 6px; padding: 8px 10px; margin-bottom: 8px; }
.sc-sample__head { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; margin-bottom: 6px; }
.sc-grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px 16px; }
.sc-form { border: 1px solid var(--st-table-line); border-radius: 8px; padding: 12px 16px; }
.sc-btns { display: flex; justify-content: flex-end; gap: 8px; margin-top: 8px; }
.sc-empty { color: var(--st-text-3); text-align: center; padding: 16px 0; }
.st-section-title { margin-top: 16px; }
</style>
