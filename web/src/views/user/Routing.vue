<script setup lang="ts">
/**
 * 路由偏好：账号级「只用官方直连挂牌」「只用自营挂牌」「允许附加提示词的挂牌」三个开关 + 智能路由 / 指定挂牌说明 + 请求示例。
 * 开头一句「默认智能路由，什么都不用设」；「只用官方直连挂牌」留在最上面（与中转隐私披露配套）；
 * 指定挂牌、自定义路由说明、只用自营、附加提示词、开发者用法收进「高级」折叠。只用自营或允许附加提示词已打开（非默认）、或地址带 ?adv=1（错误改法链接）时自动展开。
 * 接口：GET/PUT /api/console/buy/routing（部分更新：route_source any / official_only；self_only；allow_overhead）。
 * 「路由偏好」卡片（卖家名单、单价上限、排序、只用不留存 / 不训练；账号级，Key 级在「自定义路由」抽屉里逐项覆盖），草稿编辑、点保存才提交。
 * 改版：页面名「路由配置」；上面三张路由方式卡片（智能均衡 / 低价优先 / 稳定优先，点选即保存）
 * 与「折扣上限」卡片（按厂商「最高 N 折」，编辑后保存）；其余全部收进默认收起的「高级设置」（只用官方直连、卖家名单、单价上限、
 * 按指标排序、数据政策、自营、附加提示词、指定挂牌说明），收起时标题右侧一行摘要列出非默认项。
 * 排序是 ttft / throughput（高级设置中的排序）时三张卡片都不高亮，卡片下方一句说明。
 */
import { BODY_RETENTION_NOTE } from '@/utils/legal'
import { NO_OFFICIAL_TEXT } from '@/utils/official'
import { computed, h, onMounted, ref } from 'vue'
import { useRoute } from 'vue-router'
import { Message, Modal } from '@arco-design/web-vue'
import PageHeader from '@/components/PageHeader.vue'
import { getRouting, putRouting, type RoutePrefsView, type RoutingView } from '@/api/console/routing'
import { errMsg, loadModelOptions, type ModelOption } from './Usage/util'
import { advancedSummary, emptyPrefs, hasOwnRoute, prefsPatch, routeMode, shouldOpenAdvanced, sortLabel, type RouteMode } from '@/utils/routePrefs'
import { listKeys } from '@/api/console/keys'
import type { VendorCaps } from '@/api/console/routing'
import RoutePrefsForm from './Routing/RoutePrefsForm.vue'
import RouteModeCards from './Routing/RouteModeCards.vue'
import DiscountCapCard from './Routing/DiscountCapCard.vue'

const route = useRoute()
const view = ref<RoutingView | null>(null)
/** 「高级」折叠的展开项：加载后按 shouldOpenAdvanced 决定，之后由用户开合 */
const advOpen = ref<string[]>([])
const loading = ref(true)
const loadError = ref('')
const saving = ref(false)

const on = computed(() => view.value?.route_source === 'official_only')
const allowOverhead = computed(() => !!view.value?.allow_overhead)
const savingOverhead = ref(false)
const selfOnly = computed(() => !!view.value?.self_only)
const savingSelf = ref(false)
const advSummary = computed(() => advancedSummary(view.value ? { ...view.value, prefs: prefsBase.value } : null))

/* 路由偏好：草稿与已保存的基线，保存时只提交改了的项 */
const clonePrefs = (p: RoutePrefsView | null | undefined): RoutePrefsView => JSON.parse(JSON.stringify(p ?? emptyPrefs()))
const prefsBase = ref<RoutePrefsView>(emptyPrefs())
const prefsDraft = ref<RoutePrefsView>(emptyPrefs())
const prefsDirty = computed(() => prefsPatch(prefsBase.value, prefsDraft.value) !== null)
const savingPrefs = ref(false)
const modelOptions = ref<ModelOption[]>([])
function syncPrefs(v: RoutingView | null) {
  prefsBase.value = clonePrefs(v?.prefs)
  prefsDraft.value = clonePrefs(v?.prefs)
}
/** 卡片即时保存后只同步这几项的基线与草稿，不冲掉高级设置里未保存的修改 */
function syncKeys(v: RoutingView, keys: (keyof RoutePrefsView)[]) {
  const p = clonePrefs(v.prefs)
  for (const k of keys) {
    ;(prefsBase.value as unknown as Record<string, unknown>)[k] = p[k] ?? null
    ;(prefsDraft.value as unknown as Record<string, unknown>)[k] = JSON.parse(JSON.stringify(p[k] ?? null))
  }
}

