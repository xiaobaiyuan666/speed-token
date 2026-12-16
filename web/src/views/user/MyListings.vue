<script setup lang="ts">
/** 资产分组保留日常操作；暂停处理按挂牌分页，跨资产按到期顺序核对。 */
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { pickQuery, queryStr } from '@/utils/route-query'
import { Message, Modal } from '@arco-design/web-vue'
import CaseBanner from './SellCases/CaseBanner.vue'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import SourceTag from '@/components/SourceTag.vue'
import Money from '@/components/Money.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import CopyText from '@/components/CopyText.vue'
import Term from '@/components/Term.vue'
import EntryChooser from './SellEntry/EntryChooser.vue'
import EntryDropdown from './SellEntry/EntryDropdown.vue'
import type { AssetPlatformFields } from '@/api/console/sell-platforms'
import { getEligibility, type SellEligibility } from '@/api/console/sell-onboarding'
import {
  listAssets,
  listListings,
  pauseListing,
  resumeListing,
  pauseAsset,
  resumeAsset,
  type Asset,
  type AssetTab,
  type ListingStatusCode,
  type SellerListing,
} from '@/api/console/sell-listings'
import type { SourceTag as SourceTagCode } from '@/api/types'
import { formatFromNow, formatNumber, formatPercent, formatTime } from '@/utils/format'
import { formatOverheadDist, overheadTag, pendingBearerText } from '@/utils/overhead'
import { LISTING_STATUS } from '@/utils/status'
import { proxyText } from '@/utils/proxy'
import PriceChangeForm from './AssetDetail/PriceChangeForm.vue'
import SelfTestModal from './AssetDetail/SelfTestModal.vue'
import CapsModal from './AssetDetail/CapsModal.vue'
import CapBadges from '@/components/CapBadges.vue'
import { isEmbedLike, kindLabel, kindTagColor } from '@/utils/model-kind'
import type { CapsView } from '@/utils/caps'
import { pauseText, ppm, showErr, up } from './AssetDetail/sell-utils'
import { acceptState } from './MyListings/accept-state'
import { runResume } from './AssetDetail/resume-flow'
import { requestRecheck } from './AssetDetail/recheck'
import RecoveryList from './MyListings/RecoveryList.vue'
import PauseNoteModal from './AssetDetail/PauseNoteModal.vue'
import { useSellerTodosStore } from '@/stores/seller-todos'
import { useSessionStore } from '@/stores/session'
import { recoverySummary } from './MyListings/recovery-result'
import { recoveryGuide } from '@/utils/todo-view'
import { openContact } from '@/composables/contact'
import { priceToCap } from '@/api/console/sell-pricing'
const router = useRouter()
const session = useSessionStore()

const TABS: { key: AssetTab; label: string }[] = [
  { key: 'all', label: '全部资产' },
  { key: 'live', label: '有在售' },
  { key: 'reviewing', label: '审核中' },
  { key: 'attention', label: '需处理' },
  { key: 'draft', label: '草稿' },
]
const STATUS_OPTIONS = Object.entries(LISTING_STATUS).map(([k, v]) => ({ label: v.label, value: k.toLowerCase() }))

// 待办直达：地址栏 ?status=paused|rejected|…、?model=、?tab= 初始化筛选（如「挂牌被系统暂停」→ /sell/listings?status=paused）
const route = useRoute()
const tab = ref<AssetTab>(pickQuery(route.query.tab, ['all', 'live', 'reviewing', 'attention', 'draft'] as const, 'all'))
const paused = computed(() => route.query.status === 'paused')
const recovery = ref<InstanceType<typeof RecoveryList> | null>(null)
const qStatus = paused.value ? '' : queryStr(route.query.status).toUpperCase()
const filter = reactive<{ q: string; model: string; source: SourceTagCode | ''; status: ListingStatusCode | '' }>({
  q: queryStr(route.query.q),
  model: queryStr(route.query.model),
  source: '',
  status: qStatus in LISTING_STATUS ? (qStatus.toLowerCase() as ListingStatusCode) : '',
})
const applied = ref({ ...filter })
const page = reactive({ current: 1, pageSize: 20, total: 0 })

const loading = ref(false)
const loadError = ref('')
const assets = ref<Asset[]>([])
const tabCounts = ref<Partial<Record<AssetTab, number>>>({})
const listings = ref<SellerListing[]>([])
const expanded = ref<string[]>([])
const elig = ref<SellEligibility | null>(null)
const frozen = computed(() => session.sellFrozen || !!elig.value?.frozen)
const busy = ref<Record<string, boolean>>({})

