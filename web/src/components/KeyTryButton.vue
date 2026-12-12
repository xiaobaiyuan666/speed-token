<script setup lang="ts">
/* 仅在刚创建时用明文 Key 试调，刷新后改用 Key ID。试调成功后按请求 ID 读取计量和路由详情。 */
import { AI_LABEL } from '@/utils/legal'
import { onBeforeUnmount, ref } from 'vue'
import { useRouter } from 'vue-router'
import { IconCheckCircleFill, IconCloseCircleFill } from '@arco-design/web-vue/es/icon'
import { tryKey, tryKeyById, type KeyTryResult } from '@/api/console/keys'
import { getLog } from '@/api/console/usage'
import { isApiError } from '@/api/errors'
import { discountFromComposite, discountText } from '@/utils/discount'
import { evidenceRows, type EvidenceRow } from './tryEvidence'

const props = defineProps<{
  secret?: string
  keyId?: string
  model: string
  /** 主按钮样式（快速开始页第 2 步） */
  primary?: boolean
  /** 该模型当前在售挂牌数（行情表）；用于「智能路由从 N 个在售挂牌中选出」 */
  listingCount?: number | null
}>()
const emit = defineEmits<{ success: [] }>()
const canTry = () => !!(props.secret || props.keyId) && !!props.model
const router = useRouter()

const loading = ref(false)
const result = ref<KeyTryResult | null>(null)
const failText = ref('')

/* ---- 本次调用 ---- */
const evidence = ref<EvidenceRow[]>([])
/** loading：正在取详情；late：轮询完还没入账，只给链接 */
const evidenceState = ref<'idle' | 'loading' | 'done' | 'late'>('idle')
let evidenceSeq = 0
onBeforeUnmount(() => evidenceSeq++)
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms))

async function loadEvidence(requestId: string) {
  const seq = ++evidenceSeq
  evidence.value = []
  evidenceState.value = 'loading'
  for (let i = 0; i < 8; i++) {
    await sleep(i === 0 ? 800 : 1500)
    if (seq !== evidenceSeq) return
    try {
      const log = await getLog(requestId, { silent: true })
      if (seq !== evidenceSeq) return
      // 记录入账时已计费完；没有可说的内容（旧记录缺字段）就不显示
      const rows = evidenceRows(log, props.listingCount, (ref, cost) => discountText(discountFromComposite(ref, cost)))
      if (rows.length) {
        evidence.value = rows
        evidenceState.value = 'done'
        return
      }
    } catch {
      /* 还没入账（404）或临时失败：继续等 */
    }
  }
  if (seq === evidenceSeq) evidenceState.value = 'late'
}

async function run() {
  if (!canTry() || loading.value) return
  loading.value = true
  failText.value = ''
  evidenceSeq++
  evidence.value = []
  evidenceState.value = 'idle'
  try {
    result.value = props.secret
      ? await tryKey(props.secret, props.model, { silent: true })
      : await tryKeyById(props.keyId!, props.model, { silent: true })
    if (result.value?.ok) {
      emit('success')
      if (result.value.request_id) void loadEvidence(result.value.request_id)
    }
  } catch (e) {
    result.value = null
    failText.value = isApiError(e) ? e.message : '测试调用失败，请稍后重试'
  } finally {
    loading.value = false
  }
}

/** 余额不足（402）是新买家最常见的失败：直接说清楚并给「去充值」，不显示通用处理建议（含与此无关的退款说明） */
const isBalance = (r: KeyTryResult | null) => !!r && (r.status === 402 || r.error_code === 'insufficient_balance')
/** 处理链接的文字按去向说：钱包 → 去充值，其他 → 查看处理办法（原来一律写「处理」，紧贴在请求 ID 后面看不出是链接） */
const helpLabel = (r: KeyTryResult) => (isBalance(r) || /wallet|recharge/.test(r.help ?? '') ? '去充值' : '查看处理办法')

function sec(ms: number) {
  return ms < 1000 ? `${ms} 毫秒` : `${(ms / 1000).toFixed(1)} 秒`
}
</script>

<template>
  <div class="kt">
    <div class="kt__row">
      <a-button :size="primary ? 'medium' : 'small'" :type="primary ? 'primary' : 'secondary'" :loading="loading" :disabled="!(secret || keyId) || !model" @click="run">测试调用</a-button>
      <span class="kt__muted">使用该 Key 调用 {{ model }} 一次，按正常价格计费</span>
    </div>
    <div v-if="result?.ok" class="kt__ok">
      <IconCheckCircleFill class="kt__icon" />调用成功，耗时 {{ sec(result.duration_ms) }}<template v-if="result.output_tokens">，输入 {{ result.input_tokens }} / 输出 {{ result.output_tokens }} Token</template>。
      <span v-if="result.reply" class="kt__reply">回复（{{ AI_LABEL }}）：{{ result.reply }}</span>
      <div class="kt__muted">请求 ID：{{ result.request_id }}</div>
      <div v-if="evidenceState === 'loading'" class="kt__muted">正在读取本次调用的供应挂牌与费用…</div>
      <dl v-else-if="evidenceState === 'done'" class="kt__ev">
        <template v-for="r in evidence" :key="r.label">
          <dt>{{ r.label }}</dt>
          <dd :class="{ 'kt__ev-strong': r.strong }">{{ r.text }}</dd>
        </template>
      </dl>
      <div v-else-if="evidenceState === 'late'" class="kt__muted">
        本次调用的供应挂牌与费用稍后可在<a-link :hoverable="false" @click="router.push({ path: '/buy/usage', query: { request_id: result.request_id } })">用量明细</a-link>查看。
      </div>
    </div>
    <div v-else-if="result" class="kt__fail">
      <IconCloseCircleFill class="kt__icon" />
      <template v-if="isBalance(result)">余额不足，充值后即可调用。</template>
      <template v-else-if="result.request_id">调用失败（{{ result.status }} {{ result.error_code }}）：{{ result.message }}</template>
      <template v-else>{{ result.message }}</template>
      <div v-if="result.fix && !isBalance(result)">处理建议：{{ result.fix }}</div>
      <div class="kt__muted kt__row">
        <span v-if="result.request_id">请求 ID：{{ result.request_id }}</span>
        <a-link v-if="isBalance(result)" :hoverable="false" @click="router.push(result.help || '/wallet')">去充值</a-link>
        <a-link v-else-if="result.help" :hoverable="false" @click="router.push(result.help!)">{{ helpLabel(result) }}</a-link>
      </div>
    </div>
    <div v-else-if="failText" class="kt__fail">{{ failText }}</div>
  </div>
</template>

<style scoped>
.kt { display: flex; flex-direction: column; gap: 4px; margin-top: 6px; }
.kt__row { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.kt__muted { font-size: 12px; color: var(--st-text-3); }
.kt__ok { font-size: 12px; color: var(--st-success); line-height: 18px; }
.kt__reply { color: var(--st-text-2); word-break: break-all; }
.kt__icon { margin-right: 4px; vertical-align: -2px; }
.kt__fail { font-size: 12px; color: var(--st-danger); line-height: 18px; }
.kt__ev {
  margin: 6px 0 0; padding: 8px 10px; border-radius: 6px; background: var(--st-bg-2, var(--st-table-line));
  display: grid; grid-template-columns: max-content 1fr; gap: 4px 12px; font-size: 12px; line-height: 18px;
}
.kt__ev dt { color: var(--st-text-3); }
.kt__ev dd { margin: 0; color: var(--st-text-1); word-break: break-all; }
.kt__ev-strong { font-weight: 500; }
</style>
