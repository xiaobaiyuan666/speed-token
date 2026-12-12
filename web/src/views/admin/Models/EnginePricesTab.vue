<script setup lang="ts">
/**
 * 「模型价格表」页签：系统内置的模型价格表（随模型引擎发布）与模型目录的对比。
 * 界面不出现第三方产品名与内部导入单号。
 * - 待收录：价格表里有、目录里没有的官方对话模型，按厂商分组勾选后「收录」（仅超管；生成数据导入单，单管理员模式下当场生效）；
 * - 已有模型补别名：价格表里的其他写法（点号、日期快照），逐个确认补进目录；
 * - 成本基准价不一致：列出差异；可逐个或勾选后批量「按价格表更新」，确认框列出「旧值 → 新值」，由人确认后才改，
 *   只改成本基准价四项（价格表没写的项保留原值），来源记为系统内置的模型价格表、日期为当天；官方参考价不在这里改。
 */
import { computed, h, onMounted, ref } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import { getEnginePrices, listModels, patchModel, importEnginePrices, type EnginePrices, type EnginePriceDiff, type EnginePriceRow } from '@/api/admin/models'
import EmptyState from '@/components/EmptyState.vue'
import TabCount from '@/components/TabCount.vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatNumber } from '@/utils/format'
import dayjs from 'dayjs'
import { costBasisPatch, diffChanges } from './cost-basis'

const emit = defineEmits<{ imported: [] }>()
const admin = useAdminSessionStore()
const isSuper = computed(() => admin.role === 'super')

const data = ref<EnginePrices | null>(null)
const loading = ref(false)
const loadError = ref('')
const view = ref<'fresh' | 'aliases' | 'diff'>('fresh')
const vendor = ref('')
const q = ref('')
const picked = ref<string[]>([])
const saving = ref(false)

async function load() {
  loading.value = true
  loadError.value = ''
  try {
    data.value = await getEnginePrices()
    picked.value = picked.value.filter((c) => data.value!.fresh.some((f) => f.model_code === c))
  } catch (e) {
    loadError.value = (e as { display?: string }).display ?? '加载失败'
  } finally {
    loading.value = false
  }
}
onMounted(load)

const vendors = computed(() => {
  const m = new Map<string, number>()
  for (const f of data.value?.fresh ?? []) m.set(f.vendor, (m.get(f.vendor) ?? 0) + 1)
  return [...m.entries()].sort((a, b) => b[1] - a[1])
})
const rows = computed(() => {
  const kw = q.value.trim().toLowerCase()
  return (data.value?.fresh ?? []).filter((f) => (!vendor.value || f.vendor === vendor.value) && (!kw || f.model_code.includes(kw) || f.aliases.some((a) => a.includes(kw))))
})
function pickAllShown() {
  const s = new Set(picked.value)
  for (const r of rows.value) s.add(r.model_code)
  picked.value = [...s]
}

function caps(r: EnginePriceRow) {
  const out: string[] = []
  if (r.capabilities.tools) out.push('工具调用')
  if (r.capabilities.vision) out.push('图片输入')
  if (r.responses_only) out.push('仅 Responses 接口')
  return out
}
const usd = (v: string) => (v === '' ? '—' : `$${v}`)
const usdM = (v: number | null) => (v === null ? '—' : `$${+(v / 1_000_000).toFixed(4)}`)

function doImport() {
  if (!picked.value.length) return
  Modal.confirm({
    title: `收录 ${picked.value.length} 个模型`,
    content: `按价格表生成数据导入单：官方参考价 = 美元价 × 7.1，成本基准价 = 美元价，来源记为系统内置的模型价格表。只新增目录里没有的模型，不改已有模型。${admin.singleAdmin ? '提交后当场生效。' : '提交后须由另一位超管复核才生效。'}`,
    okText: '收录',
    onBeforeOk: async () => {
      saving.value = true
      try {
        const r = await importEnginePrices(picked.value)
        Message.success(r.status === 'approved' ? `已收录 ${r.models} 个模型` : `已提交收录 ${r.models} 个模型，待复核`)
        picked.value = []
        emit('imported')
        await load()
        return true
      } catch {
        return false
      } finally {
        saving.value = false
      }
    },
  })
}

const aliasSaving = ref('')
async function addAliases(code: string, aliases: string[]) {
  aliasSaving.value = code
  try {
    const page = await listModels({ q: code, page_size: 20 }, { silent: true })
    const m = (page.items ?? []).find((x) => x.model_code === code)
    if (!m) throw new Error('not found')
    await patchModel(code, { aliases: [...new Set([...m.aliases, ...aliases])], reason: `补模型价格表里的其他写法：${aliases.join('、')}` })
    Message.success(`已为 ${code} 补 ${aliases.length} 个别名`)
    emit('imported')
    await load()
  } catch {
    /* 已提示 */
  } finally {
    aliasSaving.value = ''
  }
}

