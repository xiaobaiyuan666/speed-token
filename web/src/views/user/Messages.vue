<script setup lang="ts">
/**
 * 消息中心（两个工作台共用）：站内信列表，按「买入 / 卖出 / 系统」筛选（
 * 资金类按关联单据归入买入或卖出，后端 `side` 口径）、只看未读；点击标为已读并跳到对应工作台的单据。
 * 从卖家中心铃铛进入时带 ?side=sell 预选「卖出」；旧参数 ?category=buy/sell/system 按同名口径处理。
 * 接口：GET /api/console/messages?side=、POST …/{id}/read、POST …/read-all?side=（server/internal/notify/messages.go）。
 * 已读后同步顶栏铃铛的未读数（session.setUnread，带 unread_by_side，卖家中心铃铛读 sell）。
 * 从没开通过卖出的用户（can_sell=false 且 sell_status=none）不显示「卖出」筛选；带 ?side=sell 的旧链接照旧可筛。
 */
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Message } from '@arco-design/web-vue'
import { IconRight } from '@arco-design/web-vue/es/icon'
import {
  MESSAGE_SIDE_LABEL,
  listMessages,
  markAllMessagesRead,
  markMessageRead,
  messageSide,
  type MessageSide,
  type SiteMessage,
} from '@/api/console/messages'
import EmptyState from '@/components/EmptyState.vue'
import PageHeader from '@/components/PageHeader.vue'
import { useSessionStore } from '@/stores/session'
import { neverSold } from '@/stores/workbench'
import { formatFromNow, formatTime } from '@/utils/format'
import { errMsg } from '@/views/public/Login/helpers'

const route = useRoute()
const router = useRouter()
const session = useSessionStore()

const SIDES: { key: '' | MessageSide; label: string }[] = [
  { key: '', label: '全部' },
  ...(['buy', 'sell', 'system'] as MessageSide[]).map((k) => ({ key: k, label: MESSAGE_SIDE_LABEL[k] })),
]
/** ?side=；兼容旧的 ?category=（buy/sell/system 同名，funds 不再单列，按全部处理） */
function initialSide(): '' | MessageSide {
  const raw = route.query.side ?? route.query.category
  return SIDES.find((c) => c.key && c.key === raw)?.key ?? ''
}

const q = reactive({
  side: initialSide(),
  unread: route.query.unread === 'true',
  page: 1,
  page_size: 20,
})
const loading = ref(false)
const loadFailed = ref(false)
const rows = ref<SiteMessage[]>([])
const total = ref(0)
/** 当前筛选口径下的未读数（全部时为总数） */
const unreadCount = computed(() => (q.side ? (session.unreadBySide?.[q.side] ?? session.unread) : session.unread))
const markingAll = ref(false)
/** 显示的筛选项：从没开通过卖出的用户去掉「卖出」（当前正筛着卖出时保留，免得选中项消失） */
const hideSell = computed(() => neverSold(session.account))
const visibleSides = computed(() => SIDES.filter((c) => c.key !== 'sell' || !hideSell.value || q.side === 'sell'))
const messages = computed(() => rows.value.map(m => ({
  m, target: resolveTarget(m),
  action: m.kind === 'repeat_quote' ? '复购检查' : m.kind === 'listing_delivery' ? '查看质量报告' : m.kind === 'demand_ready' ? '查看可回应求购' : m.kind === 'demand_offer' ? '查看需求' : m.kind === 'watch_supply' || m.kind === 'watch_price_drop' ? '查看报价' : '',
})))

let request: AbortController | undefined
onBeforeUnmount(() => request?.abort())
async function load() {
  request?.abort()
  request = new AbortController()
  const { signal } = request
  loading.value = true
  loadFailed.value = false
  try {
    const r = await listMessages(
      { page: q.page, page_size: q.page_size, side: q.side || undefined, unread: q.unread || undefined },
      { silent: true, signal },
    )
    if (signal.aborted) return
    rows.value = r?.items ?? []
    total.value = r?.total ?? 0
    session.setUnread(r?.unread_count ?? 0, r?.unread_by_side)
    // 当前页被删空（例如只看未读且全部已读）时回到上一页
    if (!rows.value.length && q.page > 1 && total.value > 0) {
      q.page = Math.max(1, Math.ceil(total.value / q.page_size))
      return load()
    }
  } catch (e) {
    if (signal.aborted) return
    loadFailed.value = true
    rows.value = []
    total.value = 0
    Message.error(errMsg(e, '消息加载失败'))
  } finally {
    if (!signal.aborted) loading.value = false
  }
}
onMounted(load)