const byAsset = computed(() => {
  const m: Record<string, SellerListing[]> = {}
  for (const l of listings.value) (m[l.asset_id] ??= []).push(l)
  return m
})
const hasStats = (l: SellerListing) => !!l.listed_at || !!l.stats_24h?.requests || !!l.stats_24h?.gross_amount_micros
const showStats = (assetId: string) => byAsset.value[assetId]?.some(hasStats)
const listingFilterOn = computed(() => !!(applied.value.model || applied.value.source || applied.value.status))
const rows = computed(() => (listingFilterOn.value ? assets.value.filter((a) => byAsset.value[a.id]?.length) : assets.value))
/**
 * 模型筛选的选项：页面只拉本页资产下的挂牌，选项要覆盖全部挂牌，所以第一次展开下拉时单独读一次（之后不再读）；
 * 读到之前先用本页挂牌里的模型，地址栏带 ?model= 时也放进去，保证选中项有名字。
 */
const allModels = ref<{ value: string; label: string }[] | null>(null)
let allModelsLoading = false
async function loadModelOptions() {
  if (allModels.value || allModelsLoading) return
  allModelsLoading = true
  try {
    const s = new Map<string, string>()
    for (let p = 1; p <= 10; p++) {
      const r = await listListings({ page: p, page_size: 100 }, { silent: true })
      for (const l of r.items) s.set(l.model_code, l.model_display_name || l.model_code)
      if (p * 100 >= r.total || r.items.length === 0) break
    }
    allModels.value = [...s].map(([value, label]) => ({ value, label }))
  } catch {
    /* 读不到就用本页的 */
  } finally {
    allModelsLoading = false
  }
}
const modelOptions = computed(() => {
  if (allModels.value) return allModels.value
  const s = new Map<string, string>()
  for (const l of listings.value) s.set(l.model_code, l.model_display_name || l.model_code)
  if (filter.model && !s.has(filter.model)) s.set(filter.model, filter.model)
  return [...s].map(([value, label]) => ({ value, label }))
})
const noAssetsAtAll = computed(() => !loading.value && !loadError.value && (tabCounts.value.all ?? 0) === 0)

/** 只拉本页资产下的挂牌（asset_ids），切页签、翻页、筛选都只读这一页 */
async function loadListings(assetIds: string[]): Promise<SellerListing[]> {
  if (!assetIds.length) return []
  const all: SellerListing[] = []
  for (let p = 1; p <= 10; p++) {
    const r = await listListings(
      {
        page: p,
        page_size: 100,
        asset_ids: assetIds.join(','),
        model: applied.value.model || undefined,
        source: applied.value.source || undefined,
        status: applied.value.status || undefined,
      },
      { silent: true },
    )
    all.push(...r.items)
    if (all.length >= r.total || r.items.length === 0) break
  }
  const keep = new Set(assetIds)
  return all.filter((l) => keep.has(l.asset_id))
}

/** 快速切页签、翻页时只认最后一次请求的结果 */
let loadSeq = 0
async function load() {
  const seq = ++loadSeq
  if (paused.value) {
    await recovery.value?.load()
    return
  }
  loading.value = true
  loadError.value = ''
  try {
    const r = await listAssets({ tab: tab.value, q: applied.value.q.trim() || undefined, page: page.current, page_size: page.pageSize }, { silent: true })
    const items = r.items ?? []
    const ls = await loadListings(items.map((a) => a.id))
    if (seq !== loadSeq) return
    assets.value = items
    listings.value = ls
    page.total = r.total
    tabCounts.value = r.tab_counts ?? {}
    expanded.value = items.map((a) => a.id)
  } catch (e) {
    if (seq !== loadSeq) return
    loadError.value = (e as Error).message || '加载失败'
    showErr(e)
  } finally {
    if (seq === loadSeq) loading.value = false
  }
}

watch(paused, (open) => {
  loadSeq++
  loading.value = false
  if (!open) {
    filter.status = ''
    search()
  }
})
onMounted(async () => {
  if (!paused.value) load()
  try {
    elig.value = await getEligibility()
  } catch {
    elig.value = null
  }
})

