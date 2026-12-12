<script setup lang="ts">
/**
 * 「高级：自定义路由」抽屉（「Key 安全与『高级：自定义路由』」）。
 * 按模型选若干挂牌、设优先级（1–10，小的先用）和权重（1–100）；同优先级按权重分流，失败先换同级、再降一级。
 * 回退：smart 回落智能路由（默认）/ none 不回落。不配置的模型走平台智能路由。
 * 接口：GET / PUT /api/console/buy/keys/{id}/routes（整体替换）；候选挂牌取该模型的公开报价表（排除自己的挂牌）。
 * 每个模型可配 1～2 个备用模型（跨模型回退链，可以只配回退链不选挂牌）；底部「这把 Key 的路由偏好」逐项覆盖账号级
 * （GET / PUT /api/console/buy/keys/{id}/route-prefs，部分更新，单独保存）。
 * 改版为「路由配置」抽屉：顶部「使用账户路由配置 / 单独设置」；单独设置时同样是三张路由方式卡片
 * （点选即保存）+ 折扣上限 +「高级设置」折叠（原 Key 级偏好表单）；原有按模型的挂牌优先级、权重、备用模型、失败处理收进「自定义路由」折叠区，
 * 仍由底部「保存自定义路由」整体保存。改回「使用账户路由配置」= 清空 Key 级偏好（reset），自定义路由不受影响。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import { IconDelete, IconPlus } from '@arco-design/web-vue/es/icon'
import { getKeyRoutes, putKeyRoutes, type ApiKey, type KeyRoutesView, type RouteFallback, type RouteTargetView } from '@/api/console/keys'
import { getQuotes, type QuoteRow } from '@/api/market'
import { isApiError } from '@/api/errors'
import { microToUnitPrice } from '@/utils/format'
import {
  PRIORITY_MAX,
  PRIORITY_MIN,
  ROUTE_MODELS_MAX,
  ROUTE_TARGETS_MAX,
  WEIGHT_MAX,
  WEIGHT_MIN,
  gradeText,
  groupWarning,
  reasonText,
  routeShares,
  shareText,
} from '@/utils/keyRoutes'
import { errMsg, type ModelOption } from '../Usage/util'
import {
  getKeyRoutePrefs,
  getRouting,
  putKeyRoutePrefs,
  type KeyRoutePrefsView,
  type RoutePrefsView,
  type VendorCaps,
  type VendorRow,
} from '@/api/console/routing'
import {
  FALLBACK_MODELS_MAX,
  checkFallbackModels,
  emptyPrefs,
  fallbackChainText,
  prefsPatch,
  prefsSet,
  prefsSummary,
  routeMode,
  sortLabel,
  type RouteMode,
} from '@/utils/routePrefs'
import RoutePrefsForm from '../Routing/RoutePrefsForm.vue'
import RouteModeCards from '../Routing/RouteModeCards.vue'
import DiscountCapCard from '../Routing/DiscountCapCard.vue'

const props = defineProps<{
  visible: boolean
  apiKey: ApiKey | null
  modelOptions: ModelOption[]
}>()
const emit = defineEmits<{
  'update:visible': [v: boolean]
  saved: [keyId: string, models: string[]]
}>()

interface EditTarget extends RouteTargetView {
  /** 本次新加、尚未保存（可用性是前端按偏好预判的，保存后以后端为准） */
  fresh?: boolean
}
interface EditGroup {
  model_code: string
  fallback: RouteFallback
  targets: EditTarget[]
  /** 跨模型回退链 */
  fallback_models: string[]
}

const loading = ref(false)
const loadError = ref('')
const saving = ref(false)
const view = ref<KeyRoutesView | null>(null)
const groups = ref<EditGroup[]>([])
const snapshot = ref('')
const addModel = ref<string | undefined>(undefined)
/** 每个模型的候选挂牌（报价表），按需加载 */
const quotes = reactive<Record<string, { loading: boolean; error: string; rows: QuoteRow[] }>>({})
const picking = reactive<Record<string, string | undefined>>({})

const title = computed(() => `此 Key 的路由 · ${props.apiKey?.name ?? ''}`) // 与账号级「路由配置」区分

function serialize(gs: EditGroup[]) {
  return JSON.stringify(
    gs.map((g) => ({ m: g.model_code, f: g.fallback, b: g.fallback_models, t: g.targets.map((t) => [t.listing_id, t.priority, t.weight]) })),
  )
}
const routesDirty = computed(() => serialize(groups.value) !== snapshot.value)

