<script setup lang="ts">
/**
 * 导入上游平台 · 第三步：确认。
 * 每 2 秒轮询 GET /platforms/{id}/import-preview，直到 pending_n = 0（每个分组的模型发现都跑完）；
 * 得到「分组 × 模型」表：成本、建议售价、限价、净利润率；售价逐格可改，也可以按分组填加价比例整列重算（与后端 upcost.TargetPrice 同口径）。
 * 缓存成本未知的模型默认不勾「支持缓存计价」（缓存 token 按输入价计费）；notes 与 warnings 显示成说明小字。
 * 上游模型名与目录不同（目录缺失）时，卖家可在「模型」列指定对应的平台模型（PUT /platforms/{id}/model-map，按分组存在草稿上，预览按它重算）；
 * 已自动匹配的行也可以更改对应。同一分组一个平台模型只能对应一个上游模型名。
 * 默认只勾选并展开「本次要提交的分组」（本次第二步新建的；没有时为还没有提交过的分组，按 has_active_listings 与 submitted_before 判断，撤回回草稿或已下架的也算提交过），
 * 其余分组收进页底折叠栏「其他分组」，默认收起、不勾选；展开后仍可勾选提交，提交接口与校验不变。
 * 提交 POST /platforms/{id}/submit（每次提交都确认卖家保证条款），成功后由父组件跳到平台详情。
 * 顶部显示「可上架名额：剩余 N / 上限 M」（读 GET /sell/eligibility 的 listing_limit 与 listing_used）；
 * 勾选的新挂牌超过剩余名额时提示并置灰提交按钮（父组件读 quotaOver），给「联系平台提高上限」入口。
 */
import { computed, onBeforeUnmount, onMounted, reactive, ref } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import UnitPrice from '@/components/UnitPrice.vue'
import ListingEstimate from '../SellEntry/ListingEstimate.vue'
import {
  getImportPreview,
  putModelMap,
  submitImport,
  type ImportPreview,
  type ImportSubmitResp,
  type PlatformDTO,
  type PreviewGroup,
  type PreviewRow,
} from '@/api/console/sell-platforms'
import type { ListingDraftRow } from '@/api/console/sell-quick'
import { listCatalogModels } from '@/api/console/models'
import { getEligibility } from '@/api/console/sell-onboarding'
import { openContact } from '@/composables/contact'
import { formatPpm } from '@/utils/format'
import { errText, mpmToYuan, PROTOCOL_TEXT, yuanToMpm } from '../AssetDetail/sell-utils'
import {
  checkMarkup,
  mapOptions,
  marginText,
  markupPctToPpm,
  ppmDecimal,
  PREVIEW_NOTE_TEXT,
  PREVIEW_WARNING_TEXT,
  rowMargin,
  suggestPrices,
  isFocusGroup,
  listingQuota,
  otherGroupsTitle,
  splitPreviewGroups,
  type MapCatalogModel,
} from './import-utils'
import { COST_SOURCE_TEXT } from '../PlatformDetail/platform-utils'

const props = defineProps<{ platform: PlatformDTO; termsVersion?: string | null; /** 本次第二步新建的分组 */ createdIds?: string[] }>()
const emit = defineEmits<{ submitted: [resp: ImportSubmitResp] }>()

const WARRANTY_TEXT = '对所提供接口的货源合法性和模型真实性负责，按所声明的数据政策处理买家数据、不超出声明留存或使用，不篡改响应内容。'

const preview = ref<ImportPreview | null>(null)
const loadErr = ref('')
const saving = ref(false)
const groupErr = reactive<Record<string, string>>({})

interface Cell {
  checked: boolean
  in: string
  out: string
  cr: string
  cw: string
  cache: boolean
}
const cells = reactive<Record<string, Cell>>({})
const groupMarkup = reactive<Record<string, string>>({})
const cellKey = (g: PreviewGroup, r: PreviewRow) => `${g.asset_id}|${r.upstream_model}`
const selectable = (r: PreviewRow) => r.listable && !r.catalog_missing && !!r.model_code