/* 路由方式卡片与折扣上限 */
const mode = computed(() => routeMode(prefsBase.value.sort))
const advSortText = computed(() => (mode.value === null ? sortLabel(prefsBase.value.sort) : ''))
const savingMode = ref<RouteMode | null>(null)
async function selectMode(m: RouteMode) {
  savingMode.value = m
  try {
    const v = await putRouting({ sort: m }, { silent: true })
    view.value = v
    syncKeys(v, ['sort'])
    Message.success(`已切换为「${sortLabel(m)}」，1 分钟内生效`)
  } catch (e) {
    const msg = errMsg(e, '保存失败，请重试')
    if (msg) Message.error(msg)
  } finally {
    savingMode.value = null
  }
}
const capCard = ref<InstanceType<typeof DiscountCapCard> | null>(null)
const savingCaps = ref(false)
async function saveCaps(caps: VendorCaps) {
  savingCaps.value = true
  try {
    const v = await putRouting({ vendor_caps: Object.keys(caps).length ? caps : null }, { silent: true })
    view.value = v
    syncKeys(v, ['vendor_caps'])
    capCard.value?.done()
    Message.success('折扣上限已保存，1 分钟内生效')
  } catch (e) {
    const msg = errMsg(e, '保存失败，请重试')
    if (msg) Message.error(msg)
  } finally {
    savingCaps.value = false
  }
}

async function savePrefs() {
  const patch = prefsPatch(prefsBase.value, prefsDraft.value)
  if (!patch) return
  savingPrefs.value = true
  try {
    const v = await putRouting(patch, { silent: true })
    view.value = v
    syncPrefs(v)
    Message.success('高级设置已保存，1 分钟内生效')
  } catch (e) {
    const m = errMsg(e, '保存失败，请重试')
    if (m) Message.error(m)
  } finally {
    savingPrefs.value = false
  }
}

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    view.value = await getRouting({ silent: true })
    syncPrefs(view.value)
    if (shouldOpenAdvanced(view.value, route.query.adv)) advOpen.value = ['adv']
  } catch (e) {
    loadError.value = errMsg(e, '加载失败，请重试')
  } finally {
    loading.value = false
  }
}

/**
 * 设了单独路由的 Key 数（Key 级设置逐项覆盖本页；取数失败不显示）。
 * 按页取全量再数（每页最多 100，按 total 翻页，最多 50 页兜底），不只数第一页。
 */
const ownRouteKeys = ref<number | null>(null)
async function loadOwnRouteKeys() {
  try {
    let n = 0
    for (let page = 1, seen = 0; page <= 50; page++) {
      const r = await listKeys({ page, page_size: 100 }, { silent: true })
      n += r.items.filter((k) => k.created_via !== 'playground' && hasOwnRoute(k)).length
      seen += r.items.length
      if (!r.items.length || seen >= r.total) break
    }
    ownRouteKeys.value = n
  } catch {
    ownRouteKeys.value = null
  }
}

onMounted(() => {
  load()
  void loadOwnRouteKeys()
  loadModelOptions().then((o) => (modelOptions.value = o)).catch(() => {})
})

async function save(next: boolean): Promise<boolean> {
  saving.value = true
  try {
    view.value = await putRouting({ route_source: next ? 'official_only' : 'any' }, { silent: true })
    Message.success(next ? '已开启「只用官方直连挂牌」，1 分钟内生效' : '已关闭「只用官方直连挂牌」，1 分钟内生效')
    return true
  } catch (e) {
    const m = errMsg(e, '保存失败，请重试')
    if (m) Message.error(m)
    return false
  } finally {
    saving.value = false
  }
}

async function saveOverhead(next: boolean): Promise<boolean> {
  savingOverhead.value = true
  try {
    view.value = await putRouting({ allow_overhead: next }, { silent: true })
    Message.success(next ? '已允许附加提示词的挂牌，1 分钟内生效' : '已关闭「允许附加提示词的挂牌」，1 分钟内生效')
    return true
  } catch (e) {
    const m = errMsg(e, '保存失败，请重试')
    if (m) Message.error(m)
    return false
  } finally {
    savingOverhead.value = false
  }
}

async function saveSelf(next: boolean): Promise<boolean> {
  savingSelf.value = true
  try {
    view.value = await putRouting({ self_only: next }, { silent: true })
    Message.success(next ? '已开启「只用自营挂牌」，1 分钟内生效' : '已关闭「只用自营挂牌」，1 分钟内生效')
    return true
  } catch (e) {
    const m = errMsg(e, '保存失败，请重试')
    if (m) Message.error(m)
    return false
  } finally {
    savingSelf.value = false
  }
}