/* 这把 Key 的路由偏好（单独保存） */
const clonePrefs = (p: RoutePrefsView | null | undefined): RoutePrefsView => JSON.parse(JSON.stringify(p ?? emptyPrefs()))
const prefsView = ref<KeyRoutePrefsView | null>(null)
const prefsBase = ref<RoutePrefsView>(emptyPrefs())
const prefsDraft = ref<RoutePrefsView>(emptyPrefs())
const prefsError = ref('')
const savingPrefs = ref(false)
const prefsDirty = computed(() => prefsPatch(prefsBase.value, prefsDraft.value) !== null)
const prefsOpen = ref<string[]>([])
/** 自定义路由折叠区（默认收起） */
const routesOpen = ref<string[]>([])
/** 顶部「使用账户路由配置 / 单独设置」：Key 级偏好有任何一项设了即为单独设置；切到单独设置但还没保存任何一项时只是界面状态 */
const keyMode = ref<'account' | 'own'>('account')
const vendors = ref<VendorRow[]>([])
function applyPrefs(v: KeyRoutePrefsView) {
  prefsView.value = v
  prefsBase.value = clonePrefs(v.key)
  prefsDraft.value = clonePrefs(v.key)
  if (prefsSet(v.key)) keyMode.value = 'own'
}
/** 卡片即时保存后只同步这几项的基线与草稿，不冲掉高级设置里未保存的修改 */
function applyPrefsKeys(v: KeyRoutePrefsView, keys: (keyof RoutePrefsView)[]) {
  prefsView.value = v
  const p = clonePrefs(v.key)
  for (const k of keys) {
    ;(prefsBase.value as unknown as Record<string, unknown>)[k] = p[k] ?? null
    ;(prefsDraft.value as unknown as Record<string, unknown>)[k] = JSON.parse(JSON.stringify(p[k] ?? null))
  }
}
const keyCurrentMode = computed(() => routeMode(prefsView.value?.effective.sort))
const keyAdvSortText = computed(() => (keyCurrentMode.value === null ? sortLabel(prefsView.value?.effective.sort) : ''))
const savingMode = ref<RouteMode | null>(null)
async function selectKeyMode(m: RouteMode) {
  const k = props.apiKey
  if (!k) return
  savingMode.value = m
  try {
    applyPrefsKeys(await putKeyRoutePrefs(k.id, { sort: m }, { silent: true }), ['sort'])
    Message.success(`该 Key 已切换为「${sortLabel(m)}」，1 分钟内生效`)
  } catch (e) {
    const msg = errMsg(e, '保存失败，请重试')
    if (msg) Message.error(msg)
  } finally {
    savingMode.value = null
  }
}
const capCard = ref<InstanceType<typeof DiscountCapCard> | null>(null)
const savingCaps = ref(false)
const capsNote = computed(() => (prefsView.value?.key.vendor_caps == null ? '继承账户设置' : '该 Key 单独设置'))
async function saveKeyCaps(caps: VendorCaps) {
  const k = props.apiKey
  if (!k) return
  savingCaps.value = true
  try {
    // Key 级传空对象 = 不限（覆盖账户的折扣上限）
    applyPrefsKeys(await putKeyRoutePrefs(k.id, { vendor_caps: caps }, { silent: true }), ['vendor_caps'])
    capCard.value?.done()
    Message.success('该 Key 的折扣上限已保存，1 分钟内生效')
  } catch (e) {
    const msg = errMsg(e, '保存失败，请重试')
    if (msg) Message.error(msg)
  } finally {
    savingCaps.value = false
  }
}
/** 「使用账户路由配置」时的一句说明 */
const accountText = computed(() => {
  const a = prefsView.value?.account
  const parts = [sortLabel(a?.sort)]
  const s = prefsSummary(a ? { ...a, sort: null } : null)
  if (s) parts.push(s)
  return parts.join(' · ')
})
function onKeyMode(v: string | number | boolean) {
  if (v === 'own') {
    keyMode.value = 'own'
    return
  }
  if (!prefsSet(prefsView.value?.key)) {
    keyMode.value = 'account'
    return
  }
  Modal.warning({
    title: '改为使用账户路由配置？',
    content: '该 Key 单独设置的路由方式、折扣上限与高级设置将清除，自定义路由不受影响。',
    hideCancel: false,
    okText: '确认',
    cancelText: '取消',
    onBeforeOk: async () => {
      await resetPrefs()
      if (!prefsSet(prefsView.value?.key)) keyMode.value = 'account'
      return true
    },
  })
}
async function savePrefs() {
  const k = props.apiKey
  const patch = prefsPatch(prefsBase.value, prefsDraft.value)
  if (!k || !patch) return
  savingPrefs.value = true
  try {
    applyPrefs(await putKeyRoutePrefs(k.id, patch, { silent: true }))
    Message.success('已保存，1 分钟内生效')
  } catch (e) {
    const m = errMsg(e, '保存失败，请重试')
    if (m) Message.error(m)
  } finally {
    savingPrefs.value = false
  }
}
async function resetPrefs() {
  const k = props.apiKey
  if (!k) return
  savingPrefs.value = true
  try {
    applyPrefs(await putKeyRoutePrefs(k.id, { reset: true }, { silent: true }))
    Message.success('该 Key 已改为使用账户路由配置')
  } catch (e) {
    const m = errMsg(e, '操作失败，请重试')
    if (m) Message.error(m)
  } finally {
    savingPrefs.value = false
  }
}
const effectiveSummary = computed(() => prefsSummary(prefsView.value?.effective) || '均为默认')
const dirty = computed(() => routesDirty.value || prefsDirty.value)