function onTab(k: unknown) {
  const selected = TABS.find((t) => t.key === k)
  if (!selected) return
  tab.value = selected.key
  search()
}
function search() {
  if (filter.status === 'paused') {
    void router.push({ path: '/sell/listings', query: { status: 'paused', model: filter.model || undefined, source: filter.source || undefined, q: filter.q.trim() || undefined } })
    return
  }
  applied.value = { ...filter }
  page.current = 1
  load()
}
function reset() {
  tab.value = 'all'
  Object.assign(filter, { q: '', model: '', source: '', status: '' })
  search()
}
function onPage(p: number) {
  page.current = p
  load()
}

/* ---------------- 资产行 ---------------- */
const COUNT_ORDER: ListingStatusCode[] = ['listed', 'pending_review', 'verifying', 'rejected', 'paused', 'draft', 'delisted']
const COUNT_LABEL: Record<string, string> = {
  listed: '在售',
  pending_review: '审核中',
  verifying: '验真中',
  rejected: '已驳回',
  paused: '已暂停',
  draft: '草稿',
  delisted: '已下架',
}
const COUNT_COLOR: Record<string, string> = {
  listed: 'green',
  pending_review: 'orange',
  verifying: 'orange',
  rejected: 'red',
  paused: 'gray',
  draft: 'gray',
  delisted: 'gray',
}
function counts(a: Asset) {
  return COUNT_ORDER.filter((k) => (a.listing_counts[k] ?? 0) > 0).map((k) => ({ k, n: a.listing_counts[k]!, label: COUNT_LABEL[k], color: COUNT_COLOR[k] }))
}
/** 只有草稿（或尚无挂牌）的资产 */
const isDraftAsset = (a: Asset) => Object.entries(a.listing_counts).every(([k, n]) => k === 'draft' || !n)
function systemPauseNote(a: Asset): string {
  const ls = (byAsset.value[a.id] ?? []).filter((l) => l.status === 'paused' && l.pause_reason && l.pause_reason !== 'seller')
  if (!ls.length) return ''
  return ls.map((l) => `${l.model_code}：${pauseText(l.pause_reason) || '已暂停'}`).join('；')
}

function goDetail(a: Asset) {
  router.push(`/sell/assets/${a.id}`)
}
function goEdit(a: Asset, step2 = false) {
  router.push({ path: `/sell/assets/${a.id}/edit`, query: step2 ? { step: '2' } : {} })
}

/** 上游平台导入的分组资产所属平台（资产 DTO 卖家侧追加的平台字段；非平台资产为 null） */
function platformOf(a: Asset): { id: string; name: string } | null {
  const p = a as Asset & AssetPlatformFields
  return p.platform_id ? { id: p.platform_id, name: p.platform_name || '平台详情' } : null
}

/* ---------------- 挂牌子表 ---------------- */
const QUALITY_TIER_TEXT: Record<string, string> = { normal: '正常', degraded: '降权', fallback: '备用' }
/** 接单状态（主状态一个，其余进悬停） */
const accept = (l: SellerListing) => acceptState(l, { pauseText, verifiedText: l.last_verified_at ? formatFromNow(l.last_verified_at) : undefined })
function acceptTip(l: SellerListing): string {
  const a = accept(l)
  const base = LISTING_STATUS[up(l.status) as keyof typeof LISTING_STATUS]?.label
  const lines = [...a.details]
  if (base && a.key !== 'accepting') lines.push(`挂牌状态：${base}${l.status === 'paused' && l.pause_reason ? ` · ${pauseText(l.pause_reason)}` : ''}`)
  return lines.join('；')
}
/** 流量档位的悬停说明（与质量报告「档位」同一口径） */
const TIER_HELP = '按近 1 小时成功率分配请求：正常照常分配，降权少分，备用只在其他挂牌都不可用时接收请求。点击查看质量报告。'
function tierText(l: SellerListing): string {
  if (l.status !== 'listed') return '—'
  const sr = ppm(l.metrics_1h.success_rate_ppm)
  // 档位由后端按报价表同一函数给出，前端不再自算阈值；老后端没这个字段时退回只看路由层级
  const base = QUALITY_TIER_TEXT[l.quality_tier ?? (l.route_tier === 'fallback' ? 'fallback' : 'normal')] ?? '正常'
  return sr === null ? base : `${base} · ${formatPercent(sr)}`
}

const priceOpen = ref<string | null>(null)
const selfTarget = ref<SellerListing | null>(null)
const selfVisible = ref(false)

function openSelfTest(l: SellerListing) {
  selfTarget.value = l
  selfVisible.value = true
}

