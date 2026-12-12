<script setup lang="ts">
/**
 * 模型详情页顶部「选择供应方式」：自动选择 / 按偏好选择 / 指定卖家三张卡 + 调用时填写的模型名 + 一句说明。
 * - 自动选择、按偏好选择改的是账号级路由排序（PUT /api/console/buy/routing {sort}，与「路由配置」页三张卡同一个设置，对全部模型生效）；
 *   游客点「按偏好选择」先登录。排序是高级设置里的首字延迟 / 吞吐优先时也算「按偏好」，这里只显示名称，去路由配置页改。
 * - 指定卖家：选中由报价表的「选用」或本卡触发（父组件交给接入面板 pin / unpin），模型名变成「模型名@短码」。
 * 逻辑见 supply.ts。
 */
import { computed, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import CopyText from '@/components/CopyText.vue'
import { getRouting, putRouting, type RouteSort } from '@/api/console/routing'
import { isApiError } from '@/api/errors'
import { routeMode, sortLabel } from '@/utils/routePrefs'
import { SORT_SUFFIXES, supplyMode, supplyModelName, supplyNote, supplySingle, type SupplyMode } from './supply'

const props = defineProps<{
  modelCode: string
  /** 当前选定的挂牌短码 */
  pinned: string | null
  /** 选定挂牌的「卖家 · 分组」名 */
  pinnedLabel?: string
  /** 可调用的挂牌数（不含本人的、不可调用的） */
  callable: number
  loggedIn: boolean
}>()
const emit = defineEmits<{ pin: []; unpin: [] }>()
const route = useRoute()
const router = useRouter()

const sort = ref<RouteSort | null>(null)
const saving = ref(false)
watch(
  () => props.loggedIn,
  async (v) => {
    sort.value = null
    if (!v) return
    try {
      sort.value = (await getRouting({ silent: true })).prefs?.sort ?? null
    } catch {
      /* 读不到按智能均衡显示，不挡页面 */
    }
  },
  { immediate: true },
)

const mode = computed(() => supplyMode(props.pinned, sort.value))
/** 排序是高级设置里的项（首字延迟 / 吞吐优先）：这里不提供单选，只显示名称 */
const advancedSort = computed(() => routeMode(sort.value) === null)
const note = computed(() => supplyNote(mode.value, props.callable, sortLabel(sort.value)))
const name = computed(() => supplyModelName(props.modelCode, props.pinned))
/** 只有一个可用挂牌时不出三张方式卡 */
const single = computed(() => supplySingle(props.callable, props.pinned))

async function saveSort(s: RouteSort) {
  if (saving.value) return
  saving.value = true
  try {
    const v = await putRouting({ sort: s }, { silent: true })
    sort.value = v.prefs?.sort ?? s
    Message.success(`已切换为「${sortLabel(s)}」，对账号下全部模型生效，1 分钟内生效`)
  } catch (e) {
    Message.error(isApiError(e) ? e.display : '保存失败，请重试')
  } finally {
    saving.value = false
  }
}

function choose(m: SupplyMode) {
  if (m === 'pin') {
    if (!props.pinned) emit('pin')
    return
  }
  if (props.pinned) emit('unpin')
  if (m === 'auto') {
    if (props.loggedIn && sort.value && sort.value !== 'balanced') void saveSort('balanced')
    return
  }
  if (!props.loggedIn) {
    void router.push({ path: '/login', query: { mode: 'code', redirect: route.fullPath } })
    return
  }
  if (!sort.value || sort.value === 'balanced') void saveSort('price')
}
</script>

<template>
  <div class="sm">
    <div class="sm__title">{{ single ? '供应方式' : '选择供应方式' }}</div>
    <div v-if="!single" class="sm__grid" role="radiogroup" aria-label="供应方式">
      <button type="button" class="sm__card" :class="{ on: mode === 'auto' }" role="radio" :aria-checked="mode === 'auto'" @click="choose('auto')">
        <span class="sm__name">自动选择</span>
        <span class="sm__desc">平台按价格、成功率与延迟综合选择，失败自动切换</span>
      </button>
      <button type="button" class="sm__card" :class="{ on: mode === 'pref' }" role="radio" :aria-checked="mode === 'pref'" @click="choose('pref')">
        <span class="sm__name">按偏好选择</span>
        <span class="sm__desc">低价优先或稳定优先，可排除卖家、设置单价上限</span>
      </button>
      <button type="button" class="sm__card" :class="{ on: mode === 'pin' }" role="radio" :aria-checked="mode === 'pin'" :disabled="callable === 0" @click="choose('pin')">
        <span class="sm__name">指定卖家</span>
        <span class="sm__desc">{{ pinned && pinnedLabel ? `已选用：${pinnedLabel}` : '只使用下方报价表中选用的一个挂牌' }}</span>
      </button>
    </div>
    <div v-if="!single && mode === 'pref'" class="sm__pref">
      <a-radio-group v-if="!advancedSort" :model-value="sort ?? undefined" size="small" :disabled="saving" @change="(v) => saveSort(v as RouteSort)">
        <a-radio value="price">低价优先</a-radio>
        <a-radio value="stable">稳定优先</a-radio>
      </a-radio-group>
      <span v-else class="sm__muted">当前为「{{ sortLabel(sort) }}」（路由配置的高级设置）</span>
      <router-link to="/buy/routing" class="sm__link">更多偏好</router-link>
    </div>
    <div class="sm__result">
      <div class="sm__k">调用时填写的模型名</div>
      <CopyText :text="name" mono />
      <p class="sm__note">{{ note }}</p>
      <!-- 请求级路由后缀；只有一个挂牌或已指定挂牌时不出（没有可排序的） -->
      <p v-if="!single && !pinned" class="sm__note sm__suffix">
        只想改这一次请求的选法，在模型名后加后缀：
        <template v-for="s in SORT_SUFFIXES" :key="s.suffix"><code>{{ modelCode }}{{ s.suffix }}</code> {{ s.label }}；</template>不改账号偏好。
      </p>
    </div>
  </div>
</template>

<style scoped>
.sm { display: flex; flex-direction: column; gap: 10px; }
.sm__title { font-size: 15px; font-weight: 600; }
.sm__grid { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 8px; }
.sm__card {
  display: flex; flex-direction: column; gap: 2px; text-align: left; padding: 10px 12px; border-radius: 6px; cursor: pointer;
  background: var(--st-bg-card); border: 1px solid var(--st-table-line); color: var(--st-text-1); font: inherit; min-width: 0;
}
.sm__card.on { border-color: var(--st-primary-fill); box-shadow: inset 0 0 0 1px var(--st-primary-fill); }
.sm__card:disabled { cursor: not-allowed; color: var(--st-text-4); }
.sm__name { font-size: 13px; font-weight: 500; }
.sm__desc { font-size: 12px; line-height: 18px; color: var(--st-text-3); }
.sm__pref { display: flex; align-items: center; flex-wrap: wrap; gap: 8px 16px; font-size: 13px; }
.sm__muted { color: var(--st-text-3); font-size: 12px; }
.sm__link { font-size: 12px; color: var(--st-primary-active); text-decoration: none; }
.sm__result { padding: 10px 12px; border-radius: 6px; background: var(--st-bg-2, var(--st-table-line)); display: flex; flex-direction: column; gap: 2px; align-items: flex-start; }
.sm__k { font-size: 12px; color: var(--st-text-3); }
.sm__suffix code { font-family: var(--st-font-mono, ui-monospace, monospace); font-size: 12px; padding: 0 4px; border-radius: 4px; background: var(--st-bg-card); border: 1px solid var(--st-table-line); }
.sm__note { margin: 2px 0 0; font-size: 12px; line-height: 18px; color: var(--st-text-2); }
@media (max-width: 640px) {
  .sm__grid { grid-template-columns: minmax(0, 1fr); }
}
</style>