function applyView(v: KeyRoutesView) {
  view.value = v
  groups.value = (v.routes ?? []).map((r) => ({
    model_code: r.model_code,
    fallback: r.fallback,
    targets: (r.targets ?? []).map((t) => ({ ...t })),
    fallback_models: [...(r.fallback_models ?? [])],
  }))
  snapshot.value = serialize(groups.value)
}

async function load() {
  const k = props.apiKey
  if (!k) return
  loading.value = true
  loadError.value = ''
  try {
    applyView(await getKeyRoutes(k.id, { silent: true }))
    for (const g of groups.value) ensureQuotes(g.model_code)
    prefsError.value = ''
    getKeyRoutePrefs(k.id, { silent: true })
      .then((v) => applyPrefs(v))
      .catch((e) => (prefsError.value = errMsg(e, '路由配置加载失败')))
    getRouting({ silent: true })
      .then((v) => (vendors.value = v.vendors ?? []))
      .catch(() => {})
  } catch (e) {
    loadError.value = errMsg(e, '加载失败，请重试')
  } finally {
    loading.value = false
  }
}

watch(
  () => props.visible,
  (v) => {
    if (!v) return
    view.value = null
    prefsView.value = null
    prefsOpen.value = []
    routesOpen.value = []
    keyMode.value = 'account'
    vendors.value = []
    groups.value = []
    snapshot.value = ''
    addModel.value = undefined
    for (const k of Object.keys(quotes)) delete quotes[k]
    for (const k of Object.keys(picking)) delete picking[k]
    load()
  },
  { immediate: true },
)

async function ensureQuotes(model: string) {
  if (quotes[model] && !quotes[model].error) return
  quotes[model] = { loading: true, error: '', rows: [] }
  try {
    const q = await getQuotes(model, undefined, { silent: true })
    quotes[model].rows = (q.items ?? []).filter((r) => !r.mine)
  } catch (e) {
    quotes[model].error = errMsg(e, '候选挂牌加载失败')
  } finally {
    quotes[model].loading = false
  }
}

/* ---------------- 模型 ---------------- */

const modelChoices = computed(() => {
  const scope = props.apiKey?.model_scope
  const used = new Set(groups.value.map((g) => g.model_code))
  return props.modelOptions.filter((o) => (!scope || scope.includes(o.value)) && !used.has(o.value))
})

function onAddModel(v: unknown) {
  const m = typeof v === 'string' ? v : ''
  if (!m) return
  if (groups.value.length >= ROUTE_MODELS_MAX) {
    Message.warning(`每个 Key 最多为 ${ROUTE_MODELS_MAX} 个模型配置自定义路由`)
  } else if (!groups.value.some((g) => g.model_code === m)) {
    groups.value.push({ model_code: m, fallback: 'smart', targets: [], fallback_models: [] })
    ensureQuotes(m)
  }
  addModel.value = undefined
}

function removeModel(i: number) {
  groups.value.splice(i, 1)
}

