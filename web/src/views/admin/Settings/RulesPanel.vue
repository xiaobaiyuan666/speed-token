<script setup lang="ts">
/**
 * 系统设置 › 业务规则（/admin/settings?tab=rules，仅超管）。
 * 约 165 项按业务分组（审核与准入、余额与充值、退款……）。顶部「常用」约 20 项（utils/settings-format.ts COMMON_SETTING_KEYS），
 * 其余分组默认折叠（搜索或筛选时展开命中的组）；金额按元、比例按 % 显示与填写；说明只留业务说明，键名、编号与完整原文收在每行的「高级信息」悬停里。
 * 修改写审计（原因只对资金门槛类、复核类必填）；标记为需复核的设置和资金门槛项修改后生成待复核单，由另一名超管复核后生效
 * （启用单管理员模式时保存即生效；遗留的待复核单发起人可以自己复核）。
 * 渠道、基本信息、审批开关分别在系统设置的其他分区（Settings.vue）；系统内置规则的处理情况在「运行监控 › 自动处理」。
 * 已收进侧栏「更多」的功能模块（平台采购、会计分录、银行文件，模块开关关着时；utils/settings-format.ts settingModule）的参数
 * 不再整组平铺，集中放到页底折叠区「收在『更多』中的模块参数」，参数仍然生效、可照常修改。单管理员模式下不显示「需复核」「自动化」标签（SettingRows.vue）。
 */
