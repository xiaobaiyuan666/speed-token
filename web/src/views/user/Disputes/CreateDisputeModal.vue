<script setup lang="ts">
/**
 * 发起争议弹窗（宽 520px）：原因单选、说明（必填 ≥20 字）、材料上传（选填）。
 * 一笔争议可含多个请求 ID（必须属于同一卖家）。提交后在「我发起的」出现一行。
 * 勾选的请求属于多个卖家时按卖家自动分组，一次确认为每个卖家各建一笔（共用原因、说明与材料），结果逐笔显示；
 * 有失败的留在弹窗里，再点「重试失败的」只提交没成功的那几组。
 * 接口：POST /api/console/buy/disputes（每组一次）。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { useRouter } from 'vue-router'
import Money from '@/components/Money.vue'
import { createDispute, DISPUTE_REASON_LABEL, type Dispute, type DisputeReason } from '@/api/console/disputes'
import type { UploadedFile } from '@/api/console/files'
import EvidenceUpload from './EvidenceUpload.vue'
import { errMsg } from '../Usage/util'
import { groupBySeller } from './group'

export interface DisputeTarget {
  request_id: string
  model_code?: string
  seller_name?: string | null
  /** 分组用；没有时按卖家名 */
  seller_id?: string | null
  cost_micros?: number
}

const props = defineProps<{
  visible: boolean
  targets: DisputeTarget[]
  /** 重新发起（补充材料）时带入原来的原因和说明 */
  initialReason?: DisputeReason
  initialStatement?: string
}>()
const emit = defineEmits<{ 'update:visible': [v: boolean]; created: [d: Dispute] }>()
const router = useRouter()

const REASONS = Object.entries(DISPUTE_REASON_LABEL) as [DisputeReason, string][]
const MIN_LEN = 20
const MAX_LEN = 2000

const form = reactive({ reason: '' as DisputeReason | '', statement: '', files: [] as UploadedFile[] })
const errors = reactive<{ reason?: string; statement?: string }>({})
const saving = ref(false)
/** 每组的提交结果：成功记争议号，失败记原因 */
const results = ref<Record<string, { ok: boolean; text: string }>>({})

watch(
  () => props.visible,
  (v) => {
    if (!v) return
    form.reason = props.initialReason ?? ''
    form.statement = props.initialStatement ?? ''
    form.files = []
    errors.reason = undefined
    errors.statement = undefined
    results.value = {}
  },
)

const total = computed(() => props.targets.reduce((s, t) => s + (t.cost_micros ?? 0), 0))
const sellers = computed(() => [...new Set(props.targets.map((t) => t.seller_name).filter(Boolean))])
const groups = computed(() => groupBySeller(props.targets))
const multi = computed(() => groups.value.length > 1)
const anyDone = computed(() => Object.values(results.value).some((r) => r.ok))
const failedLeft = computed(() => Object.values(results.value).some((r) => !r.ok))
const okText = computed(() => (failedLeft.value ? '重试失败的' : multi.value ? `提交 ${groups.value.length} 笔争议` : '提交争议'))
const needSample = computed(() => form.reason === 'quality' || form.reason === 'adulterated')
const len = computed(() => [...form.statement.trim()].length)

async function submit() {
  errors.reason = form.reason ? undefined : '请选择原因'
  errors.statement =
    len.value < MIN_LEN ? `请写清楚问题，至少 ${MIN_LEN} 字（当前 ${len.value} 字）` : len.value > MAX_LEN ? `最多 ${MAX_LEN} 字` : undefined
  if (errors.reason || errors.statement || !form.reason) return
  saving.value = true
  const todo = groups.value.filter((g) => !results.value[g.key]?.ok)
  let last: Dispute | null = null
  const created: string[] = []
  try {
    // 逐组提交（不并发）：同一个人短时间连发多笔时，后端的限频与重复检查按顺序判断，结果也按顺序显示
    for (const g of todo) {
      try {
        const d = await createDispute(
          {
            request_ids: g.targets.map((t) => t.request_id),
            reason: form.reason,
            statement: form.statement.trim(),
            evidence_keys: form.files.length ? form.files.map((f) => f.key) : undefined,
          },
          { silent: true },
        )
        results.value = { ...results.value, [g.key]: { ok: true, text: d.dispute_no } }
        created.push(d.dispute_no)
        last = d
      } catch (e) {
        results.value = { ...results.value, [g.key]: { ok: false, text: errMsg(e, '提交失败，请重试') || '提交失败，请重试' } }
      }
    }
  } finally {
    saving.value = false
  }
  if (last) emit('created', last)
  if (!failedLeft.value) {
    Message.success({
      content: Object.keys(results.value).length > 1
        ? `已按卖家提交 ${Object.keys(results.value).length} 笔争议（${Object.values(results.value).map((r) => r.text).join('、')}），平台将先做初筛`
        : `争议 ${created[0]} 已提交，平台将先做初筛`,
      duration: 4000,
    })
    emit('update:visible', false)
  } else if (!multi.value) {
    // 只有一组：照旧弹错误提示
    const r = Object.values(results.value)[0]
    if (r) Message.error(r.text)
    results.value = {}
  }
}