/** 备用模型候选：Key 可用范围内、不是本模型（类型是否相同由后端校验） */
function fallbackChoices(g: EditGroup) {
  const scope = props.apiKey?.model_scope
  return props.modelOptions.filter((o) => o.value !== g.model_code && (!scope || scope.includes(o.value)))
}
function onFallbackModels(g: EditGroup, v: unknown) {
  const list = (Array.isArray(v) ? v : []).filter((x): x is string => typeof x === 'string')
  const err = checkFallbackModels(g.model_code, list)
  if (err) {
    Message.warning(err)
    return
  }
  g.fallback_models = list
}

/* ---------------- 挂牌 ---------------- */

function quoteGrade(r: QuoteRow): RouteTargetView['seller_grade'] {
  // 报价表的等级字段由可信报告 / 卖家等级一侧提供（字符串或 {grade}），没有时为 null
  const g = (r as unknown as { seller_grade?: unknown }).seller_grade
  if (typeof g === 'string') return g as RouteTargetView['seller_grade']
  if (g && typeof g === 'object' && 'grade' in g) return (g as { grade: RouteTargetView['seller_grade'] }).grade
  return null
}

function candidates(g: EditGroup) {
  const st = quotes[g.model_code]
  if (!st) return []
  const used = new Set(g.targets.map((t) => t.listing_id))
  return st.rows
    .filter((r) => !used.has(r.listing_id))
    .map((r) => ({
      value: r.listing_id,
      label: [
        r.short_code,
        r.self_operated ? 'SpeedToken 自营' : r.source_tag === 'official' ? '官方直连' : '中转',
        gradeText(quoteGrade(r)),
        `¥${microToUnitPrice(r.price_in_micros_per_m)} / ¥${microToUnitPrice(r.price_out_micros_per_m)}`,
        r.overhead_bearer === 'buyer' ? '附加量计入' : '',
      ]
        .filter(Boolean)
        .join(' · '),
    }))
}

/** 新加挂牌的可用性预判：与生效中的偏好冲突的标出来（保存后以后端返回为准） */
function predictReason(r: QuoteRow): RouteTargetView['reason'] {
  if (view.value?.official_only && r.source_tag !== 'official') return 'official_only'
  if (view.value?.self_only && !r.self_operated) return 'self_only'
  return undefined
}

function onPick(g: EditGroup, v: unknown) {
  const id = typeof v === 'string' ? v : ''
  picking[g.model_code] = undefined
  const r = quotes[g.model_code]?.rows.find((x) => x.listing_id === id)
  if (!r) return
  if (g.targets.length >= ROUTE_TARGETS_MAX) {
    Message.warning(`每个模型最多 ${ROUTE_TARGETS_MAX} 个挂牌`)
    return
  }
  const reason = predictReason(r)
  const maxP = g.targets.reduce((m, t) => Math.max(m, t.priority), 0)
  g.targets.push({
    listing_id: r.listing_id,
    short_code: r.short_code,
    priority: g.targets.length === 0 ? 1 : Math.min(PRIORITY_MAX, maxP || 1),
    weight: 100,
    status: 'listed',
    source_tag: r.source_tag,
    self_operated: r.self_operated,
    overhead_buyer: r.overhead_bearer === 'buyer',
    seller_grade: quoteGrade(r),
    price_in_micros: r.price_in_micros_per_m,
    price_out_micros: r.price_out_micros_per_m,
    usable: !reason,
    reason,
    fresh: true,
  })
}

function removeTarget(g: EditGroup, i: number) {
  g.targets.splice(i, 1)
}

function sourceText(t: RouteTargetView) {
  if (t.self_operated) return 'SpeedToken 自营'
  return t.source_tag === 'official' ? '官方直连' : '中转'
}

function sharesOf(g: EditGroup) {
  return routeShares(g.targets)
}
function usableCount(g: EditGroup) {
  return g.targets.filter((t) => t.usable).length
}
function groupWarn(g: EditGroup) {
  return g.targets.length ? groupWarning(usableCount(g), g.fallback) : ''
}
/** 排序后的显示顺序（按优先级、再按权重从大到小），不改变编辑数组本身 */
function ordered(g: EditGroup) {
  const sh = sharesOf(g)
  return g.targets.map((t, i) => ({ t, i, s: sh[i] })).sort((a, b) => a.t.priority - b.t.priority || b.t.weight - a.t.weight)
}

/* ---------------- 保存 / 清空 ---------------- */

