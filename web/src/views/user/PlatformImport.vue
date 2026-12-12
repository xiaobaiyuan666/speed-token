<script setup lang="ts">
/**
 * 导入上游平台。三步：
 * 1. 平台信息（StepPlatform）：接口地址、名称、出站代理、平台类型、充值汇率、加价比例、成本同步授权与方式；
 * 2. 分组（StepGroups）：粘贴 Key（默认），或 Sub2API 部分站点用访问令牌读取分组；
 * 3. 确认（StepPreview）：分组 × 模型的成本与建议售价，逐格改价后提交验真，成功后跳平台详情。
 *    默认只勾选并展开本次第二步新建的分组；没有本次新建的分组时，只勾选还没有提交过的分组，其余收进页底「其他分组」。
 * 地址参数：?platform=spl_x 从平台详情「新增分组」进来，直接从第二步开始（复用第二、三步组件）；再带 step=3 直接到确认（继续未提交的导入）。
 * 代理明文与访问令牌只在页面内存里，不写本地草稿。
 */
import { computed, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import { getPlatform, type CreatePlatformResp, type ImportSubmitResp, type PlatformDTO } from '@/api/console/sell-platforms'
import { getEligibility } from '@/api/console/sell-onboarding'
import type { ProxyForm } from '@/utils/proxy'
import StepPlatform from './PlatformImport/StepPlatform.vue'
import StepGroups from './PlatformImport/StepGroups.vue'
import StepPreview from './PlatformImport/StepPreview.vue'
import { PLATFORM_TYPE_TEXT } from './PlatformImport/import-utils'
import { errText } from './AssetDetail/sell-utils'

const route = useRoute()
const router = useRouter()

const step = ref(1)
const platform = ref<PlatformDTO | null>(null)
const proxy = ref<ProxyForm | null>(null)
const groupReadSupported = ref<boolean | undefined>(undefined)
/** 本次第二步新建的分组（资产 ID），第三步据此默认勾选 */
const createdIds = ref<string[]>([])
const detectErr = ref('')
const loading = ref(false)
const loadErr = ref('')
const termsVersion = ref<string | null>(null)
const frozen = ref(false)
const addMode = computed(() => typeof route.query.platform === 'string' && !!route.query.platform)

const stepPlatform = ref<InstanceType<typeof StepPlatform> | null>(null)
const stepGroups = ref<InstanceType<typeof StepGroups> | null>(null)
const stepPreview = ref<InstanceType<typeof StepPreview> | null>(null)

onMounted(async () => {
  getEligibility()
    .then((e) => {
      termsVersion.value = e.agreement_version ?? null
      frozen.value = !!e.frozen
    })
    .catch(() => undefined)
  if (!addMode.value) return
  loading.value = true
  try {
    const d = await getPlatform(String(route.query.platform), { silent: true })
    platform.value = d.platform
    step.value = route.query.step === '3' ? 3 : 2
  } catch (e) {
    loadErr.value = errText(e)
  } finally {
    loading.value = false
  }
})

function onCreated(r: CreatePlatformResp, px: ProxyForm | null) {
  platform.value = r.platform
  proxy.value = px
  groupReadSupported.value = r.detect.group_read_supported
  detectErr.value = r.detect.error ?? ''
  Message.success(`平台已创建（${PLATFORM_TYPE_TEXT[r.platform.platform_type] ?? r.platform.platform_type}）`)
  step.value = 2
}

function onGroupsCreated(assetIds: string[]) {
  for (const a of assetIds) if (!createdIds.value.includes(a)) createdIds.value.push(a)
  step.value = 3
}

function onSubmitted(r: ImportSubmitResp) {
  const n = r.groups.reduce((s, g) => s + g.listings.length, 0)
  Message.success(`已提交 ${n} 个挂牌，开始自动验真；未通过验真的挂牌会在分组表中标出`)
  router.push(`/sell/platforms/${r.platform.id}`)
}

const title = computed(() => (addMode.value ? '新增分组' : '导入上游平台'))
</script>

<template>
  <div class="st-page">
    <PageHeader :title="title" :breadcrumb="['卖家中心', '上游平台', title]" description="一个上游平台对应多个分组：每个分组一个资产，分组下每个模型一个挂牌，统一进入验真。" />

    <a-alert v-if="loadErr" type="error" class="pi__mb">{{ loadErr }}</a-alert>
    <a-alert v-if="frozen" type="warning" class="pi__mb">卖出能力已冻结，暂时不能导入。</a-alert>

    <div class="st-card pi__main">
      <a-steps :current="step" class="pi__steps" label-placement="horizontal">
        <a-step>平台信息</a-step>
        <a-step>分组</a-step>
        <a-step>确认</a-step>
      </a-steps>

      <a-spin :loading="loading" class="pi__spin">
        <StepPlatform v-if="step === 1" ref="stepPlatform" :disabled="frozen" @created="onCreated" />
        <template v-else-if="platform">
          <a-alert v-if="step === 2 && detectErr" type="warning" class="pi__mb">平台识别未完成：{{ detectErr }}。已按「{{ PLATFORM_TYPE_TEXT[platform.platform_type] ?? platform.platform_type }}」处理，可稍后在平台详情里修改平台类型。</a-alert>
          <StepGroups v-if="step === 2" ref="stepGroups" :platform="platform" :proxy="proxy" :group-read-supported="groupReadSupported" @created="onGroupsCreated" />
          <StepPreview v-else-if="step === 3" ref="stepPreview" :platform="platform" :terms-version="termsVersion" :created-ids="createdIds" @submitted="onSubmitted" />
        </template>
      </a-spin>

      <div class="pi__foot">
        <template v-if="step === 1">
          <a-button @click="router.push('/sell/platforms')">取消</a-button>
          <a-button type="primary" :loading="stepPlatform?.saving" :disabled="frozen" @click="stepPlatform?.submit()">创建平台并下一步</a-button>
        </template>
        <template v-else-if="step === 2 && platform">
          <a-button @click="router.push(`/sell/platforms/${platform.id}`)">稍后再添加</a-button>
          <a-button @click="step = 3">查看待提交的分组</a-button>
          <a-button type="primary" :disabled="!stepGroups?.created.length" @click="stepGroups?.next()">下一步</a-button>
        </template>
        <template v-else-if="step === 3 && platform">
          <a-button @click="step = 2">上一步</a-button>
          <a-button type="primary" :loading="stepPreview?.saving" :disabled="frozen || stepPreview?.pending || stepPreview?.quotaOver" @click="stepPreview?.confirmSubmit()">
            提交验真{{ stepPreview?.checkedCount ? `（${stepPreview.checkedCount} 个挂牌）` : '' }}
          </a-button>
        </template>
      </div>
    </div>
  </div>
</template>

<style scoped>
.pi__mb { margin-bottom: 12px; }
.pi__main { padding: 20px 24px; }
.pi__steps { max-width: 760px; margin: 0 auto 24px; }
.pi__spin { display: block; width: 100%; }
.pi__foot { display: flex; justify-content: flex-end; gap: 8px; margin-top: 20px; padding-top: 16px; border-top: 1px solid var(--st-border, var(--color-border-2)); }
</style>