/** 打开「只用自营挂牌」：二次确认，列出当前没有自营挂牌的模型（这些模型会 503） */
function beforeSelfChange(next: string | number | boolean): Promise<boolean> {
  if (!next) return saveSelf(false)
  const missing = view.value?.models_without_self ?? []
  return new Promise((resolve) => {
    Modal.warning({
      title: '开启「只用自营挂牌」？',
      hideCancel: false,
      okText: '开启',
      cancelText: '取消',
      width: 520,
      content: () =>
        h('div', { style: 'font-size:13px;line-height:22px' }, [
          h('p', { style: 'margin:0 0 8px' }, '开启后账户下所有 Key 仅使用自营挂牌，指定第三方挂牌的请求将被拒绝。'),
          missing.length ? h('p', { style: 'margin:0 0 4px' }, `以下 ${missing.length} 个模型暂无自营挂牌，开启后将无法调用：`) : null,
          missing.length
            ? h(
                'div',
                { style: 'display:flex;flex-wrap:wrap;gap:6px' },
                missing.map((m) => h('span', { class: 'st-tag st-tag--gray arco-tag arco-tag-size-small', style: 'font-family:var(--st-mono)' }, m.model_code)),
              )
            : null,
        ]),
      onOk: () => saveSelf(true).then(resolve),
      onCancel: () => resolve(false),
    })
  })
}

/** 打开「允许附加提示词的挂牌」：二次确认（会多付每次固定的附加输入） */
function beforeOverheadChange(next: string | number | boolean): Promise<boolean> {
  if (!next) return saveOverhead(false)
  return new Promise((resolve) => {
    Modal.warning({
      title: '允许附加提示词的挂牌？',
      hideCancel: false,
      okText: '允许',
      cancelText: '取消',
      width: 520,
      content: () =>
        h('div', { style: 'font-size:13px;line-height:22px' }, [
          h('p', { style: 'margin:0' }, '允许后，附加提示词产生的 Token 将计入费用（报价表公示每次附加量与费用）。'),
        ]),
      onOk: () => saveOverhead(true).then(resolve),
      onCancel: () => resolve(false),
    })
  })
}

function beforeChange(next: string | number | boolean): Promise<boolean> {
  if (!next) return save(false)
  const missing = view.value?.models_without_official ?? []
  return new Promise((resolve) => {
    Modal.warning({
      title: '开启「只用官方直连挂牌」？',
      hideCancel: false,
      okText: '开启',
      cancelText: '取消',
      width: 520,
      content: () =>
        h('div', { style: 'font-size:13px;line-height:22px' }, [
          h('p', { style: 'margin:0 0 8px' }, '开启后对账户下所有 Key 生效，官方直连挂牌通常价格较高、数量较少。'),
          missing.length
            ? h('p', { style: 'margin:0 0 4px' }, `以下 ${missing.length} 个模型暂无官方直连挂牌，开启后将无法调用：`)
            : null,
          missing.length
            ? h(
                'div',
                { style: 'display:flex;flex-wrap:wrap;gap:6px' },
                missing.map((m) => h('span', { class: 'st-tag st-tag--gray arco-tag arco-tag-size-small', style: 'font-family:var(--st-mono)' }, m.model_code)),
              )
            : null,
        ]),
      onOk: () => save(true).then(resolve),
      onCancel: () => resolve(false),
    })
  })
}
</script>

