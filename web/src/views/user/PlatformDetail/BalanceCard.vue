<script setup lang="ts">
/**
 * 上游平台详情 · 余额卡：上游余额（美元）、折合人民币（× 充值汇率）、预计可用时长、余额提醒线。
 * 余额是上游账号级的，每轮只用一个指定分组的 Key 读一次；未授权、接口不支持时为「未读取」，上游返回负数为「不限额或未知」。
 * 预计可用时长 = 余额 ÷（平台下全部挂牌近 24 小时我方用量 × 各自成本 ÷ 充值汇率），看不到卖家在别处的消耗，我方没有用量时为空。
 */
import { computed } from 'vue'
import Money from '@/components/Money.vue'
import type { PlatformBalance, PlatformDTO, PlatformGroup } from '@/api/console/sell-platforms'
import { formatTime } from '@/utils/format'
import { hoursLeftText, usdNanoText } from '../PlatformImport/import-utils'

const props = defineProps<{ balance: PlatformBalance; platform: PlatformDTO; groups: PlatformGroup[] }>()

const keyGroup = computed(() => props.groups.find((g) => g.asset_id === props.platform.balance_key_asset_id)?.group_name ?? '')
const low = computed(() => {
  const b = props.balance
  if (b.state !== 'ok' || b.usd_nano === null) return false
  return (b.alert_usd_nano !== null && b.usd_nano < b.alert_usd_nano) || (b.hours_left !== null && b.hours_left < 24)
})
</script>

<template>
  <div class="st-card bc">
    <div class="bc__title">上游余额</div>
    <template v-if="balance.state === 'ok'">
      <div class="bc__main st-num" :class="{ 'bc__low': low }">{{ usdNanoText(balance.usd_nano) }}</div>
      <div class="bc__row"><span class="bc__label">折合人民币</span><Money :value="balance.cny_micros" /></div>
      <div class="bc__row">
        <span class="bc__label">预计可用时长</span>
        <span>{{ hoursLeftText(balance.hours_left) }}</span>
        <a-tooltip content="按平台下全部挂牌近 24 小时在本平台的用量估算，看不到你在其他渠道的消耗；近 24 小时没有用量时无法估算。">
          <icon-question-circle class="bc__help" />
        </a-tooltip>
      </div>
    </template>
    <div v-else-if="balance.state === 'unlimited'" class="bc__main bc__muted">不限额或未知</div>
    <div v-else class="bc__main bc__muted">未读取</div>
    <div class="bc__row">
      <span class="bc__label">余额提醒线</span>
      <span class="st-num">{{ balance.alert_usd_nano !== null ? usdNanoText(balance.alert_usd_nano) : '未设置' }}</span>
    </div>
    <div class="bc__foot">
      <template v-if="balance.state === 'unknown'">{{ platform.sync_mode === 'off' || !platform.sync_consent_at ? '未授权成本同步，不读取余额。' : '还没有读到余额，或上游不提供余额接口。' }}</template>
      <template v-else>
        读取时间 {{ formatTime(balance.checked_at, 'MM-DD HH:mm') }}{{ keyGroup ? ` · 经分组「${keyGroup}」的 Key 读取` : '' }}
      </template>
      <div v-if="low" class="bc__warn">余额低于提醒线或预计可用不足 24 小时，请及时在上游充值；余额用完时上游会直接报错，挂牌由健康检查自动绕开。</div>
    </div>
  </div>
</template>

<style scoped>
.bc { padding: 16px 20px; }
.bc__title { color: var(--st-text-3); font-size: 13px; margin-bottom: 6px; }
.bc__main { font-size: 24px; font-weight: 600; margin-bottom: 8px; }
.bc__low { color: var(--st-danger); }
.bc__muted { color: var(--st-text-3); font-size: 16px; font-weight: normal; }
.bc__row { display: flex; gap: 8px; align-items: center; font-size: 13px; margin-top: 4px; }
.bc__label { color: var(--st-text-3); width: 84px; }
.bc__help { color: var(--st-text-3); cursor: help; }
.bc__foot { margin-top: 10px; font-size: 12px; color: var(--st-text-3); line-height: 1.6; }
.bc__warn { color: var(--st-warning); margin-top: 4px; }
</style>