/* ---- 成本基准价不一致：按价格表更新（逐个或批量；确认框列出旧值 → 新值） ---- */
const diffPicked = ref<string[]>([])
const diffSaving = ref(false)
const pickedDiffs = computed(() => (data.value?.price_diff ?? []).filter((d) => diffPicked.value.includes(d.model_code)))
function updateFromTable(list: EnginePriceDiff[]) {
  const items = list.map((d) => ({ d, changes: diffChanges(d) })).filter((x) => x.changes.length)
  if (!items.length || !data.value) return
  const version = data.value.engine_version
  Modal.confirm({
    title: items.length === 1 ? `按价格表更新 ${items[0].d.model_code}` : `按价格表更新 ${items.length} 个模型`,
    width: 560,
    content: () =>
      h('div', { style: 'max-height: 50vh; overflow: auto' }, [
        h('div', { style: 'font-size: 12px; color: var(--color-text-3); margin-bottom: 8px' }, '只改成本基准价（美元 / 百万 token），价格表没写的项保留原值；来源记为系统内置的模型价格表，日期为今天。官方参考价不变。'),
        ...items.map(({ d, changes }) =>
          h('div', { style: 'padding: 6px 0; border-top: 1px solid var(--color-border-2)' }, [
            h('div', { class: 'st-num', style: 'font-weight: 500' }, d.model_code),
            ...changes.map((c) => h('div', { class: 'st-num', style: 'font-size: 12px; color: var(--color-text-2)' }, `${c.label}：${c.from} → ${c.to}`)),
          ]),
        ),
      ]),
    okText: '确认更新',
    onBeforeOk: async () => {
      diffSaving.value = true
      const today = dayjs().format('YYYY-MM-DD')
      let ok = 0
      const failed: string[] = []
      try {
        for (const { d } of items) {
          try {
            await patchModel(d.model_code, costBasisPatch(d, version, today))
            ok++
          } catch {
            failed.push(d.model_code)
          }
        }
        if (ok) Message.success(`已更新 ${ok} 个模型的成本基准价`)
        if (failed.length) Message.error(`${failed.length} 个模型未更新：${failed.join('、')}`)
        diffPicked.value = diffPicked.value.filter((c) => failed.includes(c))
        if (ok) {
          emit('imported')
          await load()
        }
        return true
      } finally {
        diffSaving.value = false
      }
    },
  })
}
</script>