function goList() {
  emit('update:visible', false)
  router.push('/buy/disputes')
}
</script>

<template>
  <a-modal
    :visible="visible"
    title="发起争议"
    :width="520"
    :mask-closable="false"
    :ok-loading="saving"
    :ok-text="okText"
    unmount-on-close
    @ok="submit"
    @cancel="!saving && emit('update:visible', false)"
  >
    <div class="cd">
      <div class="cd__target">
        <div class="cd__target-row">
          <span class="cd__k">请求</span>
          <span class="st-num cd__ids">
            <template v-if="targets.length <= 3">{{ targets.map((t) => t.request_id).join('、') }}</template>
            <template v-else>{{ targets.slice(0, 2).map((t) => t.request_id).join('、') }} 等 {{ targets.length }} 笔</template>
          </span>
        </div>
        <div v-if="sellers.length && !multi" class="cd__target-row">
          <span class="cd__k">卖家</span><span>{{ sellers.join('、') }}</span>
        </div>
        <div class="cd__target-row">
          <span class="cd__k">争议金额</span><Money :value="total" detail />
        </div>
      </div>

      <div v-if="multi" class="cd__groups">
        <div class="cd__groups-tip">这些请求属于 {{ groups.length }} 个卖家，提交时按卖家各建一笔争议，原因、说明和材料共用。</div>
        <div v-for="g in groups" :key="g.key" class="cd__group">
          <span class="cd__group-name">{{ g.seller }}</span>
          <span class="cd__group-n">{{ g.targets.length }} 笔 · <Money :value="g.total" /></span>
          <span v-if="results[g.key]" class="cd__group-res" :class="results[g.key].ok ? 'is-ok' : 'is-fail'">
            {{ results[g.key].ok ? `已提交 ${results[g.key].text}` : results[g.key].text }}
          </span>
        </div>
        <div v-if="anyDone && failedLeft" class="cd__groups-tip">已提交的不会重复提交；点「重试失败的」只提交失败的那几笔，或关闭后单独处理。</div>
      </div>

      <a-form :model="form" layout="vertical" :disabled="anyDone">
        <a-form-item label="原因" required :validate-status="errors.reason ? 'error' : undefined" :help="errors.reason">
          <a-radio-group v-model="form.reason">
            <a-radio v-for="[v, label] in REASONS" :key="v" :value="v">{{ label }}</a-radio>
          </a-radio-group>
        </a-form-item>
        <a-alert v-if="needSample" type="warning" class="cd__alert">
          请提供可复现的样本（请求与响应截图或导出文件），只有主观陈述的争议会被驳回。
          <template v-if="form.reason === 'adulterated'">受理后平台将对该挂牌追加模型身份抽检，结果附在争议中。</template>
        </a-alert>
        <a-form-item label="说明" required :validate-status="errors.statement ? 'error' : undefined" :help="errors.statement">
          <a-textarea
            v-model="form.statement"
            :max-length="MAX_LEN"
            show-word-limit
            :auto-size="{ minRows: 4, maxRows: 8 }"
            placeholder="写清楚哪里不对，例如：响应只有 50 个 token，但按 356 个输出 token 计费（至少 20 字）"
          />
        </a-form-item>
        <a-form-item label="材料（选填）">
          <EvidenceUpload v-model="form.files" />
        </a-form-item>
      </a-form>
      <div class="cd__note">平台不保存正文（内容安全命中的加密留存不作争议证据），裁决依据是计量与状态等元数据、验真与抽检报告和双方材料。提交后可在 <a-link @click="goList">争议记录</a-link> 查看进度。</div>
    </div>
  </a-modal>
</template>

<style scoped>
.cd__target { background: var(--st-info-light); border-radius: 5px; padding: 10px 12px; margin-bottom: 16px; display: flex; flex-direction: column; gap: 4px; font-size: 13px; }
.cd__target-row { display: flex; gap: 12px; }
.cd__k { flex: none; width: 56px; color: var(--st-text-3); }
.cd__ids { word-break: break-all; }
.cd__alert { margin: -6px 0 14px; }
.cd__groups { border: 1px solid var(--st-table-line); border-radius: 5px; padding: 8px 12px; margin-bottom: 16px; display: flex; flex-direction: column; gap: 6px; font-size: 13px; }
.cd__groups-tip { font-size: 12px; color: var(--st-text-3); }
.cd__group { display: flex; flex-wrap: wrap; align-items: baseline; gap: 8px; }
.cd__group-name { font-weight: 500; color: var(--st-text-1); }
.cd__group-n { color: var(--st-text-3); }
.cd__group-res { margin-left: auto; font-size: 12px; }
.cd__group-res.is-ok { color: var(--st-success); }
.cd__group-res.is-fail { color: var(--st-danger); }
.cd__note { font-size: 12px; color: var(--st-text-3); line-height: 20px; }
</style>