import { computed, nextTick, onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import { queryStr } from '@/utils/route-query'
import { OWN_PAGE_GROUPS, OWN_PAGE_KEYS } from '@/utils/settings-nav'
import EmptyState from '@/components/EmptyState.vue'
import { getSettings, listSettingChanges, reviewSettingChange, type SettingChange, type SettingGroup, type SystemSetting } from '@/api/admin/users'
import { useAdminSessionStore } from '@/stores/admin-session'
import { formatTime } from '@/utils/format'
import { fourEyesText, toastErr } from '../admin2/helpers'
import ReasonModal from '@/components/ReasonModal.vue'
import SettingEditModal from '../Users/SettingEditModal.vue'
import SettingRows from './SettingRows.vue'
import { cleanDescription, commonSettings, showSetting, splitByModule } from '@/utils/settings-format'

const session = useAdminSessionStore()
const items = ref<SystemSetting[]>([])
const groups = ref<SettingGroup[]>([])
const loading = ref(false)
const error = ref(false)
const keyword = ref('')
const group = ref('')
const changedOnly = ref(false)

/* 在「渠道」「基本信息」「审批与模块」页编辑的分组与设置项（OWN_PAGE_GROUPS / OWN_PAGE_KEYS）见 utils/settings-nav.ts，全局搜索的「设置项」同口径 */
async function load() {
  loading.value = true
  error.value = false
  try {
    const r = await getSettings()
    // 渠道、站点信息、审批与模块、基本信息各有专页编辑，这里不重复列出
    items.value = (r.items ?? []).filter((x) => !OWN_PAGE_GROUPS.has(x.group) && !OWN_PAGE_KEYS.has(x.key))
    groups.value = (r.groups ?? []).filter((g) => !OWN_PAGE_GROUPS.has(g.code))
  } catch {
    error.value = true
  } finally {
    loading.value = false
  }
}
const isChanged = (s: SystemSetting) => JSON.stringify(s.value) !== JSON.stringify(s.default_value)
const filtered = computed(() => {
  const kw = keyword.value.trim().toLowerCase()
  return items.value.filter(
    (s) =>
      (!group.value || s.group === group.value) &&
      (!changedOnly.value || isChanged(s)) &&
      (!kw || s.key.toLowerCase().includes(kw) || s.label.toLowerCase().includes(kw) || s.description.toLowerCase().includes(kw)),
  )
})
/** 按模块开关拆开：收在「更多」中的模块参数放页底折叠区 */
const split = computed(() => splitByModule(filtered.value, session.modules))
/** 按分组顺序排好，每组内中文名排序 */
const groupRows = (rows: SystemSetting[]) =>
  groups.value
    .map((g) => ({ ...g, rows: rows.filter((s) => s.group === g.code).sort((a, b) => a.label.localeCompare(b.label, 'zh-CN')) }))
    .filter((g) => g.rows.length)
const sections = computed(() => groupRows(split.value.shown))
const foldedSections = computed(() => groupRows(split.value.folded))
const foldedCount = computed(() => split.value.folded.length)
const FOLDED_KEY = '__folded_modules'
const filtering = computed(() => !!keyword.value.trim() || !!group.value || changedOnly.value)
/** 常用区：不筛选时显示在最上面 */
const allSplit = computed(() => splitByModule(items.value, session.modules))
const common = computed(() => commonSettings(allSplit.value.shown))
/** 展开的分组：默认全部折叠，筛选时展开命中的组 */
const openGroups = ref<string[]>([])
const activeGroups = computed({
  get: () => (filtering.value ? [...sections.value.map((g) => g.code), ...(foldedCount.value ? [FOLDED_KEY] : [])] : openGroups.value),
  set: (v: string[]) => {
    if (!filtering.value) openGroups.value = v
  },
})
const labelOf = (k: string) => byKey.value[k]?.label
const descOf = (s: SystemSetting) => cleanDescription(s.description, labelOf)
/** 分组下拉的计数与分组标题一致：只数正常显示的项，收起的模块参数另行注明 */
const groupOpts = computed(() =>
  groups.value.map((g) => {
    const shown = allSplit.value.shown.filter((s) => s.group === g.code).length
    const folded = allSplit.value.folded.filter((s) => s.group === g.code).length
    return { value: g.code, label: `${g.title}（${shown}${folded ? `，另 ${folded} 项收起` : ''}）` }
  }),
)

// ---- 修改 ----
const editVisible = ref(false)
const target = ref<SystemSetting | null>(null)
function openEdit(s: SystemSetting) {
  target.value = s
  editVisible.value = true
}
function onSaved(list: SystemSetting[]) {
  if (list.length) items.value = list
  loadChanges()
}

// ---- 待复核 ----
const changes = ref<SettingChange[]>([])
async function loadChanges() {
  try {
    const r = await listSettingChanges({ status: 'pending', page_size: 100 }, { silent: true })
    changes.value = r.items ?? []
  } catch {
    changes.value = []
  }
}
const byKey = computed(() => Object.fromEntries(items.value.map((s) => [s.key, s])))
const showChange = (key: string, v: unknown) => (byKey.value[key] ? showSetting(byKey.value[key], v) : JSON.stringify(v))
const reviewVisible = ref(false)
const reviewApprove = ref(true)
const reviewTarget = ref<SettingChange | null>(null)
function openReview(c: SettingChange, approve: boolean) {
  reviewTarget.value = c
  reviewApprove.value = approve
  reviewVisible.value = true
}
async function doReview(opinion: string) {
  if (!reviewTarget.value) return
  try {
    await reviewSettingChange(reviewTarget.value.id, { approve: reviewApprove.value, opinion: opinion || undefined }, { silent: true })
    Message.success(reviewApprove.value ? '复核通过，已生效' : '已驳回')
    load()
    loadChanges()
  } catch (e) {
    toastErr(e)
    throw e
  }
}

// ---- 地址栏 ?key= 直达某一项（展开所在分组、高亮、滚到眼前；&edit=1 直接打开修改），?group= 只看某一组 ----
const route = useRoute()
const focusKey = ref('')
let focusTimer: ReturnType<typeof setTimeout> | null = null
function applyFocus() {
  if (!items.value.length) return
  const key = queryStr(route.query.key)
  const grp = queryStr(route.query.group)
  if (key) {
    const s = byKey.value[key]
    focusKey.value = s ? key : ''
    if (!s) {
      Message.warning('未找到该设置项，可能已在其他分区编辑或已下线')
      return
    }
    keyword.value = ''
    group.value = ''
    changedOnly.value = false
    const code = allSplit.value.folded.some((x) => x.key === key) ? FOLDED_KEY : s.group
    if (!openGroups.value.includes(code)) openGroups.value = [...openGroups.value, code]
    // 等分组展开后再滚动（常用区里也有同一项时，滚到分组里那一行）
    void nextTick(() => {
      if (focusTimer) clearTimeout(focusTimer)
      focusTimer = setTimeout(() => {
        const rows = document.querySelectorAll('.sr-row--focus')
        rows[rows.length - 1]?.scrollIntoView({ block: 'center', behavior: 'smooth' })
      }, 300)
    })
    if (queryStr(route.query.edit) === '1' && !s.read_only) openEdit(s)
  } else if (grp && groups.value.some((g) => g.code === grp)) {
    focusKey.value = ''
    group.value = grp
  }
}
watch(
  () => [route.query.key, route.query.group, items.value.length > 0],
  (now, before) => {
    // 只在地址栏参数变化或首次加载完成时定位；保存后列表刷新不再重复弹修改框
    if (!before || now[0] !== before[0] || now[1] !== before[1] || (now[2] && !before[2])) applyFocus()
  },
)

onMounted(() => {
  load()
  loadChanges()
})
</script>

<template>
  <div>
    <a-alert v-if="changes.length" type="warning" class="se-pending">
      <div class="se-pending__title">待复核的设置修改 {{ changes.length }} 项</div>
      <div v-for="c in changes" :key="c.id" class="se-pending__row">
        <strong>{{ byKey[c.key]?.label ?? '设置项' }}</strong>：{{ showChange(c.key, c.old_value) }} → <strong>{{ showChange(c.key, c.new_value) }}</strong>
        <span class="se-sub">（<template v-if="!session.singleAdmin">{{ c.requested_by_name || '—' }} · </template>{{ formatTime(c.requested_at) }} · {{ c.reason }}）</span>
        <span v-if="session.blockedBySelf(c.requested_by)" class="se-sub">{{ fourEyesText('待其他超管复核', '待复核') }}</span>
        <a-space v-else :size="4">
          <a-button size="mini" type="primary" @click="openReview(c, true)">通过</a-button>
          <a-button size="mini" status="danger" @click="openReview(c, false)">驳回</a-button>
        </a-space>
      </div>
    </a-alert>

    <div>
      <div class="se-bar">
        <a-select v-model="group" :options="groupOpts" allow-clear placeholder="全部分组" style="width: 220px" />
        <a-input-search v-model="keyword" allow-clear placeholder="按名称或说明搜索" style="width: 260px" />
        <a-checkbox v-model="changedOnly">只看改过默认值的</a-checkbox>
        <span class="se-grow" />
        <a-button @click="load">刷新</a-button>
      </div>
      <div v-if="loading && !items.length" class="se-loading"><a-spin /></div>
      <EmptyState v-else-if="error" title="加载失败"><a-button @click="load">重试</a-button></EmptyState>
      <EmptyState v-else-if="!sections.length && !foldedCount" title="没有符合条件的设置项" compact />
      <template v-else>
        <section v-if="!filtering && common.length" class="se-group">
          <div class="st-section-title">常用 <span class="se-sub">{{ common.length }} 项</span></div>
          <SettingRows :rows="common" :desc-of="descOf" :is-changed="isChanged" :focus-key="focusKey" @edit="openEdit" />
        </section>
        <a-collapse v-model:active-key="activeGroups" :bordered="false" class="se-collapse">
          <a-collapse-item v-for="g in sections" :key="g.code">
            <template #header><span class="se-group-title">{{ g.title }}</span> <span class="se-sub">{{ g.rows.length }} 项</span></template>
            <SettingRows :rows="g.rows" :desc-of="descOf" :is-changed="isChanged" :focus-key="focusKey" @edit="openEdit" />
          </a-collapse-item>
          <a-collapse-item v-if="foldedCount" :key="FOLDED_KEY" class="se-folded">
            <template #header>
              <span class="se-group-title">收在「更多」中的模块参数</span> <span class="se-sub">{{ foldedCount }} 项 · 仍然生效，仅收起显示</span>
            </template>
            <div class="se-folded__hint">这些功能模块在「审批与模块」中未打开，侧栏收在「更多」里；参数照常生效，可在这里修改。打开模块后参数回到各自分组。</div>
            <section v-for="g in foldedSections" :key="g.code" class="se-folded__group">
              <div class="se-folded__title">{{ g.title }} <span class="se-sub">{{ g.rows.length }} 项</span></div>
              <SettingRows :rows="g.rows" :desc-of="descOf" :is-changed="isChanged" :focus-key="focusKey" @edit="openEdit" />
            </section>
          </a-collapse-item>
        </a-collapse>
      </template>
    </div>

    <SettingEditModal v-model:visible="editVisible" :setting="target" @saved="onSaved" />
    <ReasonModal
      v-model:visible="reviewVisible"
      :title="reviewApprove ? '复核通过设置修改' : '驳回设置修改'"
      label="复核意见"
      :required="!reviewApprove"
      :submit="doReview"
      :danger="!reviewApprove"
      :ok-text="reviewApprove ? '通过' : '驳回'"
    />
  </div>
</template>

<style scoped>
.se-pending { margin-bottom: 12px; }
.se-pending__title { font-weight: 600; margin-bottom: 4px; }
.se-pending__row { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; margin: 4px 0; }
.se-bar { display: flex; align-items: center; flex-wrap: wrap; margin-bottom: 12px; gap: 8px; }
.se-grow { flex: 1; }
.se-loading { padding: 40px; text-align: center; }
.se-group { margin-bottom: 20px; }
.se-collapse :deep(.arco-collapse-item-content) { padding: 0 0 12px; background: transparent; }
.se-group-title { font-weight: 600; }
.se-sub { font-size: 12px; color: var(--st-text-3); font-weight: normal; }
.se-folded { margin-top: 12px; border-top: 1px dashed var(--st-border); }
.se-folded__hint { font-size: 12px; color: var(--st-text-3); margin: 4px 0 12px; }
.se-folded__group { margin-bottom: 16px; }
.se-folded__title { font-weight: 600; font-size: 13px; margin-bottom: 6px; }
</style>