function initCell(g: PreviewGroup, r: PreviewRow) {
  const k = cellKey(g, r)
  if (cells[k]) return
  const s = r.suggest
  const cache = r.cache_supported_default && r.cache_known
  cells[k] = {
    checked: selectable(r) && isFocusGroup(g, props.createdIds ?? []),
    in: s ? mpmToYuan(s.price_in_micros_per_m) : '',
    out: s ? mpmToYuan(s.price_out_micros_per_m) : '',
    cr: s && cache ? mpmToYuan(s.price_cache_read_micros_per_m) : '',
    cw: s && cache ? mpmToYuan(s.price_cache_write_micros_per_m) : '',
    cache,
  }
}

let timer: ReturnType<typeof setTimeout> | null = null
let alive = true
/** 对应改动的代次：applyMap 在发出 PUT 前后各加一，发出时代次已过期的轮询结果是改动前的快照，丢弃后重新拉取 */
let mapGen = 0
async function poll() {
  const gen = mapGen
  try {
    const p = await getImportPreview(props.platform.id, { silent: true })
    if (gen !== mapGen) {
      if (alive) timer = setTimeout(poll, 500)
      return
    }
    for (const g of p.groups) {
      if (groupMarkup[g.asset_id] === undefined) groupMarkup[g.asset_id] = ppmPct(p.markup_ppm)
      for (const r of g.rows) initCell(g, r)
    }
    preview.value = p
    loadErr.value = ''
    if (p.pending_n > 0 && alive) timer = setTimeout(poll, 2000)
  } catch (e) {
    loadErr.value = errText(e)
    if (alive) timer = setTimeout(poll, 4000)
  }
}
onMounted(() => {
  void poll()
  void loadCatalog()
  void loadQuota()
})

/* ---------------- 可上架名额 ---------------- */
const quotaBase = ref<{ limit: number; used: number } | null>(null)
async function loadQuota() {
  try {
    const e = await getEligibility({ silent: true })
    quotaBase.value = typeof e.listing_used === 'number' ? { limit: e.listing_limit, used: e.listing_used } : null
  } catch {
    quotaBase.value = null
  }
}
onBeforeUnmount(() => {
  alive = false
  if (timer) clearTimeout(timer)
})

/* ---------------- 对应平台模型（PUT model-map） ---------------- */
const catalog = ref<MapCatalogModel[]>([])
const catalogErr = ref('')
async function loadCatalog() {
  try {
    const c = await listCatalogModels({ listable: true }, { silent: true })
    catalog.value = c.items ?? []
    catalogErr.value = ''
  } catch (e) {
    catalogErr.value = errText(e)
  }
}
/** 正在更改对应的行（已匹配的行点「更改对应」后才显示下拉；目录缺失的行总是显示） */
const editing = reactive<Record<string, boolean>>({})
const mapping = reactive<Record<string, boolean>>({})
const showMapSelect = (g: PreviewGroup, r: PreviewRow) => r.catalog_missing || !!editing[cellKey(g, r)]
const optionsFor = (g: PreviewGroup, r: PreviewRow) => {
  // 候选排最前（catalog/match.go 按名称相近给的），其余按原规则
  const opts = mapOptions(catalog.value, g.protocol, g.rows, r.upstream_model)
  const first = new Set((r.suggestions ?? []).map((x) => x.model_code))
  return [...opts.filter((o) => first.has(String(o.value))), ...opts.filter((o) => !first.has(String(o.value)))]
}

async function applyMap(g: PreviewGroup, r: PreviewRow, code: string | null) {
  const k = cellKey(g, r)
  if (mapping[k]) return
  mapping[k] = true
  mapGen++
  try {
    const res = await putModelMap(props.platform.id, { asset_id: g.asset_id, upstream_model: r.upstream_model, model_code: code }, { silent: true })
    mapGen++
    const p = preview.value
    if (!p) return
    const i = p.groups.findIndex((x) => x.asset_id === g.asset_id)
    if (i < 0) return
    const fresh = res.group
    // 对应变了的行按新模型重新给建议价与勾选；其他行保留卖家已填的售价
    for (const nr of fresh.rows) {
      const nk = cellKey(fresh, nr)
      const old = g.rows.find((x) => x.upstream_model === nr.upstream_model)
      if (!old || old.model_code !== nr.model_code) delete cells[nk]
      initCell(fresh, nr)
    }
    p.groups.splice(i, 1, fresh)
    editing[k] = false
    Message.success(code ? `已将 ${r.upstream_model} 对应到 ${code}` : `已取消 ${r.upstream_model} 的手动对应`)
  } catch (e) {
    Message.error(errText(e))
  } finally {
    mapping[k] = false
  }
}

