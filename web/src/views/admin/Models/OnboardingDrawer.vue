<script setup lang="ts">
/**
 * 接入进度：一个模型从创建到可上架的步骤清单，每步写明完成情况与待办，点按钮直接处理。
 * 验真基线由运营用采集工具手动采集（会产生调用费用），结果在本步「登记基线」粘贴或上传登记。
 * GET /admin/models/{code}/onboarding
 */
import { computed, ref, watch } from 'vue'
import { getOnboarding, type Onboarding, type OnboardingStep } from '@/api/admin/catalog-gaps'
import RegisterBaselineModal from './RegisterBaselineModal.vue'

const props = defineProps<{ code: string | null }>()
const visible = defineModel<boolean>('visible', { default: false })
type OuterAction = Exclude<NonNullable<OnboardingStep['action']>, 'register_baseline'>
const emit = defineEmits<{ action: [a: OuterAction, code: string]; changed: [] }>()

const data = ref<Onboarding | null>(null)
const loading = ref(false)
async function load() {
  if (!props.code) return
  loading.value = true
  try {
    data.value = await getOnboarding(props.code, { silent: true })
  } catch {
    data.value = null
  } finally {
    loading.value = false
  }
}
watch(visible, (v) => v && void load())
const ACTION_LABEL: Record<NonNullable<OnboardingStep['action']>, string> = {
  edit: '填写', endpoint: '登记端点', register_baseline: '登记基线', baseline: '选用基线', enable: '启用',
}

/* 登记基线：向导里直接弹窗，登记完刷新步骤 */
const regVisible = ref(false)
const hasCurrent = computed(() => !!data.value?.steps.find((s) => s.key === 'baseline_selected')?.done)
function onStep(s: OnboardingStep) {
  if (!s.action || !data.value) return
  if (s.action === 'register_baseline') regVisible.value = true
  else emit('action', s.action, data.value.model_code)
}
function onRegistered() {
  void load()
  emit('changed')
}
defineExpose({ reload: load })
</script>

<template>
  <a-drawer v-model:visible="visible" width="min(560px, 100vw)" :title="`接入进度　${code ?? ''}`" :footer="false">
    <a-spin :loading="loading" class="ob">
      <template v-if="data">
        <a-alert :type="data.listable ? 'success' : 'warning'" class="ob__head">
          <template v-if="data.listable">已满足上架条件。</template>
          <template v-else>尚不能上架，待完成：{{ data.missing.join('、') }}。</template>
          <template v-if="data.gap_sellers > 0">有 {{ data.gap_sellers }} 个卖家申请收录该模型，加入目录后将通知申请卖家。</template>
        </a-alert>
        <a-steps direction="vertical" :current="data.steps.findIndex((s) => !s.done) + 1 || data.steps.length + 1" small>
          <a-step v-for="s in data.steps" :key="s.key" :status="s.done ? 'finish' : 'wait'">
            {{ s.title }}
            <a-tag v-if="s.cost" size="small" class="st-tag st-tag--orange">产生调用费用</a-tag>
            <template #description>
              <div class="ob__detail">{{ s.detail }}</div>
              <a-button v-if="!s.done && s.action" size="mini" type="outline" @click="onStep(s)">{{ ACTION_LABEL[s.action] }}</a-button>
            </template>
          </a-step>
        </a-steps>
        <a-button size="small" @click="load">刷新</a-button>
      </template>
    </a-spin>
    <RegisterBaselineModal v-model:visible="regVisible" :code="code" :has-current="hasCurrent" @registered="onRegistered" />
  </a-drawer>
</template>

<style scoped>
.ob { display: block; }
.ob__head { margin-bottom: 16px; }
.ob__detail { font-size: 12px; color: var(--st-text-3); margin-bottom: 4px; }
</style>
