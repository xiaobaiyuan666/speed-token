<script setup lang="ts">
/**
 * 上游平台详情 · 分组表：每个分组一行——上游倍率（生效倍率）、倍率来源、最近读取与同步状态、挂牌数、成功率、
 * 附加提示词实测、最低净利润率、亏损与待确认、Key 额度。点「成本与同步」进资产详情 ?tab=cost；「成本变动记录」打开抽屉。
 * 挂牌列：有验真未通过的挂牌时追加红色「未通过 N」，点击进资产详情查看原因与验真报告。
 * 「更多」：暂停 / 恢复 / 撤回审核 / 下架本分组，与资产详情「更多 · 全部挂牌」同一套确认与恢复前连通检测（bulk-flow）。
 */
import { onBeforeUnmount } from 'vue'
import { useRouter } from 'vue-router'
import type { PlatformGroup } from '@/api/console/sell-platforms'
import { formatPpm, formatTime } from '@/utils/format'
import { PROTOCOL_TEXT, showErr } from '../AssetDetail/sell-utils'
import { groupBulkAvail, type AssetBulkKind } from '../AssetDetail/asset-bulk'
import { confirmAssetBulk } from '../AssetDetail/bulk-flow'
import { marginText, ppmDecimal, usdNanoText } from '../PlatformImport/import-utils'
import { COST_SOURCE_TEXT, SYNC_STATE_COLOR, SYNC_STATE_TEXT } from './platform-utils'

defineProps<{ groups: PlatformGroup[]; /** 卖出能力冻结：「更多」里的操作置灰 */ frozen?: boolean }>()
const emit = defineEmits<{ history: [g: PlatformGroup]; /** 分组操作完成，父组件重新加载平台详情 */ changed: [] }>()
const router = useRouter()

let alive = true
onBeforeUnmount(() => (alive = false))
function onOp(g: PlatformGroup, kind: unknown) {
  confirmAssetBulk(kind as AssetBulkKind, g.asset_id, {
    scope: { type: 'group', name: g.group_name },
    alive: () => alive,
    reload: () => emit('changed'),
    onError: showErr,
  })
}

const openCost = (g: PlatformGroup) => router.push({ path: `/sell/assets/${g.asset_id}`, query: { tab: 'cost' } })
const openAsset = (g: PlatformGroup) => router.push(`/sell/assets/${g.asset_id}`)
const quotaText = (g: PlatformGroup) => {
  const q = g.quota
  if (!q || q.remaining_usd_nano === null || q.remaining_usd_nano === undefined) return ''
  return `${usdNanoText(q.remaining_usd_nano)}${q.limit_usd_nano ? ` / ${usdNanoText(q.limit_usd_nano)}` : ''}`
}
</script>