<template>
  <div class="st-page">
    <PageHeader description="选择调用时优先使用哪类挂牌，对账户下所有 API Key 生效。" />

    <!-- Key 上的单独路由会逐项覆盖本页，顶部说清有几把 -->
    <a-alert v-if="ownRouteKeys" type="info" class="rt-own-keys">
      当前有 {{ ownRouteKeys }} 个 Key 设了单独路由，这些 Key 以各自的设置为准（逐项覆盖本页）。
      <template #action><router-link to="/buy/keys"><a-button size="mini">查看 API Key</a-button></router-link></template>
    </a-alert>

    <a-alert v-if="view?.gift_only" type="warning">
      充值余额不足，当前仅可调用自营挂牌。
      <template #action><router-link to="/wallet?action=recharge"><a-button size="mini" type="primary">充值</a-button></router-link></template>
    </a-alert>

    <div class="st-card">
      <a-alert v-if="loadError" type="error">
        {{ loadError }}
        <template #action><a-button size="mini" @click="load">重试</a-button></template>
      </a-alert>
      <a-skeleton v-else-if="loading" animation><a-skeleton-line :rows="4" /></a-skeleton>
      <template v-else-if="view">
        <div class="st-section-title">路由方式</div>
        <RouteModeCards :current="mode" :saving="savingMode" @select="selectMode" />
        <p v-if="advSortText" class="rt__p rt__mode-note">
          当前使用高级设置中的排序「{{ advSortText }}」；选择上方任一路由方式将替换该排序。
        </p>
        <div class="rt__caps">
          <DiscountCapCard ref="capCard" :vendors="view.vendors" :caps="prefsBase.vendor_caps" :saving="savingCaps" @save="saveCaps" />
        </div>
        <p class="rt__p rt__muted rt__foot">
          调用失败时自动切换到其他挂牌，不会选择本人挂牌。<router-link to="/docs/routing">《路由规则说明》</router-link>
        </p>
      </template>
    </div>

    <div v-if="view && !loading && !loadError" class="st-card rt__adv">
      <a-collapse v-model:active-key="advOpen" :bordered="false">
        <a-collapse-item key="adv">
          <template #header>
            <span class="rt__adv-title">高级设置</span>
            <span class="rt__adv-sub">只用官方直连、卖家名单、单价上限、数据政策、自营、附加提示词</span>
          </template>
          <template #extra>
            <span v-if="advSummary" class="rt__adv-on">{{ advSummary }}</span>
          </template>

          <div class="rt__sec rt__sec--first">
            <div class="rt__switch">
              <a-switch :model-value="on" :loading="saving" :disabled="!on && view.models_with_official === 0" :before-change="beforeChange" />
              <span class="rt__switch-label">只用官方直连挂牌</span>
              <a-tag v-if="on" size="small" class="st-tag st-tag--blue">已开启</a-tag>
              <span v-if="view.models_with_official === 0" class="rt__muted">{{ NO_OFFICIAL_TEXT }}</span>
            </div>
            <p class="rt__p">开启后仅使用直连模型厂商官方接口的挂牌，对账户下所有 Key 生效。</p>
            <!-- 单把 Key 的同名设置不在这里，报错也会按来源指过去 -->
            <p class="rt__p rt__muted">单个 API Key 的「来源偏好」在<router-link to="/buy/keys">API Key</router-link>页编辑该 Key 时设置；此处与 Key 的设置任一开启即生效。</p>
            <p class="rt__p rt__muted">请求与生成内容均经过平台内容安全检查；{{ BODY_RETENTION_NOTE }}</p>
            <p class="rt__p">
              当前有官方直连挂牌的模型：<b class="st-num">{{ view.models_with_official }} / {{ view.models_total }}</b>
              <a-popover v-if="view.models_without_official.length" position="bottom">
                <a-link class="rt__link">查看</a-link>
                <template #content>
                  <div class="rt__pop-title">暂无官方直连挂牌的模型（开启后无法调用）</div>
                  <div v-for="m in view.models_without_official" :key="m.model_code" class="rt__pop-item">
                    <span class="st-num">{{ m.model_code }}</span>
                    <span v-if="m.display_name && m.display_name !== m.model_code" class="rt__muted">{{ m.display_name }}</span>
                  </div>
                </template>
              </a-popover>
            </p>
          </div>

          <div class="rt__sec">
            <RoutePrefsForm v-model="prefsDraft" mode="account" :model-options="modelOptions" />
            <div class="rt__prefs-foot">
              <a-button :disabled="!prefsDirty || savingPrefs" @click="syncPrefs(view)">撤销修改</a-button>
              <a-button type="primary" :loading="savingPrefs" :disabled="!prefsDirty" @click="savePrefs">保存高级设置</a-button>
            </div>
          </div>

          <div class="rt__sec">
            <div class="rt__switch">
              <a-switch :model-value="selfOnly" :loading="savingSelf" :before-change="beforeSelfChange" />
              <span class="rt__switch-label">只用自营挂牌</span>
              <a-tag v-if="selfOnly" size="small" class="st-tag st-tag--blue">已开启</a-tag>
            </div>
            <p class="rt__p">开启后账户下所有 Key 仅使用「SpeedToken 自营」挂牌（含平台自有及集中采购货源）。</p>
            <p v-if="view.models_with_self !== undefined" class="rt__p">
              当前有自营挂牌的模型：<b class="st-num">{{ view.models_with_self }} / {{ view.models_total }}</b>
              <a-popover v-if="view.models_without_self?.length" position="bottom">
                <a-link class="rt__link">查看</a-link>
                <template #content>
                  <div class="rt__pop-title">暂无自营挂牌的模型（开启后无法调用）</div>
                  <div v-for="m in view.models_without_self" :key="m.model_code" class="rt__pop-item">
                    <span class="st-num">{{ m.model_code }}</span>
                    <span v-if="m.display_name && m.display_name !== m.model_code" class="rt__muted">{{ m.display_name }}</span>
                  </div>
                </template>
              </a-popover>
            </p>
          </div>

          <div class="rt__sec">
            <div class="rt__switch">
              <a-switch :model-value="allowOverhead" :loading="savingOverhead" :before-change="beforeOverheadChange" />
              <span class="rt__switch-label">允许附加提示词的挂牌</span>
              <a-tag v-if="allowOverhead" size="small" class="st-tag st-tag--orange">已允许</a-tag>
            </div>
            <p class="rt__p">部分上游会在每次请求中附加固定提示词。默认不选择此类挂牌；允许后，附加提示词产生的 Token 将计入费用。</p>
            <p class="rt__p">
              当前有纯净计费挂牌的模型：<b class="st-num">{{ view.models_with_clean }} / {{ view.models_total }}</b>
              <a-popover v-if="view.models_without_clean?.length" position="bottom">
                <a-link class="rt__link">查看</a-link>
                <template #content>
                  <div class="rt__pop-title">仅有附加提示词挂牌的模型（未允许时无法调用）</div>
                  <div v-for="m in view.models_without_clean" :key="m.model_code" class="rt__pop-item">
                    <span class="st-num">{{ m.model_code }}</span>
                    <span v-if="m.display_name && m.display_name !== m.model_code" class="rt__muted">{{ m.display_name }}</span>
                  </div>
                </template>
              </a-popover>
            </p>
          </div>

          <div class="rt__sec">
            <div class="rt__intro rt__intro--plain">
              <div class="rt__intro-row">
                <span class="rt__intro-k">指定挂牌</span>
                <span>在请求中将 model 写为「模型名@短码」，固定使用该挂牌。</span>
              </div>
              <div class="rt__intro-row">
                <span class="rt__intro-k">单个 Key</span>
                <span>在 <router-link to="/buy/keys">API Key</router-link> 列表的「路由配置」中为单个 Key 单独设置路由方式、折扣上限与自定义路由。</span>
              </div>
            </div>
            <router-link to="/docs/routing#pin">指定挂牌与请求头用法</router-link>
          </div>
        </a-collapse-item>
      </a-collapse>
    </div>
  </div>