function validate(): string {
  for (const g of groups.value) {
    if (g.targets.length === 0 && g.fallback_models.length === 0) return `模型 ${g.model_code} 未选择挂牌或备用模型，请添加或删除该模型`
    const fbErr = checkFallbackModels(g.model_code, g.fallback_models)
    if (fbErr) return `${g.model_code}：${fbErr}`
    for (const t of g.targets) {
      if (!Number.isInteger(t.priority) || t.priority < PRIORITY_MIN || t.priority > PRIORITY_MAX) return `${g.model_code} 的 ${t.short_code}：优先级要在 ${PRIORITY_MIN}–${PRIORITY_MAX}`
      if (!Number.isInteger(t.weight) || t.weight < WEIGHT_MIN || t.weight > WEIGHT_MAX) return `${g.model_code} 的 ${t.short_code}：权重要在 ${WEIGHT_MIN}–${WEIGHT_MAX}`
    }
  }
  return ''
}

async function doSave(clear = false): Promise<boolean> {
  const k = props.apiKey
  if (!k) return false
  if (!clear) {
    const err = validate()
    if (err) {
      Message.warning(err)
      return false
    }
  }
  saving.value = true
  try {
    const body = clear
      ? []
      : groups.value.map((g) => ({
          model_code: g.model_code,
          fallback: g.fallback,
          targets: g.targets.map((t) => ({ listing: t.listing_id, priority: t.priority, weight: t.weight })),
          fallback_models: g.fallback_models,
        }))
    const v = await putKeyRoutes(k.id, body, { silent: true })
    applyView(v)
    Message.success(clear ? '已清空，全部模型改用智能路由' : '已保存，1 分钟内生效')
    emit('saved', k.id, (v.routes ?? []).map((r) => r.model_code))
    return true
  } catch (e) {
    if (isApiError(e) && e.code === 'self_listing_not_allowed') Message.error('不能选自己的挂牌（含资产是你自己的平台采购挂牌），请移除后再保存')
    else {
      const m = errMsg(e, '保存失败，请重试')
      if (m) Message.error(m)
    }
    return false
  } finally {
    saving.value = false
  }
}

function confirmClear() {
  Modal.warning({
    title: '清空自定义路由？',
    content: '该 Key 的全部模型将改用智能路由。',
    hideCancel: false,
    okText: '清空',
    cancelText: '取消',
    onBeforeOk: () => doSave(true),
  })
}

function close() {
  if (saving.value) return
  if (!dirty.value) {
    emit('update:visible', false)
    return
  }
  Modal.warning({
    title: '放弃未保存的修改？',
    content: '关闭后本次的修改不会保存。',
    hideCancel: false,
    okText: '放弃',
    cancelText: '继续编辑',
    onOk: () => emit('update:visible', false),
  })
}

const hasSaved = computed(() => (view.value?.routes?.length ?? 0) > 0)
</script>

