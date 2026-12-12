<script setup lang="ts">
/**
 * 邀请好友：一级邀请。好友用你的链接注册、首次充值到账后，双方各得赠送余额（只能用于平台自营模型、不可退）。
 * 规则数字读后端设置（referral_*）；被判为关联账号、超过上限的不发，原因只给笼统说明。
 */
import { GIFT_TERMS } from '@/utils/legal' // 赠送余额「只能用于自营、不可退、不可提现、不可转让」
import { computed, onMounted, ref } from 'vue'
import PageHeader from '@/components/PageHeader.vue'
import Money from '@/components/Money.vue'
import CopyText from '@/components/CopyText.vue'
import EmptyState from '@/components/EmptyState.vue'
import { getInvite, type InviteInfo } from '@/api/console/promo'
import { INVITE_STATUS_LABEL, inviteLink } from '@/utils/promo'
import { formatMoney, formatTime } from '@/utils/format'

const info = ref<InviteInfo | null>(null)
const loading = ref(false)
const failed = ref(false)

const link = computed(() => (info.value ? inviteLink(window.location.origin, info.value.invite_path) : ''))

async function load() {
  loading.value = true
  failed.value = false
  try {
    info.value = await getInvite()
  } catch {
    failed.value = true
  } finally {
    loading.value = false
  }
}

const statusColor: Record<string, string> = { pending: 'gray', rewarded: 'green', skipped: 'orange' }

onMounted(load)
</script>

<template>
  <div class="st-page invite">
    <PageHeader :description="`好友通过邀请链接注册并首次充值后，双方均可获得赠送余额。`" />

    <a-result v-if="failed && !info" status="error" title="读取失败">
      <template #extra><a-button type="primary" @click="load">重试</a-button></template>
    </a-result>

    <a-spin v-else :loading="loading" class="invite__spin">
      <template v-if="info">
        <a-alert v-if="!info.enabled" type="warning" class="invite__alert">邀请奖励活动暂未开启，邀请关系照常记录，开启后的首次充值才发奖励。</a-alert>

        <div class="st-card invite__card">
          <div class="invite__label">我的邀请链接</div>
          <div class="invite__link"><CopyText :text="link" mono success-text="邀请链接已复制" /></div>
          <div class="invite__sub">邀请码 <CopyText :text="info.invite_code" mono /></div>
          <ul class="invite__rules">
            <li>
              好友首次单笔充值满 <b>{{ formatMoney(info.rules.min_recharge_micros) }}</b>，双方分别获得 <b>{{ formatMoney(info.rules.inviter_reward_micros) }}</b> / <b>{{ formatMoney(info.rules.invitee_reward_micros) }}</b> 赠送余额。
            </li>
            <li>邀请人需有充值记录，奖励仅限直接邀请。</li>
            <li>每人每天最多 {{ info.rules.inviter_daily_max }} 次、每月最多 {{ info.rules.inviter_monthly_max }} 次；每日名额有限。</li>
            <li>赠送余额{{ GIFT_TERMS }}；活动规则在活动期间不会变更。</li>
            <li>同一人的多个账号、同一设备或同一网络批量注册的账号之间互相邀请，不发奖励。</li>
          </ul>
        </div>

        <div class="invite__stats st-m-cols-1">
          <div class="st-card invite__stat"><div class="invite__label">已邀请</div><div class="invite__num">{{ info.stats.invited }}</div></div>
          <div class="st-card invite__stat"><div class="invite__label">已得奖励</div><div class="invite__num">{{ info.stats.rewarded }} 次</div></div>
          <div class="st-card invite__stat"><div class="invite__label">累计奖励</div><div class="invite__num"><Money :value="info.stats.earned_micros" /></div></div>
        </div>

        <div class="st-card">
          <div class="invite__label invite__label--title">邀请记录</div>
          <a-table :data="info.records" :pagination="info.records.length > 20 ? { pageSize: 20 } : false" :bordered="false" size="small" row-key="registered_at">
            <template #columns>
              <a-table-column title="好友"><template #cell="{ record }"><span class="st-num">{{ record.phone_masked }}</span></template></a-table-column>
              <a-table-column title="注册时间"><template #cell="{ record }">{{ formatTime(record.registered_at, 'YYYY-MM-DD HH:mm') }}</template></a-table-column>
              <a-table-column title="状态">
                <template #cell="{ record }">
                  <a-tag size="small" :color="statusColor[record.status]">{{ INVITE_STATUS_LABEL[record.status] ?? record.status }}</a-tag>
                  <div v-if="record.reason" class="invite__reason">{{ record.reason }}</div>
                </template>
              </a-table-column>
              <a-table-column title="我的奖励" align="right">
                <template #cell="{ record }"><Money v-if="record.status === 'rewarded'" :value="record.my_reward_micros" /><span v-else>—</span></template>
              </a-table-column>
            </template>
            <template #empty><EmptyState compact title="还没有邀请记录" description="把上面的链接发给朋友，对方注册后会出现在这里" /></template>
          </a-table>
        </div>
      </template>
    </a-spin>
  </div>
</template>

<style scoped>
.invite__spin { display: block; }
.invite__alert { margin-bottom: 12px; }
.invite__card { margin-bottom: 12px; }
.invite__label { font-size: 13px; color: var(--st-text-3, var(--color-text-3)); }
.invite__label--title { font-weight: 600; color: var(--st-text-1, var(--color-text-1)); margin-bottom: 8px; font-size: 14px; }
.invite__link { margin: 6px 0; font-size: 15px; word-break: break-all; }
.invite__sub { font-size: 13px; color: var(--st-text-2, var(--color-text-2)); }
.invite__rules { margin: 12px 0 0; padding-left: 18px; font-size: 13px; color: var(--st-text-2, var(--color-text-2)); line-height: 1.8; }
.invite__stats { display: grid; grid-template-columns: repeat(3, 1fr); gap: 12px; margin-bottom: 12px; }
.invite__num { font-size: 20px; font-weight: 600; margin-top: 4px; }
.invite__reason { font-size: 12px; color: var(--st-text-3, var(--color-text-3)); margin-top: 2px; }
</style>