</template>

<style scoped>
.rt__intro {
  background: var(--st-primary-light);
  border: 1px solid #d9ecff;
  border-radius: var(--st-radius-card);
  padding: 16px 20px;
  font-size: 13px;
  color: var(--st-text-2);
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.rt__intro-row { display: flex; gap: 12px; line-height: 22px; }
.rt__intro-k { flex: none; width: 72px; font-weight: 600; color: var(--st-text-1); }
.rt__intro--plain { background: transparent; border: 0; padding: 0 0 4px; }
.rt__adv { padding: 4px 8px; }
.rt__adv :deep(.arco-collapse-item-content) { background: transparent; padding-left: 16px; padding-right: 16px; }
.rt__adv-title { font-size: 15px; font-weight: 600; color: var(--st-text-1); }
.rt__adv-sub { margin-left: 10px; font-size: 12px; color: var(--st-text-3); }
.rt__adv-on { font-size: 12px; color: var(--st-warning); }
.rt__sec { padding-top: 16px; margin-top: 16px; border-top: 1px solid var(--st-table-line); }
.rt__switch { display: flex; align-items: center; gap: 10px; margin-bottom: 12px; }
.rt__switch-label { font-size: 14px; font-weight: 600; color: var(--st-text-1); }
.rt__p { margin: 0 0 6px; font-size: 13px; color: var(--st-text-2); line-height: 22px; }
.rt__link { margin-left: 8px; }
.rt__pop-title { font-size: 12px; color: var(--st-text-3); margin-bottom: 6px; }
.rt__pop-item { display: flex; gap: 8px; font-size: 12px; line-height: 20px; }
.rt__muted { color: var(--st-text-3); }
.rt__sec--first { border-top: 0; margin-top: 0; padding-top: 4px; }
.rt__mode-note { margin-top: 10px; color: var(--st-warning); }
.rt__caps { margin-top: 12px; }
.rt__foot { margin-top: 12px; }
.rt__prefs-foot { display: flex; justify-content: flex-end; gap: 8px; margin-top: 12px; }
</style>