<template>
  <a-drawer :visible="visible" :width="720" :title="title" :mask-closable="false" unmount-on-close @cancel="close">
    <a-alert v-if="loadError" type="error">
      {{ loadError }}
      <template #action><a-button size="mini" @click="load">重试</a-button></template>
    </a-alert>
    <a-skeleton v-else-if="loading && !view" animation><a-skeleton-line :rows="6" /></a-skeleton>
    <template v-else-if="view">
      <a-alert v-if="prefsError" type="error" class="kr__mb">{{ prefsError }}</a-alert>
      <template v-else-if="prefsView">
        <a-radio-group :model-value="keyMode" type="button" class="kr__mode" @change="onKeyMode">
          <a-radio value="account">使用账户路由配置</a-radio>
          <a-radio value="own">单独设置</a-radio>
        </a-radio-group>

        <div v-if="keyMode === 'account'" class="kr__acct">
          该 Key 使用账户路由配置：{{ accountText }}。<router-link to="/buy/routing">前往路由配置</router-link>
        </div>
        <template v-else>
          <p class="kr__hint">选择路由方式或设置折扣上限后即对该 Key 生效，未单独设置的项继承账户设置。</p>
          <RouteModeCards :current="keyCurrentMode" :saving="savingMode" @select="selectKeyMode" />
          <p v-if="keyAdvSortText" class="kr__hint kr__hint--warn">
            当前使用高级设置中的排序「{{ keyAdvSortText }}」；选择上方任一路由方式将替换该排序。
          </p>
          <div class="kr__caps">
            <DiscountCapCard
              ref="capCard"
              :vendors="vendors"
              :caps="prefsView.effective.vendor_caps"
              :saving="savingCaps"
              :note="capsNote"
              @save="saveKeyCaps"
            />
          </div>
          <div class="kr__prefs">
            <a-collapse v-model:active-key="prefsOpen" :bordered="false">
              <a-collapse-item key="prefs">
                <template #header>
                  <span class="kr__rules-t">高级设置</span>
                  <span class="kr__sub">（未单独设置的项继承账户设置）当前生效：{{ effectiveSummary }}</span>
                </template>
                <RoutePrefsForm v-model="prefsDraft" mode="key" :inherited="prefsView.account" :model-options="modelOptions" />
                <div class="kr__prefs-foot">
                  <a-button size="small" type="primary" :loading="savingPrefs" :disabled="!prefsDirty" @click="savePrefs">保存高级设置</a-button>
                </div>
              </a-collapse-item>
            </a-collapse>
          </div>
        </template>
      </template>

      <div class="kr__routes">
        <a-collapse v-model:active-key="routesOpen" :bordered="false">
          <a-collapse-item key="routes">
            <template #header>
              <span class="kr__rules-t">自定义路由</span>
              <span class="kr__sub">按模型指定挂牌的优先级、权重与备用模型</span>
            </template>
            <template #extra>
              <span v-if="hasSaved" class="kr__sub">已配置 {{ view.routes?.length }} 个模型</span>
            </template>
            <div class="kr__tip">
              未配置的模型使用智能路由。已配置的模型按优先级和权重分配请求，失败时按优先级依次切换。
            </div>

            <div v-if="view.official_only || view.self_only" class="kr__pref">
              当前生效的路由配置：
              <a-tag v-if="view.official_only" size="small" class="st-tag st-tag--blue">只用官方直连</a-tag>
              <a-tag v-if="view.self_only" size="small" class="st-tag st-tag--blue">只用自营</a-tag>
              冲突的挂牌可保存，调用时跳过。
            </div>

            <div v-for="(g, gi) in groups" :key="g.model_code" class="kr__group" :class="{ 'kr__group--warn': !!groupWarn(g) }">
              <div class="kr__head">
                <span class="kr__model st-num">{{ g.model_code }}</span>
                <div class="kr__fb">
                  <span class="kr__fb-k">失败处理：</span>
                  <a-radio-group v-model="g.fallback" size="small">
                    <a-radio value="smart">改用智能路由</a-radio>
                    <a-radio value="none">返回错误</a-radio>
                  </a-radio-group>
                  <a-tooltip content="删除该模型的自定义路由">
                    <a-button type="text" size="mini" status="danger" @click="removeModel(gi)"><template #icon><IconDelete /></template></a-button>
                  </a-tooltip>
                </div>
              </div>
              <div class="kr__fb-desc">
                <template v-if="g.fallback === 'smart'">所选挂牌均不可用时，改用智能路由</template>
                <template v-else>所选挂牌均不可用时，返回错误</template>
              </div>
              <div v-if="groupWarn(g)" class="kr__warn">{{ groupWarn(g) }}</div>
              <div class="kr__fbm">
                <span class="kr__fb-k">备用模型：</span>
                <a-select
                  :model-value="g.fallback_models"
                  :options="fallbackChoices(g)"
                  multiple
                  :limit="FALLBACK_MODELS_MAX"
                  allow-search
                  allow-clear
                  size="small"
                  class="kr__pick"
                  placeholder="可选，最多 2 个，按顺序启用"
                  @change="(v: unknown) => onFallbackModels(g, v)"
                />
              </div>
              <div v-if="g.fallback_models.length" class="kr__fb-desc">
                <span class="st-num">{{ fallbackChainText(g.model_code, g.fallback_models) }}</span>：所选挂牌均不可用时，按顺序改用备用模型，并按实际使用的模型计费。<template v-if="!g.targets.length">未选择挂牌时，本模型使用智能路由。</template>
              </div>

              <table v-if="g.targets.length" class="kr__table">
                <thead>
                  <tr>
                    <th style="width: 76px">优先级</th>
                    <th>挂牌（短码 · 来源 · 卖家等级）</th>
                    <th style="width: 120px">单价（入 / 出）</th>
                    <th style="width: 76px">权重</th>
                    <th style="width: 92px">预计分流</th>
                    <th style="width: 120px">状态</th>
                    <th style="width: 32px"></th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="row in ordered(g)" :key="row.t.listing_id" :class="{ 'kr__row--off': !row.t.usable }">
                    <td>
                      <a-input-number v-model="row.t.priority" size="mini" :min="PRIORITY_MIN" :max="PRIORITY_MAX" :precision="0" hide-button class="kr__num" />
                    </td>
                    <td>
                      <span class="st-num">{{ row.t.short_code }}</span>
                      <span class="kr__sub"> · {{ sourceText(row.t) }}</span>
                      <a-tooltip v-if="row.t.seller_grade === 'watch'" content="观察：智能路由将降低其权重，不影响此处设置的权重">
                        <span class="kr__sub kr__sub--warn"> · 观察</span>
                      </a-tooltip>
                      <span v-else-if="gradeText(row.t.seller_grade)" class="kr__sub"> · {{ gradeText(row.t.seller_grade) }}</span>
                      <a-tooltip v-if="row.t.overhead_buyer" content="这个挂牌每次请求固定附加的提示词计入你的费用；自定义路由视同你明确指定，不受「允许附加提示词的挂牌」开关限制">
                        <a-tag size="small" class="st-tag st-tag--orange kr__tag">附加量计入</a-tag>
                      </a-tooltip>
                    </td>
                    <td class="st-num kr__price">
                      <template v-if="row.t.price_in_micros != null">¥{{ microToUnitPrice(row.t.price_in_micros) }} / ¥{{ microToUnitPrice(row.t.price_out_micros) }}</template>
                      <template v-else>—</template>
                    </td>
                    <td>
                      <a-input-number v-model="row.t.weight" size="mini" :min="WEIGHT_MIN" :max="WEIGHT_MAX" :precision="0" hide-button class="kr__num" />
                    </td>
                    <td class="st-num">
                      <span v-if="row.s.role === 'primary'">{{ shareText(row.s.share) }}</span>
                      <a-tooltip v-else-if="row.s.role === 'backup'" content="前面优先级的挂牌都失败或不可用时才轮到">
                        <span class="kr__sub">备用 · 第 {{ row.s.level }} 级</span>
                      </a-tooltip>
                      <span v-else class="kr__sub">—</span>
                    </td>
                    <td>
                      <span v-if="row.t.usable" class="kr__ok">可用</span>
                      <span v-else class="kr__off">{{ reasonText(row.t.reason) }}</span>
                      <a-tooltip v-if="row.t.fresh" content="新加的挂牌，保存后显示平台核对的状态">
                        <span class="kr__sub">（待保存）</span>
                      </a-tooltip>
                    </td>
                    <td>
                      <a-button type="text" size="mini" @click="removeTarget(g, row.i)"><template #icon><IconDelete /></template></a-button>
                    </td>
                  </tr>
                </tbody>
              </table>

              <div class="kr__add">
                <a-select
                  v-if="g.targets.length < ROUTE_TARGETS_MAX"
                  :model-value="picking[g.model_code]"
                  :options="candidates(g)"
                  :loading="quotes[g.model_code]?.loading"
                  allow-search
                  size="small"
                  class="kr__pick"
                  placeholder="添加挂牌"
                  @popup-visible-change="(v: boolean) => v && ensureQuotes(g.model_code)"
                  @change="(v: unknown) => onPick(g, v)"
                >
                  <template #empty>
                    <div class="kr__empty">{{ quotes[g.model_code]?.error || '这个模型没有可选的挂牌' }}</div>
                  </template>
                </a-select>
                <span v-else class="kr__sub">已达 {{ ROUTE_TARGETS_MAX }} 个挂牌上限</span>
              </div>
            </div>

            <div class="kr__addmodel">
              <a-select
                v-if="groups.length < ROUTE_MODELS_MAX"
                v-model="addModel"
                :options="modelChoices"
                allow-search
                class="kr__pick"
                placeholder="+ 添加模型"
                @change="onAddModel"
              >
                <template #prefix><IconPlus /></template>
              </a-select>
              <span v-else class="kr__sub">已达 {{ ROUTE_MODELS_MAX }} 个模型上限</span>
              <span v-if="apiKey?.model_scope" class="kr__sub">只能选这个 Key「可用模型」里的模型</span>
            </div>
          </a-collapse-item>
        </a-collapse>
      </div>

      <div class="kr__rules">
        自定义路由同样受路由配置约束（只用官方直连、只用自营、排除卖家、单价与折扣上限等），冲突的挂牌在调用时跳过。详见<router-link to="/docs/routing">《路由规则说明》</router-link>
      </div>
    </template>

    <template #footer>
      <div class="kr__foot">
        <a-button v-if="hasSaved" status="danger" :disabled="saving || loading" @click="confirmClear">清空</a-button>
        <span class="kr__foot-sp" />
        <a-button :disabled="saving" @click="close">关闭</a-button>
        <a-button type="primary" :loading="saving" :disabled="!view || !routesDirty" @click="doSave()">保存自定义路由</a-button>
      </div>
    </template>
  </a-drawer>