<template>
  <div>
    <a-alert type="info" class="ep-gap">
      数据来自系统内置的模型价格表<template v-if="data">（版本 v{{ data.engine_version }}）</template>，只含各家官方直供的对话模型。
      境内厂商多为国际站美元价，收录后可在「模型目录」改为国内官网价。成本基准价不一致的不会自动修改，可核对后「按价格表更新」。
    </a-alert>
    <a-alert v-if="loadError" type="error" class="ep-gap">{{ loadError }}<a-button size="mini" type="text" @click="load">重试</a-button></a-alert>

    <a-radio-group v-model="view" type="button" class="ep-gap">
      <a-radio value="fresh">待收录<TabCount :count="data?.fresh.length" /></a-radio>
      <a-radio value="aliases">已有模型补别名<TabCount :count="data?.alias_adds.length" /></a-radio>
      <a-radio value="diff">成本基准价不一致<TabCount :count="data?.price_diff.length" /></a-radio>
    </a-radio-group>

    <template v-if="view === 'fresh'">
      <div class="ep-bar">
        <a-select v-model="vendor" placeholder="全部厂商" allow-clear class="ep-vendor">
          <a-option v-for="[v, n] in vendors" :key="v" :value="v">{{ v }}（{{ n }}）</a-option>
        </a-select>
        <a-input-search v-model="q" placeholder="模型名或别名" allow-clear class="ep-q" />
        <a-button size="small" @click="pickAllShown">全选当前列表</a-button>
        <a-button size="small" :disabled="!picked.length" @click="picked = []">清空</a-button>
        <span class="ep-sub">已选 {{ picked.length }} 个</span>
        <a-tooltip :content="isSuper ? '' : '仅超管可收录'" :disabled="isSuper">
          <a-button type="primary" size="small" :disabled="!isSuper || !picked.length" :loading="saving" @click="doImport">收录所选</a-button>
        </a-tooltip>
      </div>
      <a-table v-model:selected-keys="picked" :data="rows" :loading="loading" row-key="model_code" size="small" :scroll="{ x: 1100 }"
        :row-selection="{ type: 'checkbox', showCheckedAll: true, onlyCurrent: false }" :pagination="{ pageSize: 50, showTotal: true }">
        <template #empty><EmptyState compact title="没有待收录的模型" description="价格表里的官方对话模型都已在目录里" /></template>
        <template #columns>
          <a-table-column title="模型代码" :width="240">
            <template #cell="{ record }">
              <span class="st-num">{{ record.model_code }}</span>
              <div class="ep-sub">{{ record.display_name }}</div>
            </template>
          </a-table-column>
          <a-table-column title="厂商" :width="110"><template #cell="{ record }">{{ record.vendor }}<div class="ep-sub">{{ record.origin === 'domestic' ? '境内' : '境外' }}</div></template></a-table-column>
          <a-table-column title="输入 / 输出（每百万 token）" :width="190" align="right"><template #cell="{ record }"><span class="st-num">{{ usd(record.usd_in) }} / {{ usd(record.usd_out) }}</span></template></a-table-column>
          <a-table-column title="缓存读 / 写" :width="150" align="right"><template #cell="{ record }"><span class="st-num">{{ usd(record.usd_cache_read) }} / {{ usd(record.usd_cache_write) }}</span></template></a-table-column>
          <a-table-column title="上下文 / 输出上限" :width="170" align="right"><template #cell="{ record }"><span class="st-num">{{ formatNumber(record.context_length) }} / {{ formatNumber(record.max_output_tokens) }}</span></template></a-table-column>
          <a-table-column title="能力" :width="170"><template #cell="{ record }"><a-tag v-for="c in caps(record)" :key="c" size="small" class="st-tag st-tag--gray ep-cap">{{ c }}</a-tag></template></a-table-column>
          <a-table-column title="别名">
            <template #cell="{ record }">
              <a-tooltip v-if="record.aliases.length" :content="record.aliases.join('、')"><span class="ep-sub">{{ record.aliases.length }} 个</span></a-tooltip>
              <span v-else class="ep-sub">—</span>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </template>

    <a-table v-else-if="view === 'aliases'" :data="data?.alias_adds ?? []" :loading="loading" row-key="model_code" size="small" :pagination="false">
      <template #empty><EmptyState compact title="没有要补的别名" /></template>
      <template #columns>
        <a-table-column title="目录模型" :width="240"><template #cell="{ record }"><span class="st-num">{{ record.model_code }}</span></template></a-table-column>
        <a-table-column title="要补的别名"><template #cell="{ record }"><span class="st-num">{{ record.aliases.join('、') }}</span></template></a-table-column>
        <a-table-column title="操作" :width="100">
          <template #cell="{ record }"><a-button type="text" size="small" :loading="aliasSaving === record.model_code" @click="addAliases(record.model_code, record.aliases)">补别名</a-button></template>
        </a-table-column>
      </template>
    </a-table>

    <template v-else>
      <div class="ep-bar">
        <span class="ep-sub">已选 {{ diffPicked.length }} 个</span>
        <a-button type="primary" size="small" :disabled="!pickedDiffs.length" :loading="diffSaving" @click="updateFromTable(pickedDiffs)">按价格表更新所选</a-button>
      </div>
    <a-table v-model:selected-keys="diffPicked" :data="data?.price_diff ?? []" :loading="loading" row-key="model_code" size="small" :pagination="false" :scroll="{ x: 1100 }"
      :row-selection="{ type: 'checkbox', showCheckedAll: true }">
      <template #empty><EmptyState compact title="成本基准价与价格表一致" /></template>
      <template #columns>
        <a-table-column title="目录模型" :width="220"><template #cell="{ record }"><span class="st-num">{{ record.model_code }}</span><div class="ep-sub">{{ record.source_key }}</div></template></a-table-column>
        <a-table-column v-for="(label, i) in ['输入', '输出', '缓存读', '缓存写']" :key="label" :title="`${label}（目录 → 价格表）`" align="right">
          <template #cell="{ record }">
            <span :class="['st-num', record.catalog_usd_micros[i] !== record.engine_usd_micros[i] && record.engine_usd_micros[i] !== null ? 'ep-diff' : '']">
              {{ usdM(record.catalog_usd_micros[i]) }} → {{ usdM(record.engine_usd_micros[i]) }}
            </span>
          </template>
        </a-table-column>
        <a-table-column title="操作" :width="130">
          <template #cell="{ record }"><a-button type="text" size="small" :disabled="diffSaving" @click="updateFromTable([record])">按价格表更新</a-button></template>
        </a-table-column>
      </template>
    </a-table>
    </template>
  </div>
</template>

<style scoped>
.ep-gap { margin-bottom: 12px; }
.ep-bar { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; margin-bottom: 12px; }
.ep-vendor { width: 180px; }
.ep-q { width: 220px; }
.ep-sub { color: var(--color-text-3); font-size: 12px; }
.ep-cap { margin: 0 4px 2px 0; }
.ep-diff { color: rgb(var(--warning-6)); font-weight: 500; }
</style>
