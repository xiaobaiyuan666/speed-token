<script setup lang="ts">
/**
 * 上游平台（/admin/upstream-platforms，仅超管）。
 * 平台自己（平台自营、托管账号）名下的上游货源，只读：平台 → 分组 → 挂牌 的余额、生效倍率、成本、售价、净利润率、待确认项与最近读取失败。
 * 改价、加分组、确认降幅这些写操作仍在卖家中心：点「进入托管账号处理」到托管账号页输入两步验证码进入（保留的安全措施，不绕过）。
 * 待办「上游待确认」落到本页的待确认区（?focus=pending）；铃铛「上游平台」类通知也指向本页。
 * 待办「自营挂牌暂停」落到本页的暂停区（?focus=paused），可直接「重新验真」「解除暂停」（不用进托管账号）；
 *   每个挂牌加近 7 天实际经营（买家支付、估算上游成本、附加提示词成本、毛利）。
 * 第三方卖家的上游成本不在这里（只给卖家本人看）。
 */
import { computed, nextTick, onMounted, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import ReasonModal from '@/components/ReasonModal.vue'
import { triggerVerification, unpauseListing } from '@/api/admin/reviews'
import { PAUSE_REASON } from '@/utils/status'
import { toastErr } from './admin2/helpers'
import { useRoute, useRouter } from 'vue-router'
import PageHeader from '@/components/PageHeader.vue'
import EmptyState from '@/components/EmptyState.vue'
import StatusTag from '@/components/StatusTag.vue'
import { getAdminUpstream, type AdminUpstreamResp } from '@/api/admin/upstream'
import { formatNumber, formatTime } from '@/utils/format'
import { usdNanoText } from '@/views/user/PlatformImport/import-utils'
import { PLATFORM_STATUS, SYNC_MODE_TEXT } from '@/views/user/PlatformDetail/platform-utils'
import { up } from './Reviews/helpers'
import { successPct } from '@/utils/trust'
import { lastVerifyText, managedEnterTarget, marginText, multText, pausedForText, PENDING_KIND_TEXT, perMText, retestStateText, syncFailText, yuanText } from './UpstreamPlatforms/view'
import { statusProblems } from './Workbench/status'

const route = useRoute()
const router = useRouter()
const data = ref<AdminUpstreamResp | null>(null)
const loading = ref(false)
const error = ref(false)

async function load() {
  loading.value = true
  error.value = false
  try {
    data.value = await getAdminUpstream({ silent: true })
  } catch {
    error.value = true
  } finally {
    loading.value = false
  }
}

const status = computed(() => data.value?.status)
/** 待确认表的行键：分组级的用分组 ID，挂牌级的用挂牌 ID */
const pendingRows = computed(() => (data.value?.pending ?? []).map((p) => ({ ...p, key: `${p.kind}:${p.listing_id ?? p.asset_id}` })))
const problems = computed(() => (status.value ? statusProblems(status.value) : ''))
/** 「进入托管账号处理」默认进第一个托管账号（通常只有平台自营一个） */
const firstSeller = computed(() => data.value?.platforms.find((p) => p.managed)?.seller_id ?? data.value?.platforms[0]?.seller_id ?? '')
const sellerOf = (platformID: string) => data.value?.platforms.find((p) => p.platform.id === platformID)?.seller_id ?? firstSeller.value
function enterManaged(sellerID: string) {
  void router.push(sellerID ? managedEnterTarget(sellerID) : '/admin/managed-accounts')
}

/* 暂停中的自营挂牌——重新验真（全量，通过即按原规则恢复）、解除暂停（必填原因） */
const pausedReason = (r: string) => PAUSE_REASON[r as keyof typeof PAUSE_REASON] ?? '系统暂停'
const busy = ref<Record<string, boolean>>({})
async function retest(id: string) {
  busy.value[id] = true
  try {
    await triggerVerification({ listing_id: id, scope: 'full', note: '管理端自营挂牌值守：重新验真' })
    Message.success('已发起重新验真，约 1～3 分钟出结果；通过即自动恢复上架')
    await load()
  } catch (e) {
    toastErr(e)
  } finally {
    busy.value[id] = false
  }
}
const unpauseVisible = ref(false)
const unpauseID = ref('')
function openUnpause(id: string) {
  unpauseID.value = id
  unpauseVisible.value = true
}
async function doUnpause(reason: string) {
  try {
    await unpauseListing(unpauseID.value, { reason })
    Message.success('已解除暂停')
    await load()
  } catch (e) {
    toastErr(e)
    throw e
  }
}

onMounted(async () => {
  await load()
  const focus = route.query.focus === 'pending' ? 'up-pending' : route.query.focus === 'paused' ? 'up-paused' : ''
  if (focus) {
    await nextTick()
    document.getElementById(focus)?.scrollIntoView({ behavior: 'smooth', block: 'start' })
  }
})
</script>

<template>
  <div class="st-page">
    <PageHeader title="上游平台" description="平台自营与托管账号名下的上游货源（只读）。改价、新增分组、确认降幅等操作请进入托管账号处理（需两步验证）。">
      <template #extra>
        <a-button @click="load">刷新</a-button>
        <a-button type="primary" @click="enterManaged(firstSeller)">进入托管账号处理</a-button>
      </template>
    </PageHeader>

    <EmptyState v-if="error" title="加载失败"><a-button @click="load">重试</a-button></EmptyState>
    <div v-else-if="loading && !data" class="up-loading"><a-spin /></div>
    <template v-else-if="data">
      <div class="up-stats">
        <div class="st-stat-card">
          <div class="st-stat-card__label">上游平台</div>
          <div class="st-stat-card__value">{{ formatNumber(data.status.platforms) }}</div>
          <div class="st-stat-card__foot">分组 {{ formatNumber(data.status.groups) }} · 在售挂牌 {{ formatNumber(data.status.listed_total) }}</div>
        </div>
        <div class="st-stat-card" :class="{ 'up-warn': data.status.pending }">
          <div class="st-stat-card__label">待确认</div>
          <div class="st-stat-card__value">{{ formatNumber(data.status.pending) }}</div>
          <div class="st-stat-card__foot">降幅异常 {{ data.status.anomaly }} · 改价待确认 {{ data.status.need_seller }}</div>
        </div>
        <div class="st-stat-card" :class="{ 'up-bad': data.status.sync_failed }">
          <div class="st-stat-card__label">读取失败</div>
          <div class="st-stat-card__value">{{ formatNumber(data.status.sync_failed) }}</div>
          <div class="st-stat-card__foot">最近一次读取上游倍率失败的分组</div>
        </div>
        <!-- 余额不足与亏损暂停分两张卡，红框只跟随余额不足 -->
        <div class="st-stat-card" :class="{ 'up-bad': data.status.low_balance }">
          <div class="st-stat-card__label">余额不足</div>
          <div class="st-stat-card__value">{{ formatNumber(data.status.low_balance) }}</div>
          <div class="st-stat-card__foot">余额低于提醒线的上游平台</div>
        </div>
        <div class="st-stat-card" :class="{ 'up-warn': data.status.loss_paused }">
          <div class="st-stat-card__label">亏损暂停</div>
          <div class="st-stat-card__value">{{ formatNumber(data.status.loss_paused) }}</div>
          <div class="st-stat-card__foot">成本高于净收入已暂停的挂牌</div>
        </div>
      </div>
      <a-alert v-if="problems" type="warning" class="up-alert">{{ problems }}。处理请进入托管账号，在「我的挂牌 › 上游平台」中操作。</a-alert>

      <!-- 暂停中的自营挂牌（待办「自营挂牌暂停」落到这里） -->
      <div id="up-paused" class="st-card up-card" :class="{ 'up-bad': data.paused.length }">
        <div class="st-section-title">暂停中的挂牌<span class="up-muted">（{{ data.paused.length }}）</span></div>
        <EmptyState v-if="!data.paused.length" compact title="没有暂停中的挂牌" />
        <template v-else>
          <div class="up-muted">系统暂停的挂牌会按 30 分钟、2 小时、6 小时、24 小时自动重测，通过即恢复；已停止自动重测或转人工的需要在这里处理。暂停满 30 天自动下架。</div>
          <a-table :data="data.paused" :pagination="false" row-key="listing_id" size="small" :scroll="{ x: 980 }">
            <template #columns>
              <a-table-column title="平台 · 分组" :width="170"><template #cell="{ record }">{{ [record.platform_name, record.group_name].filter(Boolean).join(' · ') }}</template></a-table-column>
              <a-table-column title="模型" :width="130"><template #cell="{ record }"><span class="st-num">{{ record.model_code }}</span></template></a-table-column>
              <a-table-column title="暂停原因" :width="170">
                <template #cell="{ record }">
                  {{ pausedReason(record.pause_reason) }}
                  <div class="up-muted">已暂停 {{ pausedForText(record.paused_at) }}</div>
                </template>
              </a-table-column>
              <a-table-column title="自动重测" :width="200">
                <template #cell="{ record }">
                  <span :class="{ 'up-red': !record.last_running && (record.retest_human_reason || !record.retest_next_at) }">{{ retestStateText(record, (t) => formatTime(t, 'MM-DD HH:mm')) }}</span>
                </template>
              </a-table-column>
              <a-table-column title="最近验真" :width="140">
                <template #cell="{ record }">
                  {{ lastVerifyText(record) }}
                  <div v-if="record.last_finished_at" class="up-muted">{{ formatTime(record.last_finished_at, 'MM-DD HH:mm') }}</div>
                </template>
              </a-table-column>
              <a-table-column title="操作" :width="160" fixed="right">
                <template #cell="{ record }">
                  <a-space :size="4">
                    <a-button size="mini" type="primary" :loading="busy[record.listing_id]" :disabled="record.last_running" @click="retest(record.listing_id)">重新验真</a-button>
                    <a-button size="mini" @click="openUnpause(record.listing_id)">解除暂停</a-button>
                  </a-space>
                </template>
              </a-table-column>
            </template>
          </a-table>
        </template>
      </div>

      <!-- 待确认（待办「上游待确认」落到这里） -->
      <div id="up-pending" class="st-card up-card">
        <div class="st-section-title">待确认<span class="up-muted">（{{ data.pending.length }}）</span></div>
        <EmptyState v-if="!data.pending.length" compact title="暂无待确认事项" />
        <a-table v-else :data="pendingRows" :pagination="false" row-key="key" size="small" :scroll="{ x: 900 }">
          <template #columns>
            <a-table-column title="类型" :width="130">
              <template #cell="{ record }"><a-tag size="small" class="st-tag st-tag--orange">{{ PENDING_KIND_TEXT[record.kind as 'anomaly'] }}</a-tag></template>
            </a-table-column>
            <a-table-column title="平台 · 分组" :width="200"><template #cell="{ record }">{{ record.platform_name }} · {{ record.group_name }}</template></a-table-column>
            <a-table-column title="模型" :width="160"><template #cell="{ record }">{{ record.model_code ?? '—' }}</template></a-table-column>
            <a-table-column title="说明"><template #cell="{ record }"><span class="up-muted">{{ record.note }}</span></template></a-table-column>
            <a-table-column title="时间" :width="140"><template #cell="{ record }">{{ formatTime(record.at, 'MM-DD HH:mm') }}</template></a-table-column>
            <a-table-column title="" :width="150" align="right">
              <template #cell="{ record }"><a-button size="mini" type="primary" @click="enterManaged(sellerOf(record.platform_id))">进入托管账号处理</a-button></template>
            </a-table-column>
          </template>
        </a-table>
      </div>

      <EmptyState
        v-if="!data.platforms.length"
        title="还没有上游平台"
        description="平台自营账号还没有导入上游平台。进入托管账号，在「我的挂牌 › 上游平台」中导入。"
      />
      <div v-for="p in data.platforms" :key="p.platform.id" class="st-card up-card">
        <div class="up-head">
          <div>
            <span class="up-name">{{ p.platform.name }}</span>
            <a-tag size="small" :class="`st-tag st-tag--${PLATFORM_STATUS[p.platform.status].color}`">{{ PLATFORM_STATUS[p.platform.status].label }}</a-tag>
            <span class="up-muted">{{ p.platform.base_host }} · {{ p.seller_name }}</span>
          </div>
          <a-button size="small" @click="enterManaged(p.seller_id)">进入托管账号处理</a-button>
        </div>
        <div class="up-meta">
          <span>
            余额
            <template v-if="p.balance.state === 'ok'">
              <b class="st-num" :class="{ 'up-red': p.balance.alert_usd_nano !== null && (p.balance.usd_nano ?? 0) < p.balance.alert_usd_nano }">{{ usdNanoText(p.balance.usd_nano) }}</b>
              <span v-if="p.balance.hours_left !== null" class="up-muted">（预计可用约 {{ p.balance.hours_left }} 小时）</span>
            </template>
            <template v-else>{{ p.balance.state === 'unlimited' ? '不限额' : '未知' }}</template>
          </span>
          <span>提醒线 {{ p.balance.alert_usd_nano !== null ? usdNanoText(p.balance.alert_usd_nano) : '未设置' }}</span>
          <span>充值汇率 {{ p.platform.recharge_fx }}</span>
          <span>加价 {{ p.platform.markup_percent }}%</span>
          <span>成本同步 {{ SYNC_MODE_TEXT[p.platform.sync_mode] }}</span>
          <span>近 24 小时 {{ formatNumber(p.summary.orders_24h) }} 次调用 · 成功率 {{ successPct(p.summary.success_rate_24h_ppm) }}</span>
          <span v-if="p.balance.checked_at" class="up-muted">余额读取于 {{ formatTime(p.balance.checked_at, 'MM-DD HH:mm') }}</span>
        </div>
        <EmptyState v-if="!p.groups.length" compact title="该平台还没有分组" />
        <div v-for="g in p.groups" :key="g.asset_id" class="up-group">
          <div class="up-group__head">
            <span class="up-group__name">{{ g.group_name }}</span>
            <span>生效倍率 <b class="st-num">{{ multText(g.mult.effective_ppm) }}</b></span>
            <span class="up-muted">加价 {{ (g.markup_ppm / 10_000).toFixed(1) }}%</span>
            <span class="up-muted">在售 {{ g.listings.listed }} · 暂停 {{ g.listings.paused }}</span>
            <span v-if="g.min_margin_ppm !== null" :class="{ 'up-red': g.loss }">最低净利润率 {{ marginText(g.min_margin_ppm) }}</span>
            <a-tag v-if="g.anomaly_change_id" size="small" class="st-tag st-tag--orange">降幅异常待确认</a-tag>
            <a-tooltip v-if="g.sync_failure" :content="`上次成功读取：${g.sync_failure.last_ok_at ? formatTime(g.sync_failure.last_ok_at) : '无'}；下次读取：${g.sync_failure.next_at ? formatTime(g.sync_failure.next_at) : '—'}`">
              <a-tag size="small" class="st-tag st-tag--red">最近读取失败：{{ syncFailText(g.sync_failure.state) }}</a-tag>
            </a-tooltip>
          </div>
          <a-table :data="g.cost_listings" :pagination="false" row-key="listing_id" size="small" :scroll="{ x: 1090 }">
            <template #empty><EmptyState compact title="暂无挂牌" /></template>
            <template #columns>
              <a-table-column title="模型" :width="190">
                <template #cell="{ record }">{{ record.model_code }}<span v-if="record.short_code" class="up-muted st-num"> @{{ record.short_code }}</span></template>
              </a-table-column>
              <a-table-column title="状态" :width="100"><template #cell="{ record }"><StatusTag kind="listing" :value="up(record.status)" /></template></a-table-column>
              <a-table-column title="成本（输入 / 输出，每百万 token）" :width="200">
                <template #cell="{ record }"><span class="st-num">{{ perMText(record.cost?.in) }} / {{ perMText(record.cost?.out) }}</span></template>
              </a-table-column>
              <a-table-column title="售价（输入 / 输出）" :width="180">
                <template #cell="{ record }">
                  <span class="st-num">{{ perMText(record.current?.price_in_micros_per_m) }} / {{ perMText(record.current?.price_out_micros_per_m) }}</span>
                </template>
              </a-table-column>
              <a-table-column title="净利润率" :width="100" align="right">
                <template #cell="{ record }">
                  <a-tooltip content="按近 24 小时用量加权、扣除服务费后的净利润率">
                    <span class="st-num" :class="{ 'up-red': record.loss?.alert }">{{ marginText(record.margin_ppm) }}</span>
                  </a-tooltip>
                </template>
              </a-table-column>
              <a-table-column title="跟随上游" :width="90"><template #cell="{ record }">{{ record.follow ? '是' : '否' }}</template></a-table-column>
              <!-- 近 7 天实际经营（成本为估算） -->
              <a-table-column :width="230" align="right">
                <template #title>
                  <a-tooltip content="近 7 天已计费调用：买家支付 − 估算上游成本（按当前成本单价乘用量；附加提示词按输入成本计）。上游实际账单以上游为准。">
                    <span>近 7 天毛利（估算）</span>
                  </a-tooltip>
                </template>
                <template #cell="{ record }">
                  <template v-if="record.realized_7d">
                    <span class="st-num" :class="{ 'up-red': (record.realized_7d.margin_micros ?? 0) < 0 }">
                      {{ yuanText(record.realized_7d.margin_micros) }}<template v-if="record.realized_7d.margin_ppm !== null">（{{ marginText(record.realized_7d.margin_ppm) }}）</template>
                    </span>
                    <div class="up-muted">
                      {{ formatNumber(record.realized_7d.requests) }} 次 · 收入 {{ yuanText(record.realized_7d.revenue_micros) }} · 成本 {{ yuanText(record.realized_7d.cost_micros) }}
                      <template v-if="record.realized_7d.overhead_cost_micros">（附加提示词 {{ yuanText(record.realized_7d.overhead_cost_micros) }}）</template>
                    </div>
                  </template>
                  <span v-else class="up-muted">近 7 天无调用</span>
                </template>
              </a-table-column>
            </template>
          </a-table>
        </div>
      </div>
    </template>
    <ReasonModal v-model:visible="unpauseVisible" title="解除暂停" tip="解除后挂牌立即恢复接单；附加提示词变大的暂停按最近一次实测认可新的附加量。建议先重新验真，通过会自动恢复。" ok-text="解除暂停" :submit="doUnpause" />
  </div>
</template>

<style scoped>
.up-loading { display: flex; justify-content: center; padding: 48px 0; }
.up-stats { display: grid; grid-template-columns: repeat(5, minmax(0, 1fr)); gap: 16px; }
.up-warn { border-color: var(--st-warning, #ff7d00); }
.up-bad { border-color: var(--st-danger, #f53f3f); }
.up-alert { margin: 0; }
.up-card { padding: 16px; contain: inline-size; min-width: 0; display: flex; flex-direction: column; gap: 12px; }
.up-head { display: flex; align-items: center; justify-content: space-between; gap: 12px; flex-wrap: wrap; }
.up-head > div { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.up-name { font-weight: 600; font-size: 15px; }
.up-meta { display: flex; flex-wrap: wrap; gap: 6px 20px; font-size: 13px; color: var(--st-text-2); }
.up-muted { font-size: 12px; color: var(--st-text-3); }
.up-red { color: var(--st-danger, #f53f3f); }
.up-group { border-top: 1px solid var(--st-border, #e5e6eb); padding-top: 12px; display: flex; flex-direction: column; gap: 8px; }
.up-group__head { display: flex; flex-wrap: wrap; align-items: center; gap: 6px 16px; font-size: 13px; }
.up-group__name { font-weight: 600; }
@media (max-width: 900px) {
  .up-stats { grid-template-columns: repeat(2, minmax(0, 1fr)); }
}
</style>
