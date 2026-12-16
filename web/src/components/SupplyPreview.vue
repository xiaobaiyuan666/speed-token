<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { http, p } from '@/api/http'
import { isApiError } from '@/api/errors'
import { coolingText, previewWorkload, supplyText, type CallType, type SupplySummary, type Workload } from './supplyPreview'

const props = defineProps<{ keyId: string; model: string; callType: CallType; smart: boolean; stream?: boolean; originalInput?: number }>()
const blank = (): Workload => ({ input: '', max: '', tools: false, vision: false, json: false })
const request = ref<Workload>({ ...blank(), stream: props.stream })
const chat = computed(() => !['embeddings', 'rerank'].includes(props.callType))
const workload = computed(() => previewWorkload(request.value, props.callType))
watch(() => [props.model.split('@')[0], props.callType, props.stream], () => { request.value = { ...blank(), stream: props.stream } })
const result = ref<SupplySummary>()
const failure = ref('')
const refresh = ref(0)
const pinned = computed(() => props.model.includes('@'))
const cooling = computed(() => result.value && coolingText(result.value, props.callType, request.value.stream))
const warning = computed(() => !!failure.value || !!cooling.value || !!result.value && (!!result.value.error_code || result.value.pin_conflict || result.value.unconfirmed ||
  (pinned.value ? props.smart && !result.value.other_sellers : result.value.sellers === 1)))

watch(() => [props.keyId, props.model, props.callType, props.smart, refresh.value, workload.value], (_, __, onCleanup) => {
  result.value = undefined
  failure.value = workload.value.error ?? ''
  if (failure.value) return
  const { query } = workload.value
  const { keyId, model, callType, smart } = props
  const controller = new AbortController()
  const signal = controller.signal
  const timer = setTimeout(async () => {
    try {
      const data = await http.get<SupplySummary>(p`/console/buy/keys/${keyId}/route-preview`, {
        query: { ...query, model, call_type: callType, fallback: smart ? 'smart' : undefined }, signal, silent: true,
      })
      if (!signal.aborted) result.value = data
    } catch (e) {
      if (!signal.aborted) failure.value = isApiError(e) && e.status === 404 ? '原 Key 已不可用，请更换 Key' : '暂时无法检查供应'
    }
  }, 180)
  onCleanup(() => { clearTimeout(timer); controller.abort() })
}, { immediate: true })
</script>

<template>
  <div class="supply-preview" :class="{ warning }">
    <div class="summary" role="status">
      <span>供应预检</span>
      <strong>{{ result ? supplyText(result, pinned, smart) : failure || '正在检查…' }}</strong>
      <router-link v-if="result?.help" :to="result.help">去处理</router-link>
      <button v-if="!workload.error && (failure || result)" type="button" @click="refresh++">重新检查</button>
    </div>
    <div v-if="cooling" role="status">{{ cooling }}</div>
    <div v-if="result?.backup_error">{{ result.backup_error }}</div>
    <div v-if="result?.pin_conflict">指定调用仍会尝试该报价，预检不会替你切换。</div>
    <div v-if="result?.unconfirmed">{{ result.unconfirmed }} 条报价的上限或能力待确认。</div>
    <details>
      <summary>{{ chat ? '按请求检查' : '检查范围' }} · 不调用、不计费<span v-if="workload.tags.length" class="selected"> · {{ workload.tags.join(' · ') }}</span></summary>
      <template v-if="chat">
        <div class="sizes">
          <label>预计输入 token<input v-model="request.input" inputmode="numeric" placeholder="不限" autocomplete="off" /></label>
          <label>输出上限 token<input v-model="request.max" inputmode="numeric" placeholder="不限" autocomplete="off" /></label>
        </div>
        <div class="options">
          <label><input v-model="request.stream" type="checkbox" />流式响应</label>
          <label><input v-model="request.tools" type="checkbox" />工具调用</label>
          <label><input v-model="request.vision" type="checkbox" />图片输入</label>
          <label v-if="callType !== 'messages'"><input v-model="request.json" type="checkbox" />JSON 模式</label>
          <button v-if="originalInput" type="button" @click="request.input = String(originalInput)">带入原输入 {{ originalInput }} token</button>
          <button v-if="workload.tags.length || workload.error" type="button" @click="request = blank()">清空条件</button>
        </div>
        <div>条件仅用于预检，示例和路由设置不变。</div>
      </template>
      按当前 Key 和模型筛选，不含跨模型回退。实际交付还受限流和上游状态影响。
    </details>
  </div>
</template>

<style scoped>
.supply-preview { font-size: 12px; line-height: 1.6; color: var(--st-text-2); border-left: 3px solid rgb(var(--primary-5)); padding: 2px 0 2px 10px; overflow-wrap: anywhere; }
.warning { border-color: var(--st-warning); }
.summary { display: flex; flex-wrap: wrap; align-items: baseline; gap: 2px 8px; }
strong { font-weight: 500; font-size: 13px; color: var(--st-text-1); }
button, a { font: inherit; background: none; border: 0; padding: 0; cursor: pointer; color: rgb(var(--primary-6)); }
button:hover, a:hover { text-decoration: underline; }
summary { cursor: pointer; width: fit-content; }
details[open] .selected { display: none; }
.sizes, .options { display: flex; flex-wrap: wrap; gap: 4px 12px; margin: 6px 0; }
.sizes label { display: grid; gap: 3px; flex: 1 1 114px; min-width: 0; max-width: 180px; }
.sizes input { box-sizing: border-box; width: 100%; min-width: 0; border: 1px solid var(--st-table-line); border-radius: 4px; color: var(--st-text-1); background: var(--st-bg-page); padding: 4px 8px; font: inherit; }
.options label { display: flex; align-items: center; min-height: 26px; gap: 5px; cursor: pointer; }
.options input { margin: 0; accent-color: rgb(var(--primary-6)); }
</style>