<template>
  <a-table row-key="asset_id" :data="groups" :pagination="false" :scroll="{ x: 1500 }">
    <template #columns>
      <a-table-column title="分组" :width="200" fixed="left">
        <template #cell="{ record: g }">
          <a-link @click="openAsset(g)">{{ g.group_name }}</a-link>
          <div v-if="g.group_note" class="gt__muted gt__note">{{ g.group_note }}</div>
        </template>
      </a-table-column>
      <a-table-column title="协议" :width="120"><template #cell="{ record: g }">{{ PROTOCOL_TEXT[g.protocol] ?? g.protocol }}</template></a-table-column>
      <a-table-column title="上游倍率（生效倍率）" :width="160" align="right">
        <template #cell="{ record: g }">
          <span class="st-num">{{ ppmDecimal(g.mult.effective_ppm) }}</span>
          <a-tooltip v-if="g.mult.peak_ppm > 1_000_000" :content="`分组倍率 ${ppmDecimal(g.mult.mult_ppm)} × 峰时倍率 ${ppmDecimal(g.mult.peak_ppm)}`">
            <a-tag size="small" color="orange" class="gt__ml">峰时</a-tag>
          </a-tooltip>
        </template>
      </a-table-column>
      <a-table-column title="倍率来源" :width="120">
        <template #cell="{ record: g }">
          {{ COST_SOURCE_TEXT[g.mult.source as keyof typeof COST_SOURCE_TEXT] ?? g.mult.source }}
          <a-tooltip v-if="g.mult.manual" content="你手动设置的倍率优先，直到在「成本与同步」里点「恢复同步值」">
            <a-tag size="small" class="gt__ml">手动</a-tag>
          </a-tooltip>
        </template>
      </a-table-column>
      <a-table-column title="最近读取" :width="150">
        <template #cell="{ record: g }">
          <a-tag size="small" :color="SYNC_STATE_COLOR[g.mult.sync_state as keyof typeof SYNC_STATE_COLOR] ?? 'gray'">{{ SYNC_STATE_TEXT[g.mult.sync_state as keyof typeof SYNC_STATE_TEXT] ?? g.mult.sync_state }}</a-tag>
          <div class="gt__muted">{{ g.mult.checked_at ? formatTime(g.mult.checked_at, 'MM-DD HH:mm') : '—' }}</div>
        </template>
      </a-table-column>
      <a-table-column title="挂牌（在售 / 验真中 / 暂停）" :width="190">
        <template #cell="{ record: g }">
          <span class="st-num">{{ g.listings.listed }} / {{ g.listings.verifying }} / {{ g.listings.paused }}</span>
          <span class="gt__muted gt__ml">共 {{ g.listings.total }}，跟随 {{ g.listings.following }}</span>
          <a-tag v-if="g.listings.rejected" size="small" color="red" class="gt__ml gt__link" @click="openAsset(g)">未通过 {{ g.listings.rejected }}</a-tag>
        </template>
      </a-table-column>
      <a-table-column title="近 24 小时成功率" :width="130" align="right">
        <template #cell="{ record: g }"><span class="st-num">{{ formatPpm(g.success_rate_24h_ppm) }}</span></template>
      </a-table-column>
      <a-table-column title="附加提示词实测" :width="130" align="right">
        <template #cell="{ record: g }"><span class="st-num">{{ g.overhead_in_tokens === null ? '—' : `${g.overhead_in_tokens} tokens` }}</span></template>
      </a-table-column>
      <a-table-column title="最低净利润率" :width="120" align="right">
        <template #cell="{ record: g }">
          <span class="st-num" :class="{ 'gt__danger': g.loss }">{{ marginText(g.min_margin_ppm) }}</span>
          <a-tooltip v-if="g.loss" content="有挂牌的净收入低于成本（扣除服务费后），请调整售价">
            <a-tag size="small" color="red" class="gt__ml">亏损</a-tag>
          </a-tooltip>
        </template>
      </a-table-column>
      <a-table-column title="待确认" :width="90" align="right">
        <template #cell="{ record: g }">
          <a-tooltip v-if="g.need_seller" content="上游成本变动后需要你确认的改价（如降价后低于模型限价下限）">
            <a-tag size="small" color="orange">{{ g.need_seller }}</a-tag>
          </a-tooltip>
          <span v-else class="gt__muted">—</span>
        </template>
      </a-table-column>
      <a-table-column title="最近变动" :width="150">
        <template #cell="{ record: g }">
          <template v-if="g.last_change">
            <span class="st-num">{{ ppmDecimal(g.last_change.old_mult_ppm) }} → {{ ppmDecimal(g.last_change.new_mult_ppm) }}</span>
            <div class="gt__muted">{{ formatTime(g.last_change.confirmed_at, 'MM-DD HH:mm') }}</div>
          </template>
          <span v-else class="gt__muted">—</span>
          <div v-if="quotaText(g)" class="gt__muted">Key 剩余额度 {{ quotaText(g) }}</div>
        </template>
      </a-table-column>
      <a-table-column title="操作" :width="230" fixed="right">
        <template #cell="{ record: g }">
          <a-link @click="openCost(g)">成本与同步</a-link>
          <a-link @click="emit('history', g)">成本变动记录</a-link>
          <a-dropdown trigger="click" @select="(v: unknown) => onOp(g, v)">
            <a-link>更多<icon-down /></a-link>
            <template #content>
              <a-doption value="pause" :disabled="frozen || !groupBulkAvail(g.listings).pause">暂停本分组</a-doption>
              <a-doption value="resume" :disabled="frozen || !groupBulkAvail(g.listings).resume">恢复本分组</a-doption>
              <a-doption v-if="groupBulkAvail(g.listings).withdraw" value="withdraw" :disabled="frozen">撤回审核</a-doption>
              <a-doption value="delist" :class="{ gt__danger: !frozen && groupBulkAvail(g.listings).delist }" :disabled="frozen || !groupBulkAvail(g.listings).delist">下架本分组</a-doption>
            </template>
          </a-dropdown>
        </template>
      </a-table-column>
    </template>
    <template #empty><span class="gt__muted">还没有分组</span></template>
  </a-table>
</template>

<style scoped>
.gt__muted { color: var(--st-text-3); font-size: 12px; }
.gt__note { max-width: 180px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.gt__ml { margin-left: 6px; }
.gt__danger { color: var(--st-danger); }
.gt__link { cursor: pointer; }
</style>