/** 能力声明 */
const capsTarget = ref<SellerListing | null>(null)
const capsVisible = ref(false)
function openCaps(l: SellerListing) {
  capsTarget.value = l
  capsVisible.value = true
}
function onCapsSaved(id: string, caps: CapsView) {
  const l = listings.value.find((x) => x.id === id)
  if (l) l.capabilities = caps
}

function pause(l: SellerListing) {
  Modal.confirm({
    title: `暂停 ${l.model_code}？`,
    content: '暂停后该挂牌不再接收新请求，进行中的请求照常完成并计费。',
    okText: '暂停',
    onBeforeOk: async () => {
      try {
        await pauseListing(l.id, { silent: true })
        Message.success('已暂停')
        load()
        return true
      } catch (e) {
        showErr(e)
        return false
      }
    },
  })
}

// 恢复前先跑一次上游连通检测，通过才恢复、未通过保持暂停并提示原因
let resumeAlive = true
onBeforeUnmount(() => (resumeAlive = false))
async function resume(l: SellerListing) {
  if (busy.value[l.id]) return
  busy.value[l.id] = true
  const owner = session.account?.id
  const active = () => resumeAlive && owner === session.account?.id
  try {
    await runResume(() => resumeListing(l.id, { silent: true }), active)
  } catch (e) {
    if (active()) showErr(e)
  } finally {
    busy.value[l.id] = false
    if (active()) void load()
  }
}

/* ---------------- 暂停后怎么办 ---------------- */
const sellerTodos = useSellerTodosStore()
const noteTarget = ref<SellerListing | null>(null)
function guideOf(l: SellerListing) {
  return recoveryGuide(l, frozen.value)
}
async function retest(l: SellerListing) {
  if (busy.value[l.id]) return
  busy.value[l.id] = true
  const account = session.account?.id
  try {
    await requestRecheck(l, () => {
      void load()
      void sellerTodos.load(true)
    }, () => resumeAlive && account === session.account?.id && !frozen.value)
  } finally {
    busy.value[l.id] = false
  }
}
function doGuide(l: SellerListing) {
  const g = guideOf(l)
  if (g.action === 'retest') void retest(l)
  else if (g.action === 'resume') void resume(l)
  else if (g.action === 'explain') noteTarget.value = l
  else if (g.action === 'lower_price') {
    Modal.confirm({
      title: `调整挂牌价 · ${l.model_code}`,
      content: '将超限的价格降至当前上限，下一个整分钟生效。价格达标后自动恢复。',
      okText: '降到上限',
      onOk: () => toCap(l),
    })
  } else if (g.action === 'contact') openContact({ topic: 'listing_pause', objectRef: l.id })
  else if (g.action === 'reprice') void router.push({ path: `/sell/assets/${l.asset_id}`, query: { listing_id: l.id, tab: 'cost', action: 'reprice' } })
  else if (g.action === 'replace_key') void router.push({ path: `/sell/assets/${l.asset_id}`, query: { listing_id: l.id, tab: 'settings', action: 'replace_key' } })
}

/** 资产行「暂停全部 / 恢复全部」，结果汇总成功与没执行的原因 */
function bulkAsset(a: Asset, kind: 'pause' | 'resume') {
  const pause = kind === 'pause'
  Modal.confirm({
    title: pause ? `暂停「${a.name}」下全部在售挂牌？` : `恢复「${a.name}」下卖家暂停的挂牌？`,
    content: pause
      ? '暂停后这些挂牌立即停止接新请求，在途请求照常完成并计费。'
      : '仅恢复卖家暂停的挂牌，系统或平台暂停的不受影响；恢复前将检测上游连通性。',
    onBeforeOk: async () => {
      try {
        if (!pause) {
          // 先连通检测再恢复：弹窗先关，检测结果另行提示
          const r = await resumeAsset(a.id, { silent: true })
          if (r.skipped.length) Message.info(`${r.skipped.length} 个不能恢复：${[...new Set(r.skipped.map((x) => x.reason))].join('；')}`)
          void runResume(async () => r, () => resumeAlive)
            .catch(showErr)
            .then(() => {
              if (resumeAlive) void load()
            })
          return true
        }
        const r = await pauseAsset(a.id, { silent: true })
        const skip = r.skipped.length ? `，${r.skipped.length} 个没执行：${r.skipped.map((x) => x.reason).join('；')}` : ''
        Message.success(`已${pause ? '暂停' : '恢复'} ${r.affected.length} 个挂牌${skip}`)
        load()
        return true
      } catch (e) {
        showErr(e)
        return false
      }
    },
  })
}