/** markup ppm → 百分比字符串（100_000 → "10"） */
const ppmPct = (v: number) => ppmDecimal(BigInt(v) * 100n)
const fee = computed(() => preview.value?.fee_rate_ppm ?? props.platform.fee_rate_ppm)
const pending = computed(() => (preview.value?.pending_n ?? 1) > 0)

/* ---------------- 本次要提交的分组 / 其他分组 ---------------- */
const split = computed(() => splitPreviewGroups(preview.value?.groups ?? [], props.createdIds ?? []))
const focusSet = computed(() => new Set(split.value.focus.map((g) => g.asset_id)))
/** 先列本次要提交的分组，再列其他分组（折叠栏放在其他分组之前） */
const ordered = computed(() => [...split.value.focus, ...split.value.others])
const othersOpen = ref(false)
const othersChecked = computed(() =>
  split.value.others.reduce((n, g) => n + g.rows.filter((r) => cells[cellKey(g, r)]?.checked).length, 0),
)

function recalc(g: PreviewGroup) {
  const m = groupMarkup[g.asset_id] ?? ''
  const err = checkMarkup(m)
  if (err) return Message.warning(err)
  const mp = markupPctToPpm(m)!
  let n = 0
  for (const r of g.rows) {
    const s = suggestPrices(r.cost, mp, fee.value, r.cap?.in ?? 0, r.cap?.out ?? 0)
    if (!s) continue
    const c = cells[cellKey(g, r)]
    c.in = mpmToYuan(s.prices.price_in_micros_per_m)
    c.out = mpmToYuan(s.prices.price_out_micros_per_m)
    if (s.cacheKnown && c.cache) {
      c.cr = mpmToYuan(s.prices.price_cache_read_micros_per_m)
      c.cw = mpmToYuan(s.prices.price_cache_write_micros_per_m)
    }
    n++
  }
  Message.success(n ? `已按加价 ${m}% 重算 ${n} 个模型的售价` : '该分组没有成本已知的模型')
}

function cellErr(r: PreviewRow, c: Cell): string {
  if (!c.checked) return ''
  const pin = yuanToMpm(c.in)
  const pout = yuanToMpm(c.out)
  if (pin === null || pout === null) return '请填写输入价和输出价（最多 4 位小数）'
  if (pin <= 0 || pout <= 0) return '价格不能为 0'
  if (r.cap && (pin > r.cap.in || pout > r.cap.out)) return `不得高于限价上限（输入 ${mpmToYuan(r.cap.in)} / 输出 ${mpmToYuan(r.cap.out)}）`
  if (c.cache && ((c.cr && yuanToMpm(c.cr) === null) || (c.cw && yuanToMpm(c.cw) === null))) return '缓存价最多 4 位小数'
  return ''
}
function cellWarn(r: PreviewRow, c: Cell): string {
  const pin = yuanToMpm(c.in)
  const pout = yuanToMpm(c.out)
  if (pin === null || pout === null || !r.floor) return ''
  return pin < r.floor.in || pout < r.floor.out ? PREVIEW_WARNING_TEXT.below_floor : ''
}
const cellMargin = (r: PreviewRow, c: Cell) => rowMargin(yuanToMpm(c.in), yuanToMpm(c.out), r.cost, fee.value)

/** 勾选的挂牌里按当前售价会亏损（净利润率 < 0）的个数，提交确认里写明 */
const lossCount = computed(() => {
  const p = preview.value
  if (!p) return 0
  return p.groups.reduce((n, g) => n + g.rows.filter((r) => cells[cellKey(g, r)]?.checked && (cellMargin(r, cells[cellKey(g, r)]) ?? 0) < 0).length, 0)
})
const checkedCount = computed(() => {
  const p = preview.value
  if (!p) return 0
  return p.groups.reduce((n, g) => n + g.rows.filter((r) => cells[cellKey(g, r)]?.checked).length, 0)
})
const estimatedOffers = computed(() => (preview.value?.groups ?? []).flatMap((g) =>
  g.rows.flatMap((r) => {
    const key = cellKey(g, r)
    const cell = cells[key]
    if (!cell?.checked || !selectable(r) || r.warnings.includes('image_or_per_call')) return []
    return [{
      key,
      name: g.group_name + ' · ' + r.model_code,
      model: r.model_code,
      input: yuanToMpm(cell.in),
      output: yuanToMpm(cell.out),
      cacheRead: cell.cache ? yuanToMpm(cell.cr) : null,
      cacheWrite: cell.cache ? yuanToMpm(cell.cw) : null,
      invalidPrice: !!cellErr(r, cell),
      cost: r.cost,
      fee: fee.value,
    }]
  }),
))
const quota = computed(() =>
  listingQuota(
    quotaBase.value?.limit,
    quotaBase.value?.used,
    (preview.value?.groups ?? []).map((g) => ({
      has_active_listings: g.has_active_listings,
      checked: g.rows.filter((r) => cells[cellKey(g, r)]?.checked).length,
    })),
  ),
)
const quotaOver = computed(() => !!quota.value?.over)
const firstErr = computed(() => {
  for (const g of preview.value?.groups ?? [])
    for (const r of g.rows) {
      const e = cellErr(r, cells[cellKey(g, r)])
      if (e) return `${g.group_name} · ${r.display_name || r.upstream_model}：${e}`
    }
  return ''
})