watch(
  () => [q.side, q.unread] as const,
  () => {
    q.page = 1
    router.replace({ query: { ...route.query, category: undefined, side: q.side || undefined, unread: q.unread ? 'true' : undefined } })
    load()
  },
)

// 已在消息中心时再点卖家中心铃铛（?side=sell）：同步筛选
watch(
  () => route.query.side,
  () => {
    const s = initialSide()
    if (s !== q.side) q.side = s
  },
)

function onPage(p: number) {
  q.page = p
  load()
}
function onPageSize(s: number) {
  q.page_size = s
  q.page = 1
  load()
}

/** 收入转入类消息的后端 target 是 /wallet；卖出收入与转入记录已移到卖家中心「收入与结算」 */
const INCOME_KINDS = new Set(['income_transferred', 'income_transfer_manual'])

/**
 * 后端 target → 前端路由；无法识别的不跳转。后端使用 `/sell/new`、`/sell/assets/{asset_id}`，
 * 前两条改写只为兼容之前已发出的站内信（库里仍是旧地址）；后几条把移到卖家中心的页签改到新地址
 * （路由也有同样的重定向，这里先改写，悬停与跳转都直接是新地址）。
 */
function resolveTarget(m: Pick<SiteMessage, 'target' | 'kind'>): string | null {
  const t = m.target
  if (!t || !t.startsWith('/') || t.startsWith('//')) return null
  let path = t
  if (/^\/sell\/assets\/new\b/.test(path)) path = path.replace('/sell/assets/new', '/sell/new')
  else if (/^\/sell\/listings\/[^/?#]+/.test(path)) path = '/sell/listings'
  else if (/^\/buy\/disputes\?(.*&)?tab=received\b/.test(path)) {
    // 保留 ?id=dsp_… 等其余参数，进收到的争议后直接打开详情（与路由重定向一致）
    const u = new URL(path, 'http://local')
    u.searchParams.delete('tab')
    path = '/sell/disputes' + u.search
  }
  else if (INCOME_KINDS.has(m.kind) && /^\/wallet\b/.test(path)) path = '/sell/statements?tab=transfers'
  const r = router.resolve(path)
  if (!r.matched.length || r.matched.some((m) => m.path.includes('pathMatch'))) return null
  return path
}

async function markRead(m: SiteMessage) {
  if (m.read) return
  try {
    const r = await markMessageRead(m.id, { silent: true })
    m.read = true
    m.read_at = new Date().toISOString()
    if (r) session.setUnread(r.unread_count, r.unread_by_side)
    if (q.unread) {
      rows.value = rows.value.filter((x) => x.id !== m.id)
      total.value = Math.max(0, total.value - 1)
    }
  } catch {
    /* 标记失败不影响跳转 */
  }
}

async function open(m: SiteMessage, target: string | null) {
  await markRead(m)
  if (target) router.push(target)
}

async function readAll() {
  markingAll.value = true
  try {
    const r = await markAllMessagesRead(undefined, { silent: true }, q.side || undefined)
    session.setUnread(r?.unread_count ?? 0, r?.unread_by_side)
    Message.success(r?.updated ? `已将 ${r.updated} 条消息标为已读` : '暂无未读消息')
    load()
  } catch (e) {
    Message.error(errMsg(e, '操作失败'))
  } finally {
    markingAll.value = false
  }
}

const sideLabel = (m: SiteMessage) => MESSAGE_SIDE_LABEL[messageSide(m)]
const emptyTitle = computed(() => (q.unread ? '暂无未读消息' : q.side ? `暂无${MESSAGE_SIDE_LABEL[q.side]}类消息` : '暂无消息'))
</script>

<template>
  <div class="st-page">
    <PageHeader>
      <template #title-extra>
        <a-tag v-if="unreadCount" size="small" color="red">{{ unreadCount }} 条未读</a-tag>
      </template>
      <template #extra>
        <a-popconfirm
          :content="q.side ? `把「${MESSAGE_SIDE_LABEL[q.side]}」类的未读消息全部标为已读？` : '把全部未读消息标为已读？'"
          ok-text="全部已读"
          @ok="readAll"
        >
          <a-button :loading="markingAll" :disabled="!unreadCount">全部标为已读</a-button>
        </a-popconfirm>
      </template>
    </PageHeader>

    <div class="st-card msg">
      <div class="msg__bar">
        <a-radio-group v-model="q.side" type="button">
          <a-radio v-for="c in visibleSides" :key="c.key" :value="c.key">
            {{ c.label }}<span v-if="c.key && session.unreadBySide?.[c.key]" class="msg__cnt">{{ session.unreadBySide[c.key] }}</span>
          </a-radio>
        </a-radio-group>
        <a-checkbox v-model="q.unread">只看未读</a-checkbox>
      </div>

      <a-spin :loading="loading" style="width: 100%">
        <a-result v-if="loadFailed && !rows.length" status="error" title="消息加载失败">
          <template #extra><a-button type="primary" @click="load">重新加载</a-button></template>
        </a-result>
        <EmptyState v-else-if="!loading && !rows.length" :title="emptyTitle" />
        <ul v-else class="msg__list">
          <li v-for="{ m, target, action } in messages" :key="m.id" class="msg__item"
            :class="{ 'is-unread': !m.read, 'is-link': !!target, 'has-quote': action && !!target }" @click="open(m, target)">
            <span class="msg__dot" :aria-label="m.read ? '已读' : '未读'" />
            <div class="msg__main">
              <div class="msg__title">
                <a-tag size="small" class="msg__cat">{{ sideLabel(m) }}</a-tag>
                <span>{{ m.title }}</span>
              </div>
              <div class="msg__content">{{ m.content }}</div>
              <a v-if="action && target" class="msg__quote" :href="target"
                @click.stop.prevent="open(m, target)">{{ action }}</a>
            </div>
            <a-tooltip :content="formatTime(m.created_at)">
              <span class="msg__time">{{ formatFromNow(m.created_at) }}</span>
            </a-tooltip>
            <IconRight v-if="!action && target" class="msg__go" />
            <a-button v-else-if="!target && !m.read" type="text" size="mini" @click.stop="markRead(m)">标为已读</a-button>
          </li>
        </ul>
      </a-spin>

      <div v-if="total > q.page_size" class="msg__pager">
        <a-pagination
          :total="total"
          :current="q.page"
          :page-size="q.page_size"
          show-total
          show-page-size
          :page-size-options="[20, 50, 100]"
          @change="onPage"
          @page-size-change="onPageSize"
        />
      </div>
    </div>
  </div>
</template>

<style scoped>
.msg { padding: 18px 20px; }
.msg__bar { display: flex; align-items: center; justify-content: space-between; gap: 16px; margin-bottom: 12px; flex-wrap: wrap; }
.msg__list { list-style: none; margin: 0; padding: 0; }
.msg__item { display: flex; align-items: center; gap: 12px; padding: 14px 8px; border-bottom: 1px solid var(--st-table-line); cursor: default; }
.msg__item:last-child { border-bottom: 0; }
.msg__item.is-link { cursor: pointer; }
.msg__item:hover { background: var(--st-row-hover); }
.msg__dot { width: 8px; height: 8px; border-radius: 50%; flex: none; background: transparent; }
.msg__item.is-unread .msg__dot { background: var(--st-danger); }
.msg__main { flex: 1; min-width: 0; }
.msg__title { display: flex; align-items: center; gap: 8px; font-size: 14px; color: var(--st-text-2); }
.msg__title > span { overflow-wrap: anywhere; }
.msg__item.is-unread .msg__title { color: var(--st-text-1); font-weight: 600; }
.msg__cat { flex: none; font-weight: 400; }
.msg__cnt { margin-left: 4px; font-size: 12px; color: var(--st-danger); font-family: var(--st-mono); }
.msg__content { margin-top: 4px; font-size: 13px; color: var(--st-text-3); overflow: hidden; text-overflow: ellipsis; display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; }
.has-quote .msg__content { display: block; line-height: 1.6; overflow-wrap: anywhere; color: var(--st-text-2); }
.msg__quote { display: inline-block; margin-top: 6px; color: var(--st-primary-active); font-size: 13px; text-decoration: none; }
.msg__quote:hover { text-decoration: underline; }
.msg__time { flex: none; font-size: 12px; color: var(--st-text-3); width: 80px; text-align: right; }
.msg__go { flex: none; color: var(--st-text-4); }
.msg__pager { display: flex; justify-content: flex-end; margin-top: 16px; }
@media (max-width: 600px) {
  .msg { padding: 14px 12px; }
  .msg__bar :deep(.arco-radio-group) { display: flex; flex-wrap: wrap; }
  .msg__item { padding: 12px 0; gap: 6px 8px; }
  .msg__time { width: auto; }
  .has-quote { display: grid; grid-template-columns: 8px minmax(0, 1fr) auto; }
  .has-quote .msg__main { display: contents; }
  .has-quote :is(.msg__title, .msg__content) { grid-column: 2 / -1; margin-top: 0; }
  .msg__quote { grid-column: 2; justify-self: start; margin: 0; padding: 4px 0; }
}
</style>