</template>

<style scoped>
.kr__tip { background: var(--st-info-light); border-radius: 4px; padding: 8px 12px; font-size: 13px; color: var(--st-text-2); line-height: 20px; margin-bottom: 12px; }
.kr__pref { font-size: 12px; color: var(--st-text-3); margin-bottom: 12px; display: flex; align-items: center; flex-wrap: wrap; gap: 6px; }
.kr__group { border: 1px solid var(--st-table-line); border-radius: 6px; padding: 12px 14px; margin-bottom: 12px; }
.kr__group--warn { border-color: var(--st-warning); background: var(--st-warning-light); }
.kr__head { display: flex; align-items: center; justify-content: space-between; gap: 12px; flex-wrap: wrap; }
.kr__model { font-weight: 600; color: var(--st-text-1); }
.kr__fb { display: flex; align-items: center; gap: 4px; font-size: 13px; }
.kr__fb-k { color: var(--st-text-3); }
.kr__fb-desc { font-size: 12px; color: var(--st-text-3); margin-top: 4px; line-height: 18px; }
.kr__warn { font-size: 12px; color: var(--st-warning); margin-top: 6px; font-weight: 500; }
.kr__table { width: 100%; border-collapse: collapse; margin-top: 10px; font-size: 13px; }
.kr__table th { text-align: left; font-weight: 500; color: var(--st-text-3); font-size: 12px; padding: 6px 4px; border-bottom: 1px solid var(--st-table-line); }
.kr__table td { padding: 6px 4px; border-bottom: 1px solid var(--st-table-line); vertical-align: middle; }
.kr__row--off td { color: var(--st-text-4); }
.kr__num { width: 60px; }
.kr__sub { color: var(--st-text-3); font-size: 12px; }
.kr__sub--warn { color: var(--st-warning); }
.kr__tag { margin-left: 4px; }
.kr__price { font-size: 12px; }
.kr__ok { color: var(--st-success); }
.kr__off { color: var(--st-text-3); }
.kr__add { margin-top: 10px; }
.kr__pick { width: 100%; max-width: 460px; }
.kr__empty { padding: 8px 12px; font-size: 12px; color: var(--st-text-3); }
.kr__addmodel { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; margin: 4px 0 16px; }
.kr__rules { font-size: 12px; color: var(--st-text-3); line-height: 20px; border-top: 1px dashed var(--st-table-line); padding-top: 12px; }
.kr__rules-t { font-weight: 600; color: var(--st-text-2); margin-bottom: 4px; }
.kr__foot { display: flex; align-items: center; gap: 8px; }
.kr__fbm { display: flex; align-items: center; gap: 4px; margin-top: 8px; font-size: 13px; }
.kr__prefs { border-top: 1px dashed var(--st-table-line); margin-bottom: 12px; }
.kr__prefs :deep(.arco-collapse-item-content) { background: transparent; padding-left: 0; padding-right: 0; }
.kr__prefs-foot { display: flex; justify-content: flex-end; gap: 8px; margin-top: 8px; }
.kr__foot-sp { flex: 1; }
.kr__mb { margin-bottom: 12px; }
.kr__mode { margin-bottom: 12px; }
.kr__acct { font-size: 13px; color: var(--st-text-2); line-height: 22px; background: var(--st-info-light); border-radius: 4px; padding: 8px 12px; margin-bottom: 12px; }
.kr__hint { font-size: 12px; color: var(--st-text-3); margin: 0 0 10px; line-height: 20px; }
.kr__hint--warn { color: var(--st-warning); margin-top: 8px; }
.kr__caps { margin-top: 12px; }
.kr__routes { border-top: 1px dashed var(--st-table-line); margin-bottom: 12px; }
.kr__routes :deep(.arco-collapse-item-content) { background: transparent; padding-left: 0; padding-right: 0; }
code { font-family: var(--st-mono); font-size: 12px; background: var(--st-info-light); padding: 1px 4px; border-radius: 3px; }
</style>