function buildRows(g: PreviewGroup): ListingDraftRow[] {
  return g.rows
    .filter((r) => cells[cellKey(g, r)]?.checked && selectable(r))
    .map((r) => {
      const c = cells[cellKey(g, r)]
      const row: ListingDraftRow = {
        model_code: r.model_code!,
        upstream_model: r.upstream_model,
        price_in_micros_per_m: yuanToMpm(c.in)!,
        price_out_micros_per_m: yuanToMpm(c.out)!,
        cache_supported: c.cache,
      }
      if (c.cache && c.cr) row.price_cache_read_micros_per_m = yuanToMpm(c.cr)!
      if (c.cache && c.cw) row.price_cache_write_micros_per_m = yuanToMpm(c.cw)!
      return row
    })
}

function confirmSubmit() {
  if (pending.value) return Message.warning('模型检测还没有完成')
  if (!checkedCount.value) return Message.warning('请至少勾选一个模型')
  if (firstErr.value) return Message.warning(firstErr.value)
  if (quota.value?.over) return Message.warning(`勾选的新挂牌 ${quota.value.need} 个，超过可上架名额（剩余 ${quota.value.remaining} 个）`)
  const groups = (preview.value?.groups ?? []).map((g) => ({ asset_id: g.asset_id, listings: buildRows(g) })).filter((g) => g.listings.length)
  Modal.confirm({
    title: `提交验真：${groups.length} 个分组，共 ${checkedCount.value} 个挂牌`,
    content: `${lossCount.value ? `其中 ${lossCount.value} 个挂牌按当前售价会亏损（净利润率为负），确认仍要提交？\n\n` : ''}提交后可在上游平台详情查看验真进度。验真与抽检的上游费用由你承担。\n\n提交即表示你按《卖家服务协议》保证：${WARRANTY_TEXT}`,
    okText: '提交验真',
    onBeforeOk: async () => {
      saving.value = true
      Object.keys(groupErr).forEach((k) => delete groupErr[k])
      try {
        const r = await submitImport(
          props.platform.id,
          { accept_terms: true, ...(props.termsVersion ? { terms_version: props.termsVersion } : {}), groups },
          { silent: true },
        )
        const failed = r.groups.filter((x) => !x.ok)
        // 已提交成功的分组取消勾选，避免按提示修改后重复提交
        for (const ok of r.groups.filter((x) => x.ok)) {
          const g = preview.value?.groups.find((x) => x.asset_id === ok.asset_id)
          if (!g) continue
          for (const row of g.rows) {
            const c = cells[cellKey(g, row)]
            if (c) c.checked = false
          }
        }
        for (const f of failed) groupErr[f.asset_id] = typeof f.error === 'string' ? f.error : (f.error?.message ?? '提交失败')
        void loadQuota()
        if (failed.length) {
          Message.warning(`${r.groups.length - failed.length} 个分组已提交，${failed.length} 个分组未提交，请按提示修改后重新提交`)
          void poll()
          return true
        }
        emit('submitted', r)
        return true
      } catch (e) {
        Message.error(errText(e))
        return false
      } finally {
        saving.value = false
      }
    },
  })
}
defineExpose({ confirmSubmit, saving, checkedCount, pending, quotaOver })
</script>