/** 挂牌价高于限价上限 → 一键降到上限（下一个整分钟生效，价格回到上限以内后系统自动恢复） */
async function toCap(l: SellerListing) {
  busy.value[l.id] = true
  try {
    const r = await priceToCap(l.id, { silent: true })
    Message.success(`已降到上限，${formatTime(r.version.effective_from, 'HH:mm')} 生效；今天还能改价 ${r.changes_left} 次`)
    load()
  } catch (e) {
    showErr(e)
  } finally {
    busy.value[l.id] = false
  }
}

function onPriceDone() {
  priceOpen.value = null
  load()
}

</script>

<template>
  <div class="st-page">
    <PageHeader title="我的挂牌">
      <template #extra>
        <a-link v-if="paused" @click="router.push('/sell/listings')">返回全部挂牌</a-link>
        <a-link v-else-if="!noAssetsAtAll" @click="router.push('/sell/listings?status=paused')">暂停处理</a-link>
        <a-link v-if="!paused" @click="router.push('/sell/platforms')">上游平台</a-link>
        <EntryDropdown v-if="!noAssetsAtAll && !paused" :disabled="frozen" />
      </template>
    </PageHeader>

    <!-- 卖出能力冻结的红色横幅由卖家中心布局统一显示（UserLayout） -->
    <!-- 进行中的认定程序：申诉截止提示 -->
    <CaseBanner />

    <RecoveryList v-if="paused" ref="recovery" :busy="busy" :frozen="frozen" @act="doGuide" @retest="retest" />
    <EntryChooser v-else-if="noAssetsAtAll" full :disabled="frozen" />

    <div v-else class="st-card ml">
      <div class="ml__filter">
        <a-select :model-value="tab" aria-label="资产状态" @change="onTab">
          <a-option v-for="t in TABS" :key="t.key" :value="t.key">{{ tabCounts[t.key] ? `${t.label} (${tabCounts[t.key]})` : t.label }}</a-option>
        </a-select>
        <a-input v-model="filter.q" placeholder="资产名称或接口域名" allow-clear @press-enter="search" />
        <a-select v-model="filter.model" placeholder="模型" allow-clear allow-search :options="modelOptions" @popup-visible-change="(v: boolean) => v && loadModelOptions()" />
        <a-select v-model="filter.source" placeholder="来源" allow-clear>
          <a-option value="official">官方直连</a-option>
          <a-option value="relay">中转</a-option>
        </a-select>
        <a-select v-model="filter.status" placeholder="挂牌状态" allow-clear :options="STATUS_OPTIONS" />
        <a-button type="primary" @click="search">查询</a-button>
        <a-button @click="reset">重置</a-button>
      </div>

      <a-alert v-if="loadError" type="error" class="ml__err">加载失败：{{ loadError }} <a-link @click="load">重试</a-link></a-alert>

      <a-table
        row-key="id"
        :data="rows"
        :loading="loading"
        :pagination="page.total > page.pageSize ? { current: page.current, pageSize: page.pageSize, total: page.total } : false"
        :expandable="{ width: 36 }"
        v-model:expanded-keys="expanded"
        :bordered="{ cell: false }"
        :scroll="{ x: 1016 }"
        @page-change="onPage"
      >
        <template #columns>
          <a-table-column :width="152">
            <template #title><Term k="资产">资产名称</Term></template>
            <template #cell="{ record }">
              <a-link class="ml__name" @click="goDetail(record)">{{ record.name }}</a-link>
              <!-- 上游平台导入的分组资产链到所属上游平台 -->
              <div v-if="platformOf(record)" class="ml__sub">
                <Term k="上游平台" />：<router-link :to="`/sell/platforms/${platformOf(record)!.id}`">{{ platformOf(record)!.name }}</router-link>
              </div>
              <div v-if="systemPauseNote(record)" class="ml__sub is-danger">{{ systemPauseNote(record) }}</div>
              <div v-if="record.pending_change" class="ml__sub is-warn">接入配置变更验真中</div>
              <div v-if="record.proxy" class="ml__sub">经出站代理：<span class="st-num">{{ proxyText(record.proxy) }}</span></div>
            </template>
          </a-table-column>
          <a-table-column title="来源" :width="74"><template #cell="{ record }"><SourceTag :source="record.source_tag" /></template></a-table-column>
          <a-table-column title="接口地址" :width="150" :ellipsis="true" :tooltip="true">
            <template #cell="{ record }"><span class="st-num">{{ record.endpoint_vendor || record.base_host }}</span></template>
          </a-table-column>
          <a-table-column title="Key" :width="102"><template #cell="{ record }"><span class="st-num">{{ record.key_masked }}</span></template></a-table-column>
          <a-table-column :width="122">
            <template #title><Term k="挂牌" /></template>
            <template #cell="{ record }">
              <span v-if="!counts(record).length" class="ml__muted">还没有选模型</span>
              <a-tag v-for="c in counts(record)" :key="c.k" size="small" class="st-tag ml__cnt" :class="`st-tag--${c.color}`">{{ c.label }} {{ c.n }}</a-tag>
            </template>
          </a-table-column>
          <a-table-column title="24h 成交额" align="right" :width="117"><template #cell="{ record }"><Money :value="record.gross_24h_micros" /></template></a-table-column>
          <a-table-column title="更新时间" :width="113"><template #cell="{ record }">{{ formatTime(record.updated_at, 'MM-DD HH:mm') }}</template></a-table-column>
          <a-table-column title="操作" :width="150" fixed="right">
            <template #cell="{ record }">
              <a-space :size="4">
                <a-button v-if="isDraftAsset(record)" type="text" size="mini" :disabled="frozen" @click="goEdit(record)">继续编辑</a-button>
                <template v-else>
                  <a-button type="text" size="mini" :disabled="frozen" @click="goEdit(record, true)">添加模型</a-button>
                  <a-dropdown trigger="click">
                    <a-button type="text" size="mini" :disabled="frozen">批量<icon-down /></a-button>
                    <template #content>
                      <a-doption @click="bulkAsset(record, 'pause')">暂停全部在售</a-doption>
                      <a-doption @click="bulkAsset(record, 'resume')">恢复全部（仅卖家暂停的）</a-doption>
                    </template>
                  </a-dropdown>
                </template>
              </a-space>
            </template>
          </a-table-column>
        </template>

        <template #expand-row="{ record }">
          <div class="ml__sub-wrap">
            <div v-if="!(byAsset[record.id] ?? []).length" class="ml__muted ml__none">
              {{ listingFilterOn ? '没有符合筛选条件的挂牌' : '暂无挂牌' }}
            </div>
            <a-table v-else row-key="id" :data="byAsset[record.id]" :pagination="false" size="small" :bordered="false" class="ml__subtable" :scroll="{ x: showStats(record.id) ? 1006 : 876 }">
              <template #columns>
                <a-table-column title="模型" :width="196">
                  <template #cell="{ record: l }">
                    <div class="ml__model">
                      <span>{{ l.model_display_name || l.model_code }}</span>
                      <a-tag v-if="isEmbedLike(l.model_kind)" size="small" :color="kindTagColor(l.model_kind)">{{ kindLabel(l.model_kind) }}</a-tag>
                      <a-link v-if="l.capabilities && l.status !== 'delisted' && !frozen" size="small" @click="openCaps(l)">能力声明</a-link>
                    </div>
                    <div v-if="l.model_display_name && l.model_display_name !== l.model_code" class="ml__muted st-num">{{ l.model_code }}</div>
                    <div v-if="l.short_code" class="ml__muted">短码 <CopyText :text="l.short_code" /></div>
                    <router-link v-if="l.status === 'listed'" class="ml__tier" :to="{ path: '/hall/' + encodeURIComponent(l.model_code), query: { view: 'market' } }" target="_blank" rel="noopener">查看市场报价</router-link>
                    <CapBadges v-if="l.capabilities" :view="l.capabilities" with-unsupported />
                  </template>
                </a-table-column>
                <!-- 合并成一个「能否接单」主状态；挂牌状态码、验真、变更验真、档位说明放在悬停里（原「最近验真」列也并进来） -->
                <a-table-column title="接单状态" :width="140">
                  <template #cell="{ record: l }">
                    <a-tooltip :content="acceptTip(l)" :disabled="!acceptTip(l)" position="top">
                      <span class="ml__accept">
                        <a-tag size="small" class="st-tag" :class="`st-tag--${accept(l).color}`">{{ accept(l).label }}</a-tag>
                        <span v-if="accept(l).reason" class="ml__accept-reason">{{ accept(l).reason }}</span>
                        <icon-info-circle v-if="accept(l).details.length" class="ml__accept-i" />
                      </span>
                    </a-tooltip>
                    <div v-if="l.status === 'paused'" class="ml__guide">
                      {{ guideOf(l).text }}<span v-if="guideOf(l).next"> · {{ formatTime(guideOf(l).next, 'MM-DD HH:mm') }}</span>
                      <div v-if="l.recovery_result" class="ml__muted">{{ recoverySummary(l)?.text }}</div>
                      <div v-if="l.auto_retest?.delist_at" class="ml__muted">下架期限 {{ formatTime(l.auto_retest.delist_at, 'MM-DD HH:mm') }}</div>
                    </div>
                  </template>
                </a-table-column>
                <a-table-column title="输入 / 输出价" :width="150">
                  <template #cell="{ record: l }">
                    <template v-if="l.price">
                      <UnitPrice :value="l.price.price_in_micros_per_m" bare /> /
                      <span v-if="isEmbedLike(l.model_kind)" class="ml__muted">不计费</span><UnitPrice v-else :value="l.price.price_out_micros_per_m" bare />
                      <div v-if="l.status === 'listed' && l.is_market_min" class="ml__lowest">当前最低</div>
                      <div v-else-if="l.market_min" class="ml__mm">
                        在售最低 <UnitPrice :value="l.market_min.price_in_micros_per_m" bare /> / <UnitPrice :value="l.market_min.price_out_micros_per_m" bare />
                      </div>
                      <div v-if="l.scheduled_price" class="ml__mm">
                        待生效 <UnitPrice :value="l.scheduled_price.price_in_micros_per_m" bare /> / <UnitPrice :value="l.scheduled_price.price_out_micros_per_m" bare />
                      </div>
                    </template>
                    <span v-else class="ml__muted">未定价</span>
                  </template>
                </a-table-column>
                <a-table-column title="上游自带提示词" :width="132">
                  <template #cell="{ record: l }">
                    <a-tooltip :content="`平台实测 ${formatOverheadDist(l.overhead_min_tokens, l.overhead_tokens, l.overhead_unstable)}`">
                      <a-tag v-if="l.overhead_bearer === 'buyer'" size="small" class="st-tag st-tag--orange">买家承担</a-tag>
                      <a-tag v-else size="small" class="st-tag st-tag--green">纯净计费</a-tag>
                    </a-tooltip>
                    <div v-if="l.overhead_bearer === 'buyer' && l.overhead_tokens" class="ml__mm">{{ overheadTag('buyer', { min: l.overhead_min_tokens, max: l.overhead_tokens, unstable: l.overhead_unstable }, l.overhead_cost_micros, l.overhead_cost_max_micros) }}</div>
                    <div v-else-if="l.overhead_unstable" class="ml__mm">附加量不固定</div>
                    <div v-if="l.overhead_bearer_pending" class="ml__mm">{{ pendingBearerText(l.overhead_bearer_pending, l.overhead_bearer_effective_at) }}</div>
                  </template>
                </a-table-column>
                <!-- 原「近 1 小时」改名「流量档位」，悬停解释，点档位看质量报告 -->
                <a-table-column :width="98">
                  <template #title><Term k="流量档位" /></template>
                  <template #cell="{ record: l }">
                    <a-tooltip v-if="l.status === 'listed'" :content="TIER_HELP" position="top">
                      <router-link class="ml__tier" :to="{ path: '/sell/quality', query: { tab: 'overview', listing_id: l.id } }">{{ tierText(l) }}</router-link>
                    </a-tooltip>
                    <span v-else class="ml__muted">—</span>
                  </template>
                </a-table-column>
                <a-table-column v-if="showStats(record.id)" title="24h 请求 / 成交额" :width="130">
                  <template #cell="{ record: l }">
                    <template v-if="hasStats(l)">{{ formatNumber(l.stats_24h.requests) }} / <Money :value="l.stats_24h.gross_amount_micros" /></template>
                    <span v-else class="ml__muted">—</span>
                  </template>
                </a-table-column>
                <a-table-column title="操作" :width="160" fixed="right">
                  <template #cell="{ record: l }">
                    <a-space :size="2">
                      <template v-if="l.status === 'listed'">
                        <a-button type="text" size="mini" :disabled="frozen" @click="pause(l)">暂停</a-button>
                        <a-popover trigger="click" position="left" :popup-visible="priceOpen === l.id" @popup-visible-change="(v: boolean) => (priceOpen = v ? l.id : null)">
                          <a-button type="text" size="mini" :disabled="frozen">改价</a-button>
                          <template #content>
                            <PriceChangeForm v-if="priceOpen === l.id" :listing="l" @done="onPriceDone" @cancel="priceOpen = null" />
                          </template>
                        </a-popover>
                        <a-button type="text" size="mini" :disabled="frozen || l.engine_state !== 'active'" @click="openSelfTest(l)">自测</a-button>
                      </template>
                      <template v-else-if="l.status === 'paused' && guideOf(l).label">
                        <a-popover v-if="guideOf(l).action === 'lower_price'" trigger="click" position="left" :popup-visible="priceOpen === l.id" @popup-visible-change="(v: boolean) => (priceOpen = v ? l.id : null)">
                          <a-button type="primary" size="mini" :disabled="frozen">{{ guideOf(l).label }}</a-button>
                          <template #content>
                            <PriceChangeForm v-if="priceOpen === l.id" :listing="l" @done="onPriceDone" @cancel="priceOpen = null" />
                          </template>
                        </a-popover>
                        <a-button v-else type="primary" size="mini" :loading="busy[l.id]" @click="doGuide(l)">{{ guideOf(l).label }}</a-button>
                      </template>
                      <template v-else-if="l.status === 'draft' && !isDraftAsset(record)">
                        <a-button type="text" size="mini" :disabled="frozen" @click="goEdit(record)">继续编辑</a-button>
                      </template>
                      <a-button v-else type="text" size="mini" @click="goDetail(record)">详情</a-button>
                    </a-space>
                  </template>
                </a-table-column>
              </template>
            </a-table>
          </div>
        </template>
        <template #empty>
          <EmptyState compact :title="tab === 'all' && !applied.q ? '还没有挂牌' : '没有符合条件的资产'" />
        </template>
      </a-table>
    </div>

    <SelfTestModal v-model:visible="selfVisible" :listing="selfTarget" />
    <CapsModal v-model:visible="capsVisible" :listing="capsTarget" @saved="onCapsSaved" />
    <PauseNoteModal v-model="noteTarget" @done="load" />
  </div>
