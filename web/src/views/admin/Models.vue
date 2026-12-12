<script setup lang="ts">
/**
 * 模型目录与官方端点
 * 页签：模型目录（Models/CatalogTab）、待收录模型（Models/GapsTab）、模型价格表（Models/EnginePricesTab；原名「引擎价格表」）、服务费率（Models/FeeTab；原名「费率与限价」，限价在模型目录编辑里设置）。
 * 页签地址不变：?tab=engine、?tab=fees。页头说明按单管理员 / 多人模式分别写。
 * 官方端点（Models/EndpointsTab）入口：模型目录筛选栏右侧的文字链接「官方端点（N）」与接入进度里的「去登记」打开它，
 * 直接打开 ?tab=endpoints 照常可用；页面顶部「返回模型目录」回到目录。
 * 数据导入不在界面提供：在服务器上用 speedtoken import-init 发起、--approve 复核；旧链接 ?tab=imports 回落到模型目录。
 * 运营、超管可进全部页签；财务只进「服务费率」。
 */
import { computed, nextTick, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import { fourEyesText } from './admin2/helpers'
import CatalogTab from './Models/CatalogTab.vue'
import EndpointsTab from './Models/EndpointsTab.vue'
import FeeTab from './Models/FeeTab.vue'
import GapsTab from './Models/GapsTab.vue'
import EnginePricesTab from './Models/EnginePricesTab.vue'

type Tab = 'catalog' | 'gaps' | 'engine' | 'endpoints' | 'fees'
const route = useRoute()
const router = useRouter()
const admin = useAdminSessionStore()
const canCatalog = computed(() => admin.hasRole(['ops']))

const q = String(route.query.tab ?? '')
const tab = ref<Tab>(canCatalog.value ? (q === 'endpoints' || q === 'fees' || q === 'gaps' || q === 'engine' ? q : 'catalog') : 'fees')
watch(tab, (t) => router.replace({ query: { ...route.query, tab: t === 'catalog' ? undefined : t } }))
watch(canCatalog, (c) => {
  if (!c) tab.value = 'fees'
})

const catalogRef = ref<InstanceType<typeof CatalogTab> | null>(null)
const endpointsRef = ref<InstanceType<typeof EndpointsTab> | null>(null)
/** 待收录模型「加入目录」：切到模型目录，打开新建（预填模型名），保存后自动打开接入进度 */
async function addFromPending(name: string) {
  tab.value = 'catalog'
  await nextTick()
  catalogRef.value?.openCreate(name)
}
async function viewOnboarding(code: string) {
  tab.value = 'catalog'
  await nextTick()
  catalogRef.value?.openOnboarding(code)
}
</script>

<template>
  <div class="st-page">
    <PageHeader title="模型与价格" description="维护模型目录、官方参考价、限价与平台服务费率。" :help="`官方端点用于识别「官方直连」挂牌；${fourEyesText('服务费率由财务提交、超管复核后生效。', '服务费率提交即生效。')}`">
      <template #extra>
        <a-button v-if="tab === 'catalog'" type="primary" @click="catalogRef?.openCreate()"><template #icon><icon-plus /></template>新增模型</a-button>
        <a-button v-else-if="tab === 'endpoints'" type="primary" @click="endpointsRef?.openForm()"><template #icon><icon-plus /></template>新增端点</a-button>
      </template>
    </PageHeader>

    <!-- 官方端点：不占页签，从目录页文字链接或 ?tab=endpoints 打开 -->
    <div v-if="canCatalog && tab === 'endpoints'" class="st-card md-card md-endpoints">
      <div class="md-endpoints__head">
        <a-link @click="tab = 'catalog'"><icon-left /> 返回模型目录</a-link>
        <span class="md-endpoints__title">官方端点</span>
        <span class="md-endpoints__sub">卖家接口地址的主机名与官方端点一致时，挂牌标注「官方直连」；不影响上架。</span>
      </div>
      <EndpointsTab ref="endpointsRef" />
    </div>
    <!-- 目录页签区用 v-show 保留：打开官方端点再返回时，目录的搜索、筛选、页码不丢 -->
    <div v-show="!(canCatalog && tab === 'endpoints')" class="st-card md-card">
      <a-tabs v-model:active-key="tab" type="rounded" lazy-load class="md-tabs">
        <a-tab-pane v-if="canCatalog" key="catalog" title="模型目录"><CatalogTab ref="catalogRef" @endpoint="tab = 'endpoints'" /></a-tab-pane>
        <a-tab-pane v-if="canCatalog" key="gaps" title="待收录模型"><GapsTab @start="addFromPending" @view="viewOnboarding" /></a-tab-pane>
        <a-tab-pane v-if="canCatalog" key="engine" title="模型价格表"><EnginePricesTab @imported="catalogRef?.load()" /></a-tab-pane>
        <a-tab-pane key="fees" title="服务费率"><FeeTab /></a-tab-pane>
      </a-tabs>
    </div>
  </div>
</template>

<style scoped>
.md-card { padding-top: 8px; }
.md-tabs :deep(.arco-tabs-content) { padding-top: 12px; }
.md-endpoints { padding-top: 16px; }
.md-endpoints__head { display: flex; align-items: baseline; flex-wrap: wrap; gap: 12px; margin-bottom: 12px; }
.md-endpoints__title { font-weight: 600; font-size: 15px; }
.md-endpoints__sub { font-size: 12px; color: var(--st-text-3); }
</style>