<template>
  <div class="spv">
    <a-alert v-if="loadErr" type="error" class="spv__mb">{{ loadErr }}（正在重试）</a-alert>
    <div v-if="!preview" class="spv__loading"><a-spin /> 正在读取检测结果…</div>
    <template v-else>
      <div class="spv__summary">
        <span>服务费率 <b class="st-num">{{ formatPpm(preview.fee_rate_ppm) }}</b></span>
        <span>充值汇率 <b class="st-num">{{ ppmDecimal(preview.recharge_fx_ppm) }}</b> 元 / 美元</span>
        <span>加价比例 <b class="st-num">{{ ppmPct(preview.markup_ppm) }}%</b></span>
        <span v-if="pending" class="spv__run"><a-spin :size="12" /> 还有 {{ preview.pending_n }} 个分组在检测模型</span>
        <span v-else class="spv__ok">检测完成</span>
      </div>
      <div v-if="quota" class="spv__quota" :class="{ 'spv__quota--over': quota.over }">
        <span>可上架名额：剩余 <b class="st-num">{{ quota.remaining }}</b> / 上限 <b class="st-num">{{ quota.limit }}</b></span>
        <span class="spv__muted">在售挂牌上限按模型计数，验真中、待审核、已上架、已暂停的挂牌都占名额；本次勾选新挂牌 <span class="st-num">{{ quota.need }}</span> 个</span>
        <span v-if="quota.over" class="spv__err">已超出剩余名额，请减少勾选，或</span>
        <a-link class="spv__mini" @click="openContact({ topic: 'listing_limit' })">联系平台提高上限</a-link>
      </div>
      <ul v-if="preview.notes.length" class="spv__notes">
        <li v-for="n in preview.notes" :key="n">{{ PREVIEW_NOTE_TEXT[n] ?? n }}</li>
        <li>成本 = 成本基准美元价 × 上游倍率 × 充值汇率 ×（1 + 附加提示词开销）；建议售价 = 成本 ×（1 + 加价比例）÷（1 − 服务费率），向上取到 0.0001 元。成本、倍率与利润只有你能看到。</li>
      </ul>

      <div v-if="preview.groups.length && !split.focus.length" class="spv__muted spv__pad">没有新的待提交分组；已提交过的分组在下方「其他分组」中，展开后仍可勾选提交。</div>
      <template v-for="g in ordered" :key="g.asset_id">
      <div v-if="split.others.length && g.asset_id === split.others[0].asset_id" class="spv__fold" role="button" tabindex="0" @click="othersOpen = !othersOpen" @keydown.enter="othersOpen = !othersOpen">
        <icon-right v-if="!othersOpen" /><icon-down v-else />
        <b>{{ otherGroupsTitle(split.others) }}</b>
        <span class="spv__muted">默认不勾选；展开后仍可勾选提交{{ othersChecked ? `，已勾选 ${othersChecked} 个挂牌` : '' }}</span>
      </div>
      <div v-show="focusSet.has(g.asset_id) || othersOpen" class="spv__group">
        <div class="spv__ghead">
          <div>
            <b>{{ g.group_name }}</b>
            <span class="spv__muted">{{ PROTOCOL_TEXT[g.protocol] ?? g.protocol }}</span>
            <span class="spv__muted">上游倍率 <span class="st-num">{{ ppmDecimal(g.mult_ppm) }}</span>{{ g.mult_source ? `（${COST_SOURCE_TEXT[g.mult_source]}）` : '' }}</span>
          </div>
          <div class="spv__recalc">
            <span class="spv__muted">加价比例</span>
            <a-input v-model="groupMarkup[g.asset_id]" size="small" class="spv__markup"><template #suffix>%</template></a-input>
            <a-button size="small" :disabled="g.task_status !== 'done'" @click="recalc(g)">按加价重算</a-button>
          </div>
        </div>
        <a-alert v-if="groupErr[g.asset_id]" type="error" class="spv__mb">{{ groupErr[g.asset_id] }}</a-alert>
        <div v-if="g.task_status === 'pending' || g.task_status === 'running'" class="spv__muted spv__pad"><a-spin :size="12" /> 正在检测该分组可用的模型…</div>
        <a-alert v-else-if="g.task_status === 'failed'" type="error">模型检测失败：{{ g.error || '连不上上游或 Key 无效' }}。可在平台详情里修改该分组后重新检测。</a-alert>
        <a-table v-else row-key="upstream_model" :data="g.rows" :pagination="false" size="small" :scroll="{ x: 1320 }">
          <template #columns>
            <a-table-column title="上架" :width="56" fixed="left">
              <template #cell="{ record: r }"><a-checkbox v-model="cells[cellKey(g, r)].checked" :disabled="!selectable(r)" /></template>
            </a-table-column>
            <a-table-column title="模型" :width="240" fixed="left">
              <template #cell="{ record: r }">
                <div>{{ r.display_name || r.model_code || r.upstream_model }}</div>
                <div class="spv__muted st-num">{{ r.upstream_model }}</div>
                <div v-if="r.catalog_missing && r.suggestions?.length" class="spv__muted">
                  可能是：<a-link v-for="s in r.suggestions" :key="s.model_code" class="spv__mini" :disabled="mapping[cellKey(g, r)]" @click="applyMap(g, r, s.model_code)">{{ s.display_name || s.model_code }}</a-link>
                </div>
                <!-- 有候选时不记目录缺口；没有候选的才记入目录缺口（不是正式的收录申请） -->
                <div v-if="r.catalog_missing && r.suggestions?.length" class="spv__muted">目录里没有这个写法；如果它就是上面「可能是」里的模型，点一下即可对应</div>
                <div v-else-if="r.catalog_missing" class="spv__muted">目录里没有该模型，已记入目录缺口，平台会评估是否收录；如果它就是目录里的某个模型，请指定对应的平台模型</div>
                <div v-else-if="r.matched_by === 'normalized' && !r.mapped" class="spv__muted">已按名称对应到平台统一名，请核对</div>
                <div v-else-if="!r.listable" class="spv__muted">该模型暂未开放上架</div>
                <div v-else-if="r.baseline_pending" class="spv__muted">该模型首次上架：验真时会采集验真基线，结果转人工审核</div>
                <div v-if="showMapSelect(g, r)" class="spv__map">
                  <a-select
                    :model-value="r.catalog_missing ? undefined : (r.model_code ?? undefined)"
                    size="small"
                    allow-search
                    :loading="mapping[cellKey(g, r)]"
                    :options="optionsFor(g, r)"
                    :trigger-props="{ autoFitPopupMinWidth: true, contentStyle: { minWidth: '300px' } }"
                    placeholder="对应平台模型"
                    @change="(v: unknown) => v && applyMap(g, r, String(v))"
                  />
                  <a-link v-if="editing[cellKey(g, r)]" class="spv__mini" @click="editing[cellKey(g, r)] = false">收起</a-link>
                  <div v-if="catalogErr" class="spv__err">模型目录读取失败：{{ catalogErr }}</div>
                </div>
                <div v-else class="spv__muted">
                  <span v-if="r.mapped">已手动对应</span>
                  <a-link class="spv__mini" @click="editing[cellKey(g, r)] = true">更改对应</a-link>
                  <a-link v-if="r.mapped" class="spv__mini" :disabled="mapping[cellKey(g, r)]" @click="applyMap(g, r, null)">取消对应</a-link>
                </div>
              </template>
            </a-table-column>
            <a-table-column title="成本（输入 / 输出）" :width="160">
              <template #cell="{ record: r }">
                <template v-if="r.cost.in !== null && r.cost.out !== null"><UnitPrice :value="r.cost.in" bare /> / <UnitPrice :value="r.cost.out" bare /></template>
                <span v-else class="spv__muted">未知</span>
              </template>
            </a-table-column>
            <a-table-column title="建议售价" :width="150">
              <template #cell="{ record: r }">
                <template v-if="r.suggest"><UnitPrice :value="r.suggest.price_in_micros_per_m" bare /> / <UnitPrice :value="r.suggest.price_out_micros_per_m" bare /></template>
                <span v-else class="spv__muted">—</span>
              </template>
            </a-table-column>
            <a-table-column title="售价（输入 / 输出，元）" :width="210">
              <template #cell="{ record: r }">
                <div class="spv__pair">
                  <a-input v-model="cells[cellKey(g, r)].in" size="small" :disabled="!cells[cellKey(g, r)].checked" placeholder="输入" />
                  <a-input v-model="cells[cellKey(g, r)].out" size="small" :disabled="!cells[cellKey(g, r)].checked" placeholder="输出" />
                </div>
              </template>
            </a-table-column>
            <a-table-column title="缓存计价（读 / 写，元）" :width="250">
              <template #cell="{ record: r }">
                <a-checkbox v-model="cells[cellKey(g, r)].cache" :disabled="!cells[cellKey(g, r)].checked">支持缓存计价</a-checkbox>
                <div v-if="cells[cellKey(g, r)].cache" class="spv__pair">
                  <a-input v-model="cells[cellKey(g, r)].cr" size="small" placeholder="同输入价" />
                  <a-input v-model="cells[cellKey(g, r)].cw" size="small" placeholder="同输入价" />
                </div>
              </template>
            </a-table-column>
            <a-table-column title="限价区间（输入 / 输出）" :width="190">
              <template #cell="{ record: r }">
                <template v-if="r.floor && r.cap">
                  <UnitPrice :value="r.floor.in" bare />–<UnitPrice :value="r.cap.in" bare /> /
                  <UnitPrice :value="r.floor.out" bare />–<UnitPrice :value="r.cap.out" bare />
                </template>
                <span v-else>—</span>
              </template>
            </a-table-column>
            <a-table-column title="净利润率" :width="96" align="right">
              <template #cell="{ record: r }">
                <a-tooltip content="按扣除服务费后的净收入计算，输入、输出两项取较低的一项">
                  <span class="st-num" :class="{ 'spv__neg': (cellMargin(r, cells[cellKey(g, r)]) ?? 0) < 0 }">{{ marginText(cellMargin(r, cells[cellKey(g, r)])) }}</span>
                </a-tooltip>
              </template>
            </a-table-column>
            <a-table-column title="说明">
              <template #cell="{ record: r }">
                <div v-if="cellErr(r, cells[cellKey(g, r)])" class="spv__err">{{ cellErr(r, cells[cellKey(g, r)]) }}</div>
                <div v-else-if="cellWarn(r, cells[cellKey(g, r)])" class="spv__warn">{{ cellWarn(r, cells[cellKey(g, r)]) }}</div>
                <div v-for="w in r.warnings.filter((x: string) => x !== 'below_floor')" :key="w" class="spv__muted">{{ PREVIEW_WARNING_TEXT[w] ?? w }}</div>
              </template>
            </a-table-column>
          </template>
          <template #empty><span class="spv__muted">该分组没有读到可用的模型</span></template>
        </a-table>
      </div>
      </template>
      <ListingEstimate :offers="estimatedOffers" />
      <div v-if="!preview.groups.length" class="spv__muted spv__pad">还没有待提交的分组，请返回上一步添加分组。</div>
    </template>
  </div>
