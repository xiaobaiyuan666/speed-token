<script setup lang="ts">
/**
 * 登记验真基线：上新向导第 4 步与基线抽屉共用。
 * 粘贴或上传采集工具产出的基线 JSON（POST /admin/baselines 请求体，或只有分词样本的映射），前端按后端规则校验后登记；
 * 勾选「登记后选用」时再走 patchModel 选用（与基线抽屉「设为当前」同一个接口，目录变更记录里留原因）。
 * 采集会产生调用费用，由运营用采集工具手动执行，本弹窗只登记结果。
 */
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { createBaseline, patchModel, type Baseline } from '@/api/admin/models'
import { checkBaselineJSON } from './baseline-import'

const props = defineProps<{ code: string | null; hasCurrent?: boolean }>()
const visible = defineModel<boolean>('visible', { default: false })
const emit = defineEmits<{ registered: [b: Baseline, selected: boolean] }>()

const text = ref('')
const version = ref('')
const select = ref(true)
const fileName = ref('')
const saving = ref(false)
const fileInput = ref<HTMLInputElement | null>(null)
/** 登记成功但选用失败时记下，避免重复登记（再点只补选用） */
const registered = ref<Baseline | null>(null)

watch(visible, (v) => {
  if (!v) return
  text.value = ''
  version.value = ''
  fileName.value = ''
  registered.value = null
  // 已有当前基线时默认只登记，免得在售挂牌的基线被悄悄换掉
  select.value = !props.hasCurrent
})

const check = computed(() => (text.value.trim() ? checkBaselineJSON(text.value, props.code ?? '', version.value, false) : null))
watch(
  () => check.value?.version,
  (v) => {
    if (v && !version.value) version.value = v
  },
)

const MAX_BYTES = 8 << 20
async function onFile(e: Event) {
  const f = (e.target as HTMLInputElement).files?.[0]
  if (!f) return
  if (f.size > MAX_BYTES) {
    Message.error('文件超过 8 MB')
    return
  }
  try {
    text.value = await f.text()
    fileName.value = f.name
  } catch {
    Message.error('读取文件失败')
  } finally {
    if (fileInput.value) fileInput.value.value = ''
  }
}

async function selectIt(b: Baseline): Promise<boolean> {
  try {
    await patchModel(b.model_code, { baseline_version: b.version, reason: `选用验真基线 ${b.version}` })
    return true
  } catch {
    return false
  }
}

/** on-before-ok：返回 true 才关弹窗 */
async function submit(): Promise<boolean> {
  if (!props.code) return false
  saving.value = true
  try {
    let b = registered.value
    if (!b) {
      const c = checkBaselineJSON(text.value, props.code, version.value, false)
      if (!c.body) return false
      b = await createBaseline(c.body)
      registered.value = b
    }
    if (select.value) {
      if (!(await selectIt(b))) {
        Message.warning(`基线 ${b.version} 已登记，但选用失败，请重试或在基线列表中设为当前`)
        return false
      }
      Message.success(`已登记并选用基线 ${b.version}，计数校准将在后台完成`)
    } else Message.success(`已登记基线 ${b.version}，计数校准将在后台完成`)
    emit('registered', b, select.value)
    return true
  } catch {
    /* http 已提示 */
    return false
  } finally {
    saving.value = false
  }
}
const okText = computed(() => (registered.value ? '选用' : select.value ? '登记并选用' : '登记'))
</script>

<template>
  <a-modal :mask-closable="false" v-model:visible="visible" :width="680" :title="`登记验真基线　${code ?? ''}`" :ok-text="okText" :ok-loading="saving"
    :ok-button-props="{ disabled: !registered && !check?.body }" :on-before-ok="submit" unmount-on-close>
    <a-alert type="info" class="rb__gap">
      粘贴或上传采集得到的基线文件（JSON）。
    </a-alert>
    <a-form layout="vertical" :model="{}">
      <a-form-item label="基线文件">
        <a-textarea v-model="text" :auto-size="{ minRows: 8, maxRows: 16 }" class="st-num" placeholder='{"version": "2026-11-18", "tokenizer_samples": {"tk01": {"in": 1234}}, "answer_profile": {"score_min_ppm": 600000}, "perf_range": {"tps_min": 20}}' :disabled="!!registered" />
        <template #extra>
          <a-space :size="8">
            <a-button size="mini" :disabled="!!registered" @click="fileInput?.click()">上传 .json 文件</a-button>
            <span v-if="fileName" class="rb__sub">{{ fileName }}</span>
          </a-space>
          <input ref="fileInput" type="file" accept=".json,application/json" class="rb__file" @change="onFile" />
        </template>
      </a-form-item>
      <a-form-item label="版本号" :help="'字母、数字、点、下划线、连字符，最长 64 个字符；基线文件中有版本号时自动带出'">
        <a-input v-model="version" placeholder="如 2026-11-18-official" :max-length="64" :disabled="!!registered" />
      </a-form-item>
      <a-checkbox v-model="select">登记后选用为当前基线{{ hasCurrent ? '（将替换当前基线，之后的验真按新基线核对）' : '' }}</a-checkbox>
    </a-form>
    <div v-if="check" class="rb__check">
      <a-alert v-if="check.errors.length" type="error">
        <div v-for="(e, i) in check.errors" :key="i">{{ e.split('\n')[0] }}<div v-if="e.includes('\n')" class="rb__sub">{{ e.split('\n').slice(1).join(' ') }}</div></div>
      </a-alert>
      <a-alert v-else type="success">校验通过：{{ check.sampleCount }} 条分词样本，版本 {{ version || check.version }}</a-alert>
      <a-alert v-if="check.warnings.length" type="warning" class="rb__gap-top">
        <div v-for="(w, i) in check.warnings.slice(0, 8)" :key="i">{{ w }}</div>
        <div v-if="check.warnings.length > 8">另有 {{ check.warnings.length - 8 }} 条提示</div>
      </a-alert>
    </div>
  </a-modal>
</template>

<style scoped>
.rb__gap { margin-bottom: 12px; }
.rb__gap-top { margin-top: 8px; }
.rb__sub { font-size: 12px; color: var(--st-text-3); }
.rb__file { display: none; }
.rb__check { margin-top: 12px; }
</style>
