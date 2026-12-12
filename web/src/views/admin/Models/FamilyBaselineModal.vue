<script setup lang="ts">
/**
 * 沿用同族基线：同一厂商同一代模型用同一个分词器（实测 GPT 各型号、Claude 5.x 各型号计数一致），
 * 从已有基线的同厂商模型复制当前基线给本模型（可顺带勾选同厂商其他还没有基线的模型）。
 * 复制分词样本、计量容差与协议形态；答题得分与速度区间不复制（随模型大小不同）。版本名 family-<来源>-<日期>，设为当前基线。
 */
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { copyBaseline, listModels, type CatalogModel } from '@/api/admin/models'

const props = defineProps<{ model: CatalogModel | null }>()
const visible = defineModel<boolean>('visible', { default: false })
const emit = defineEmits<{ copied: [] }>()

const all = ref<CatalogModel[]>([])
const loading = ref(false)
const from = ref('')
const targets = ref<string[]>([])
const saving = ref(false)

/** 公共前缀长度：claude-opus-4-7 与 claude-opus-4-8 比与 claude-sonnet-4-6 更近 */
function common(a: string, b: string) {
  let i = 0
  while (i < a.length && i < b.length && a[i] === b[i]) i++
  return i
}

const sources = computed(() => {
  const m = props.model
  if (!m) return []
  return all.value
    .filter((x) => x.baseline_version && x.model_code !== m.model_code && x.vendor === m.vendor)
    .sort((a, b) => common(b.model_code, m.model_code) - common(a.model_code, m.model_code) || a.model_code.localeCompare(b.model_code))
})
const others = computed(() => {
  const m = props.model
  if (!m) return []
  return all.value.filter((x) => !x.baseline_version && x.vendor === m.vendor && x.model_code !== m.model_code)
})

async function loadAll() {
  loading.value = true
  try {
    const out: CatalogModel[] = []
    for (let page = 1; page <= 10; page++) {
      const r = await listModels({ page, page_size: 100 }, { silent: true })
      out.push(...(r.items ?? []))
      if (out.length >= r.total || !(r.items ?? []).length) break
    }
    all.value = out
  } catch {
    all.value = []
  } finally {
    loading.value = false
  }
}

watch(visible, async (v) => {
  if (!v || !props.model) return
  targets.value = []
  from.value = ''
  await loadAll()
  from.value = sources.value[0]?.model_code ?? ''
})

async function onOk() {
  if (!props.model || !from.value) return false
  saving.value = true
  try {
    const r = await copyBaseline(from.value, [props.model.model_code, ...targets.value])
    Message.success(`已沿用 ${from.value} 的基线（${r.items.length} 个模型，版本 ${r.version}），计数校准约 30 秒后完成`)
    emit('copied')
    return true
  } catch {
    return false
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <a-modal :mask-closable="false" v-model:visible="visible" :width="600" :title="`沿用同族基线　${model?.model_code ?? ''}`" ok-text="沿用" :ok-loading="saving"
    :ok-button-props="{ disabled: !from }" :on-before-ok="onOk">
    <a-alert type="info" class="fb-gap">同一厂商同一代模型使用同一个分词器，可直接沿用已采集模型的基线（不产生采集费用）。
      复制分词样本、计量容差与协议形态；答题得分与速度区间不复制。若该模型实际计数不同，上架验真会判计量不符，届时请改为采集正式基线。</a-alert>
    <a-spin :loading="loading" class="fb-full">
      <a-form layout="vertical" :model="{}">
        <a-form-item label="来源模型" :help="sources.length ? '按名称相近程度排序，第一个为推荐' : `同厂商（${model?.vendor ?? ''}）暂无已登记基线的模型`">
          <a-select v-model="from" placeholder="选择已有基线的同厂商模型" allow-search>
            <a-option v-for="s in sources" :key="s.model_code" :value="s.model_code">{{ s.model_code }}<span class="fb-sub">　{{ s.baseline_version }}</span></a-option>
          </a-select>
        </a-form-item>
        <a-form-item v-if="others.length" label="同时用于（可选）" help="同厂商还没有验真基线的其他模型">
          <a-select v-model="targets" multiple allow-search allow-clear placeholder="选择模型" :max-tag-count="6">
            <a-option v-for="o in others" :key="o.model_code" :value="o.model_code">{{ o.model_code }}</a-option>
          </a-select>
        </a-form-item>
      </a-form>
    </a-spin>
  </a-modal>
</template>

<style scoped>
.fb-gap { margin-bottom: 16px; }
.fb-full { display: block; }
.fb-sub { color: var(--color-text-3); font-size: 12px; }
</style>