</template>

<style scoped>
.spv__mb { margin-bottom: 8px; }
.spv__loading { padding: 40px 0; text-align: center; color: var(--st-text-3); }
.spv__summary { display: flex; flex-wrap: wrap; gap: 16px; align-items: center; margin-bottom: 8px; font-size: 13px; }
.spv__run { color: var(--st-text-3); }
.spv__ok { color: var(--st-success); }
.spv__quota { display: flex; flex-wrap: wrap; gap: 4px 12px; align-items: center; margin-bottom: 8px; font-size: 13px; }
.spv__quota--over b { color: var(--st-danger); }
.spv__notes { margin: 0 0 12px; padding-left: 18px; color: var(--st-text-3); font-size: 12px; line-height: 1.7; }
.spv__group { margin-top: 16px; }
.spv__ghead { display: flex; justify-content: space-between; align-items: center; gap: 12px; flex-wrap: wrap; margin-bottom: 8px; }
.spv__ghead .spv__muted { margin-left: 10px; }
.spv__recalc { display: flex; align-items: center; gap: 6px; }
.spv__markup { width: 100px; }
.spv__pair { display: flex; gap: 6px; margin-top: 2px; }
.spv__muted { color: var(--st-text-3); font-size: 12px; }
.spv__pad { padding: 12px 0; }
.spv__err { color: var(--st-danger); font-size: 12px; }
.spv__warn { color: var(--st-warning); font-size: 12px; }
.spv__neg { color: var(--st-danger); }
.spv__map { display: flex; flex-wrap: wrap; align-items: center; gap: 6px; margin-top: 4px; }
.spv__map :deep(.arco-select) { width: 200px; }
.spv__mini { font-size: 12px; margin-left: 6px; }
.spv__fold { display: flex; align-items: center; gap: 8px; margin-top: 20px; padding: 10px 12px; cursor: pointer; background: var(--st-fill-1, var(--color-fill-1)); border-radius: 4px; }
</style>