</template>

<style scoped>
.ml__filter { display: grid; grid-template-columns: 1fr 1.6fr 1.25fr .9fr 1fr auto auto; gap: 8px; margin-bottom: 12px; }
.ml__filter > * { min-width: 0; }
@media (max-width: 1150px) {
  .ml__filter { grid-template-columns: repeat(3, minmax(0, 1fr)) auto; }
  .ml__filter > :nth-child(2) { grid-column: span 2; }
}
@media (max-width: 767px) {
  .ml__filter { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .ml__filter > :nth-child(2) { grid-row: 1; }
}
.ml__err { margin-bottom: 12px; }
.ml__name { font-weight: 600; padding: 0; }
.ml__sub { font-size: 11px; margin-top: 2px; }
.ml__cnt { margin: 0 4px 2px 0; }
.ml__muted { color: var(--st-text-3); font-size: 12px; }
.ml__none { padding: 8px 0; }
.ml__sub-wrap { padding: 4px 0 4px 8px; background: var(--st-bg-page); }
/* 子表「操作」列固定在右侧：嵌套表格单元格默认透明，要给底色，否则滚动时下面的列会透出来 */
.ml__sub-wrap .ml__subtable.arco-table :deep(.arco-table-th.arco-table-col-fixed-right),
.ml__sub-wrap .ml__subtable.arco-table :deep(.arco-table-td.arco-table-col-fixed-right) { background: var(--st-bg-page); }
.ml__mm { font-size: 11px; color: var(--st-text-3); }
.ml__guide { font-size: 11px; color: var(--st-text-2); margin-top: 2px; line-height: 1.4; }
.ml__lowest { font-size: 11px; color: var(--st-success); }
.is-danger { color: var(--st-danger); }
.is-warn { color: var(--st-warning); }
.is-ok { color: var(--st-success); }
.ml__model { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 8px; }
.ml__model .arco-link { padding: 0; font-size: 12px; }
.ml__subtable :deep(.capb:empty) { display: none; }
.ml__accept { display: inline-flex; align-items: center; gap: 6px; flex-wrap: wrap; cursor: default; }
.ml__accept-reason { font-size: 12px; color: var(--st-text-2); }
.ml__accept-i { color: var(--st-text-4); font-size: 12px; }
.ml__tier { color: inherit; text-decoration: underline dotted var(--st-text-4); text-underline-offset: 3px; }
</style>
