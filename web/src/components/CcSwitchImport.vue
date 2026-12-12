<script setup lang="ts">
/**
 * 「一键导入到 CC Switch」——用完整 Key 生成 ccswitch:// 深链，把本站加成所选应用的供应商（与 Sub2API 同一做法，
 * 覆盖本站接口能服务的全部 CC Switch 应用，见 utils/ccswitch.ts CC_APPS）。导入后 CC Switch 卡片上显示可用余额。
 * 只在拿得到明文 Key 的地方用（创建 / 重置成功弹窗、快速开始刚建好 Key 时）。
 * 模型：Claude Code 用它自带的 Claude 模型列表，不选；其余应用要指定模型，按应用推荐词与 Key 的模型范围默认选一个在售对话模型，可改。
 * Codex、Grok Build 走 /v1/responses，带自定义工具时只能用原生支持 Responses 的挂牌：这类模型排前面、标「原生」并默认选它，
 * 选了不原生的给提示。
 */
import { computed, onMounted, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { getTicker } from '@/api/market'
import { CC_APPS, ccAppOf, ccSwitchLink, needsNative, pickModel } from '@/utils/ccswitch'

const props = defineProps<{ secret: string; base: string; scope?: string[] | null }>()

const appID = ref('claude')
const app = computed(() => ccAppOf(appID.value) ?? CC_APPS[0])
const onSale = ref<string[]>([])
const native = ref<string[]>([])
const model = ref<string>('')
const options = computed(() => {
  const all = props.scope?.length ? onSale.value.filter((m) => props.scope!.includes(m)) : onSale.value
  if (!needsNative(app.value)) return all
  return [...all.filter((m) => native.value.includes(m)), ...all.filter((m) => !native.value.includes(m))]
})
const showNative = computed(() => needsNative(app.value))
const nonNativeWarn = computed(() => showNative.value && !!model.value && !native.value.includes(model.value))

onMounted(async () => {
  try {
    const t = await getTicker(undefined, { silent: true })
    const chat = (t.data?.items ?? []).filter((r) => r.listing_count > 0 && (r.kind ?? 'chat') === 'chat')
    onSale.value = chat.map((r) => r.model_code)
    native.value = chat.filter((r) => r.responses_native).map((r) => r.model_code)
  } catch {
    onSale.value = []
    native.value = []
  }
})
// 切应用时按推荐重选模型
watch([appID, onSale], () => (model.value = pickModel(app.value, onSale.value, props.scope, native.value) ?? ''), { immediate: true })

const groups = [
  { key: 'coding', title: '编程助手' },
  { key: 'agent', title: '通用 Agent' },
] as const
const canImport = computed(() => !!props.secret && !!props.base && (!app.value.needsModel || !!model.value))

function open() {
  if (!canImport.value) return
  const icon = typeof window !== 'undefined' && window.location.protocol === 'https:' ? `${window.location.origin}/favicon.svg` : null
  const link = ccSwitchLink({ app: app.value.id, base: props.base, key: props.secret, model: app.value.needsModel ? model.value : null, iconUrl: icon })
  if (!link) return
  window.location.href = link
  Message.info(`正在打开 CC Switch，在弹出的窗口里确认导入到 ${app.value.label}`)
}
</script>

<template>
  <div class="ccs">
    <div class="ccs__row">
      <span class="ccs__label">一键导入到 CC Switch</span>
      <a-select v-model="appID" size="small" class="ccs__app">
        <a-optgroup v-for="g in groups" :key="g.key" :label="g.title">
          <a-option v-for="a in CC_APPS.filter((x) => x.group === g.key)" :key="a.id" :value="a.id">{{ a.label }}</a-option>
        </a-optgroup>
      </a-select>
      <a-select v-if="app.needsModel" v-model="model" size="small" class="ccs__model" allow-search placeholder="选择模型" :disabled="!options.length">
        <a-option v-for="m in options" :key="m" :value="m">{{ m }}<span v-if="showNative && native.includes(m)" class="ccs__tag">原生</span></a-option>
      </a-select>
      <a-button size="small" type="primary" :disabled="!canImport" @click="open">导入</a-button>
    </div>
    <div v-if="nonNativeWarn" class="ccs__warn">
      {{ model }} 暂无原生支持 Responses API 的挂牌，{{ app.label }} 的部分工具（如改文件）会调用失败。建议选标「原生」的模型。
    </div>
    <div class="ccs__note">
      <template v-if="!app.needsModel">Claude Code 使用它自带的 Claude 模型列表。</template>
      导入后在 CC Switch 里切换到 SpeedToken 即可使用，卡片上显示可用余额。还没装？
      <a href="https://github.com/farion1231/cc-switch/releases" target="_blank" rel="noopener noreferrer">下载 CC Switch</a>
    </div>
  </div>
</template>

<style scoped>
.ccs { display: flex; flex-direction: column; gap: 6px; }
.ccs__row { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 8px; justify-content: inherit; }
.ccs__label { font-size: 13px; color: var(--st-text-2); font-weight: 500; }
.ccs__app { width: 160px; }
.ccs__model { width: 190px; }
.ccs__note { font-size: 12px; color: var(--st-text-3); }
.ccs__warn { font-size: 12px; color: var(--st-warning); }
.ccs__tag { margin-left: 6px; font-size: 11px; color: var(--st-success); }
</style>
