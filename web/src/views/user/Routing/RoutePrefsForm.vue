<script setup lang="ts">
/**
 * 路由偏好补齐的编辑表单：排除卖家、单价上限（全局 / 按模型）、排序、只用声明不留存 / 不训练的挂牌。
 * 账号级（路由偏好页）与 Key 级（API Key「自定义路由」抽屉）共用：
 *   - mode = account：null 项按默认显示；
 *   - mode = key：每一组有「这把 Key 单独设置」开关，关着 = 沿用账号级（该组字段为 null），并显示账号级的值。
 * 只改 v-model 的草稿，保存由父组件用 prefsPatch 算出部分更新再调接口。
 * 路由方式（智能均衡 / 低价优先 / 稳定优先）与折扣上限在父组件的卡片里，这里放在「高级设置」中，排序只剩
 * 「按指标排序」（首 Token 延迟优先 / 吞吐优先；不启用 = 按所选路由方式）。
 */
import { computed, onMounted, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import { IconDelete } from '@arco-design/web-vue/es/icon'
import { getRoutingSellers, type RecentSeller, type RoutePrefsView } from '@/api/console/routing'
import {
  ADVANCED_SORTS,
  MODEL_CAPS_MAX,
  addExcluded,
  capInputToMicros,
  capText,
  microsToCapInput,
  routeMode,
  sortLabel,
} from '@/utils/routePrefs'
import type { ModelOption } from '../Usage/util'
import { EXCLUDE_SELLER_HELP } from '@/utils/seller-group'

const props = defineProps<{
  mode: 'account' | 'key'
  /** Key 模式下的账号级偏好（显示「沿用账号级：…」） */
  inherited?: RoutePrefsView | null
  modelOptions: ModelOption[]
}>()
const model = defineModel<RoutePrefsView>({ required: true })

const isKey = computed(() => props.mode === 'key')
const sellers = ref<RecentSeller[]>([])
const sellersLoading = ref(false)
const refInput = ref('')

onMounted(() => {
  sellersLoading.value = true
  getRoutingSellers({ silent: true })
    .then((r) => (sellers.value = r.items ?? []))
    .catch(() => {})
    .finally(() => (sellersLoading.value = false))
})

/* ---- Key 模式的「单独设置」开关 ---- */
const overSellers = computed({
  get: () => model.value.exclude_sellers !== null,
  set: (v: boolean) => (model.value.exclude_sellers = v ? [...(props.inherited?.exclude_sellers ?? [])] : null),
})
const overPrice = computed({
  get: () => model.value.max_price_in_micros_per_m !== null || model.value.max_price_out_micros_per_m !== null || model.value.model_caps !== null,
  set: (v: boolean) => {
    const a = props.inherited
    model.value.max_price_in_micros_per_m = v ? (a?.max_price_in_micros_per_m ?? 0) : null
    model.value.max_price_out_micros_per_m = v ? (a?.max_price_out_micros_per_m ?? 0) : null
    model.value.model_caps = v ? [...(a?.model_caps ?? [])] : null
  },
})
const overSort = computed({
  get: () => model.value.sort !== null,
  set: (v: boolean) => (model.value.sort = v ? (props.inherited?.sort ?? 'balanced') : null),
})
const overPolicy = computed({
  get: () => model.value.no_retention !== null || model.value.no_training !== null,
  set: (v: boolean) => {
    model.value.no_retention = v ? (props.inherited?.no_retention ?? false) : null
    model.value.no_training = v ? (props.inherited?.no_training ?? false) : null
  },
})
/** 账号级可编辑；Key 级打开「单独设置」后才可编辑 */
const editSellers = computed(() => !isKey.value || overSellers.value)
const editPrice = computed(() => !isKey.value || overPrice.value)
const editSort = computed(() => !isKey.value || overSort.value)
const editPolicy = computed(() => !isKey.value || overPolicy.value)

/* ---- 排除卖家 ---- */
const shownSellers = computed(() => (editSellers.value ? model.value.exclude_sellers : props.inherited?.exclude_sellers) ?? [])
const sellerChoices = computed(() => {
  const used = new Set((model.value.exclude_sellers ?? []).map((s) => s.ref))
  return sellers.value
    .filter((s) => !used.has(s.ref))
    .map((s) => ({
      value: s.ref,
      label: `${s.display_name || s.ref}${s.self_operated ? '（全部自营挂牌）' : ''} · ${s.models.join('、')} · 近 30 天 ${s.calls} 次`,
    }))
})
function addSeller(ref: string, name: string) {
  const r = addExcluded(model.value.exclude_sellers, { ref, display_name: name })
  if (r.error) Message.warning(r.error)
  model.value.exclude_sellers = r.list
}
function onPickSeller(v: unknown) {
  const ref = typeof v === 'string' ? v : ''
  const s = sellers.value.find((x) => x.ref === ref)
  if (s) addSeller(s.ref, s.display_name)
}
function onAddRef() {
  const s = refInput.value.trim().toLowerCase()
  if (!/^[a-z0-9]{6}$/.test(s)) {
    Message.warning('请填 6 位挂牌短码（模型详情报价表里复制）')
    return
  }
  addSeller(s, '')
  refInput.value = ''
}
function removeSeller(i: number) {
  model.value.exclude_sellers = (model.value.exclude_sellers ?? []).filter((_, j) => j !== i)
}

/* ---- 单价上限（输入框先记文字，失焦 / 回车时解析写回；非法输入提示并恢复） ---- */
const texts = reactive<Record<string, string>>({})
function capShown(k: string, micros: number | null | undefined): string {
  return texts[k] ?? microsToCapInput(micros)
}
function commitCap(k: string, s: string, apply: (v: number) => void) {
  const v = capInputToMicros(s)
  delete texts[k]
  if (v === null) {
    Message.warning('单价上限请填数字（元 / 百万 token，最多 4 位小数），空着表示不限')
    return
  }
  apply(v)
}
function setGlobalCap(which: 'in' | 'out', s: string) {
  commitCap(which, s, (v) => {
    const val = isKey.value || v ? v : null
    if (which === 'in') model.value.max_price_in_micros_per_m = val
    else model.value.max_price_out_micros_per_m = val
  })
}
const capModelPick = ref<string | undefined>(undefined)
const capModelChoices = computed(() => {
  const used = new Set((model.value.model_caps ?? []).map((c) => c.model_code))
  return props.modelOptions.filter((o) => !used.has(o.value))
})
function addModelCap(v: unknown) {
  const code = typeof v === 'string' ? v : ''
  capModelPick.value = undefined
  if (!code) return
  const list = model.value.model_caps ?? []
  if (list.length >= MODEL_CAPS_MAX) {
    Message.warning(`按模型的单价上限最多 ${MODEL_CAPS_MAX} 个模型`)
    return
  }
  model.value.model_caps = [...list, { model_code: code, in_micros_per_m: 0, out_micros_per_m: 0 }]
}
function setModelCap(i: number, which: 'in' | 'out', s: string) {
  const list = model.value.model_caps
  if (!list?.[i]) return
  commitCap(`m:${list[i].model_code}:${which}`, s, (v) => {
    if (which === 'in') list[i].in_micros_per_m = v
    else list[i].out_micros_per_m = v
  })
}
function removeModelCap(i: number) {
  const list = (model.value.model_caps ?? []).filter((_, j) => j !== i)
  model.value.model_caps = list.length || isKey.value ? list : null
}
const inheritedPriceText = computed(() => {
  const a = props.inherited
  const parts = [capText(a?.max_price_in_micros_per_m, a?.max_price_out_micros_per_m)]
  if (a?.model_caps?.length) parts.push(`${a.model_caps.length} 个模型单独限价`)
  return parts.filter(Boolean).join(' · ') || '不限'
})

/* ---- 按指标排序（'' = 不启用，按所选路由方式） ---- */
const sortValue = computed({
  get: () => {
    const s = editSort.value ? model.value.sort : props.inherited?.sort
    return s === 'ttft' || s === 'throughput' ? s : ''
  },
  set: (v: string) => {
    if (v === 'ttft' || v === 'throughput') model.value.sort = v
    else if (routeMode(model.value.sort) === null) model.value.sort = 'balanced'
  },
})
const inheritedSortText = computed(() => {
  const s = props.inherited?.sort
  return routeMode(s) === null ? sortLabel(s) : '不启用'
})

/* ---- 数据政策 ---- */
const noRet = computed({
  get: () => !!(editPolicy.value ? model.value.no_retention : props.inherited?.no_retention),
  set: (v: boolean) => (model.value.no_retention = isKey.value || v ? v : null),
})
const noTrain = computed({
  get: () => !!(editPolicy.value ? model.value.no_training : props.inherited?.no_training),
  set: (v: boolean) => (model.value.no_training = isKey.value || v ? v : null),
})
</script>

<template>
  <div class="rpf">
    <!-- 排除卖家 -->
    <div class="rpf__sec">
      <div class="rpf__head">
        <span class="rpf__t">排除卖家</span>
        <a-checkbox v-if="isKey" v-model="overSellers">为该 Key 单独设置</a-checkbox>
        <span v-if="isKey && !overSellers" class="rpf__inh">继承账户设置</span>
      </div>
      <p class="rpf__p">{{ EXCLUDE_SELLER_HELP }}，不参与智能路由；排除「SpeedToken 自营」将排除全部自营挂牌。</p>
      <div class="rpf__tags">
        <a-tag v-for="(s, i) in shownSellers" :key="s.ref" :closable="editSellers" class="st-tag st-tag--gray" @close="removeSeller(i)">
          {{ s.display_name || '卖家' }} <span class="st-num rpf__ref">（{{ s.ref }}）</span>
        </a-tag>
        <span v-if="!shownSellers.length" class="rpf__muted">未排除任何卖家</span>
      </div>
      <div v-if="editSellers" class="rpf__row">
        <a-select
          :model-value="undefined"
          :options="sellerChoices"
          :loading="sellersLoading"
          allow-search
          size="small"
          class="rpf__pick"
          placeholder="选择近 30 天调用过的卖家"
          @change="onPickSeller"
        >
          <template #empty><div class="rpf__empty">近 30 天暂无调用记录</div></template>
        </a-select>
        <a-input v-model="refInput" size="small" class="rpf__ref-in" placeholder="或填挂牌短码" allow-clear @press-enter="onAddRef" />
        <a-button size="small" @click="onAddRef">添加</a-button>
      </div>
    </div>

    <!-- 单价上限 -->
    <div class="rpf__sec">
      <div class="rpf__head">
        <span class="rpf__t">单价上限</span>
        <a-checkbox v-if="isKey" v-model="overPrice">为该 Key 单独设置</a-checkbox>
        <span v-if="isKey && !overPrice" class="rpf__inh">继承账户设置：{{ inheritedPriceText }}</span>
      </div>
      <p class="rpf__p">单价高于上限的挂牌不参与智能路由，单位：元 / 百万 Token；按模型设置的上限优先。</p>
      <template v-if="editPrice">
        <div class="rpf__row">
          <span class="rpf__k">全局</span>
          <span class="rpf__k2">输入 ≤ ¥</span>
          <a-input :model-value="capShown('in', model.max_price_in_micros_per_m)" size="small" class="rpf__num" placeholder="不限"
            @input="(s: string) => (texts.in = s)" @change="(s: string) => setGlobalCap('in', s)" />
          <span class="rpf__k2">输出 ≤ ¥</span>
          <a-input :model-value="capShown('out', model.max_price_out_micros_per_m)" size="small" class="rpf__num" placeholder="不限"
            @input="(s: string) => (texts.out = s)" @change="(s: string) => setGlobalCap('out', s)" />
        </div>
        <div v-for="(c, i) in model.model_caps ?? []" :key="c.model_code" class="rpf__row">
          <span class="rpf__k st-num">{{ c.model_code }}</span>
          <span class="rpf__k2">输入 ≤ ¥</span>
          <a-input :model-value="capShown(`m:${c.model_code}:in`, c.in_micros_per_m)" size="small" class="rpf__num" placeholder="不限"
            @input="(s: string) => (texts[`m:${c.model_code}:in`] = s)" @change="(s: string) => setModelCap(i, 'in', s)" />
          <span class="rpf__k2">输出 ≤ ¥</span>
          <a-input :model-value="capShown(`m:${c.model_code}:out`, c.out_micros_per_m)" size="small" class="rpf__num" placeholder="不限"
            @input="(s: string) => (texts[`m:${c.model_code}:out`] = s)" @change="(s: string) => setModelCap(i, 'out', s)" />
          <a-button type="text" size="mini" @click="removeModelCap(i)"><template #icon><IconDelete /></template></a-button>
        </div>
        <a-select v-model="capModelPick" :options="capModelChoices" allow-search size="small" class="rpf__pick" placeholder="按模型设置上限" @change="addModelCap" />
      </template>
    </div>

    <!-- 排序 -->
    <div class="rpf__sec">
      <div class="rpf__head">
        <span class="rpf__t">按指标排序</span>
        <a-checkbox v-if="isKey" v-model="overSort">为该 Key 单独设置</a-checkbox>
        <span v-if="isKey && !overSort" class="rpf__inh">继承账户设置：{{ inheritedSortText }}</span>
      </div>
      <p class="rpf__p">启用后按单项指标排序，替代上方所选的路由方式。</p>
      <a-radio-group v-model="sortValue" direction="vertical" :disabled="!editSort">
        <a-radio value=""><span class="rpf__opt">不启用</span><span class="rpf__muted"> — 按所选路由方式</span></a-radio>
        <a-radio v-for="o in ADVANCED_SORTS" :key="o.value" :value="o.value">
          <span class="rpf__opt">{{ o.label }}</span><span class="rpf__muted"> — {{ o.desc }}</span>
        </a-radio>
      </a-radio-group>
    </div>

    <!-- 数据政策 -->
    <div class="rpf__sec">
      <div class="rpf__head">
        <span class="rpf__t">数据政策</span>
        <a-checkbox v-if="isKey" v-model="overPolicy">为该 Key 单独设置</a-checkbox>
        <span v-if="isKey && !overPolicy" class="rpf__inh">继承账户设置</span>
      </div>
      <div class="rpf__row">
        <a-switch v-model="noRet" size="small" :disabled="!editPolicy" />
        <span>只用声明「不留存」的挂牌</span>
      </div>
      <div class="rpf__row">
        <a-switch v-model="noTrain" size="small" :disabled="!editPolicy" />
        <span>只用声明「不用于训练」的挂牌</span>
      </div>
      <p class="rpf__note">依据卖家声明，平台不做核实。</p>
    </div>
  </div>
</template>

<style scoped>
.rpf__sec { padding: 12px 0; border-top: 1px solid var(--st-table-line); }
.rpf__sec:first-child { border-top: 0; padding-top: 0; }
.rpf__head { display: flex; align-items: center; gap: 12px; flex-wrap: wrap; margin-bottom: 6px; }
.rpf__t { font-size: 14px; font-weight: 600; color: var(--st-text-1); }
.rpf__inh { font-size: 12px; color: var(--st-text-3); }
.rpf__p { margin: 0 0 8px; font-size: 13px; color: var(--st-text-2); line-height: 22px; }
.rpf__note { margin: 8px 0 0; font-size: 12px; color: var(--st-text-3); line-height: 20px; }
.rpf__tags { display: flex; flex-wrap: wrap; gap: 6px; margin-bottom: 8px; }
.rpf__ref { color: var(--st-text-3); }
.rpf__row { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; margin-bottom: 8px; font-size: 13px; }
.rpf__pick { width: 100%; max-width: 360px; }
.rpf__ref-in { width: 140px; }
.rpf__num { width: 96px; }
.rpf__k { min-width: 96px; color: var(--st-text-2); }
.rpf__k2 { color: var(--st-text-3); }
.rpf__muted { color: var(--st-text-3); font-size: 12px; }
.rpf__opt { color: var(--st-text-1); }
.rpf__empty { padding: 8px 12px; font-size: 12px; color: var(--st-text-3); }
</style>
