<script setup lang="ts">
/**
 * 状态标签：统一渲染《02-业务规则》各状态机的状态名与颜色（对照表在 utils/status.ts，文案按 04 2.4）。
 *
 * <StatusTag kind="listing" value="LISTED" />
 * <StatusTag kind="listing" value="PAUSED" pause-reason="low_success" />   → 已暂停 · 系统暂停：成功率过低
 * <StatusTag kind="listing" value="DRAFT" need-more />                     → 草稿 + 橙色「待补充」
 * <StatusTag kind="kyc" value="APPROVED" :kyc-type="2" />                   → 已实名·企业
 * <StatusTag kind="recharge" value="ABNORMAL" prev-status="CLOSED" />       → 已关闭 + 灰字「支付结果核对中」
 * <StatusTag kind="settlement" value="REVIEWING" second-review />          → 待审核·待复核
 *
 * kind：listing 挂牌 7 态 | verify 验真状态 | recharge 充值订单（用户侧）| rechargeAdmin 充值订单（管理端 7 态）
 *       | statement 对账单 | settlement 结算申请 | dispute 争议 | kyc 实名 | sellAbility 卖出能力
 *       | payoutAccount 收款账户 | incomeEntry 卖出收入流水 | billing 调用计费状态
 */
import { computed } from 'vue'
import { getStatusDef, kycTypeNum, PAUSE_REASON, type KycType, type PauseReason, type StatusKind } from '@/utils/status'

const props = defineProps<{
  kind: StatusKind
  value: string | null | undefined
  /** 挂牌 PAUSED 的原因 */
  pauseReason?: PauseReason | string | null
  /** 挂牌 DRAFT 被要求补充 */
  needMore?: boolean
  /** 实名 APPROVED 时按 kyc_type 显示个人 / 企业 */
  kycType?: KycType
  /** 充值订单 ABNORMAL（用户侧）沿用的进入异常前状态 */
  prevStatus?: string | null
  /** 结算申请 REVIEWING 且待复核 */
  secondReview?: boolean
}>()

/** 后端状态码是小写英文码，大写键的比较统一用这个 */
const upper = computed(() => (props.value ?? '').toUpperCase())

const def = computed(() => {
  if (props.kind === 'kyc' && !props.value) return getStatusDef('kyc', 'NONE')
  if (props.kind === 'recharge' && upper.value === 'ABNORMAL' && props.prevStatus) {
    return getStatusDef('recharge', props.prevStatus) ?? getStatusDef('recharge', 'ABNORMAL')
  }
  return getStatusDef(props.kind, props.value)
})

const label = computed(() => {
  const d = def.value
  if (!d) return props.value || '—'
  let text = d.label
  if (props.kind === 'kyc' && upper.value === 'APPROVED' && kycTypeNum(props.kycType)) text = `已实名·${kycTypeNum(props.kycType) === 2 ? '企业' : '个人'}`
  if (props.kind === 'settlement' && upper.value === 'REVIEWING' && props.secondReview) text = '待审核·待复核'
  return text
})

const pauseText = computed(() => {
  if (props.kind !== 'listing' || upper.value !== 'PAUSED' || !props.pauseReason) return ''
  return (PAUSE_REASON as Record<string, string>)[props.pauseReason] ?? props.pauseReason
})

const color = computed(() => def.value?.color ?? 'gray')
const strike = computed(() => props.kind === 'incomeEntry' && props.value === 'reversed')
const abnormalNote = computed(() => props.kind === 'recharge' && upper.value === 'ABNORMAL')
</script>

<template>
  <span class="st-status">
    <a-tag size="small" class="st-tag" :class="[`st-tag--${color}`, { 'st-tag--strike': strike }]">{{ label }}</a-tag>
    <span v-if="pauseText" class="st-status__note">{{ pauseText }}</span>
    <a-tag v-if="kind === 'listing' && upper === 'DRAFT' && needMore" size="small" class="st-tag st-tag--orange">待补充</a-tag>
    <span v-if="abnormalNote" class="st-status__note">支付结果核对中</span>
  </span>
</template>

<style scoped>
.st-status { display: inline-flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.st-status__note { font-size: 12px; color: var(--st-text-3); }
</style>
