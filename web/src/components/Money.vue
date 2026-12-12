<script setup lang="ts">
/**
 * 金额显示：微元 → 「¥1,286.40」。
 * - 默认到分（2 位）；detail 为 true 时 6 位小数（逐请求费用、对账单明细，04 0.5）。
 * - trim 为 true 时按 6 位精确值显示，至少 2 位小数、去掉末尾多余的 0（弹窗、抽屉里的核对金额）。
 * - 2 位显示时悬停显示 6 位精确值（tooltip=false 可关闭）。
 * - signed：入账绿色「+」、支出红色「−」（04 2.3 金额显示）。
 * - 非零金额按位数会显示成 0（如 ¥0.000041 到分显示成 ¥0.00）时改显示「<¥0.01」，悬停看精确值，免得以为没扣钱。
 * - 等宽数字字体；对齐由使用方（表格列 align="right"）决定。
 */
import { computed } from 'vue'
import { EMPTY, microToYuan, microToYuanTrim, toMicro, type MicroInput } from '@/utils/format'

const props = withDefaults(
  defineProps<{
    value: MicroInput
    /** 小数位数，0~6；detail 优先 */
    digits?: number
    /** 明细：6 位小数 */
    detail?: boolean
    /** 精确值，至少 2 位小数、去掉末尾 0 */
    trim?: boolean
    /** 带正负号和颜色 */
    signed?: boolean
    /** 2 位显示时悬停看 6 位 */
    tooltip?: boolean
    /** 前缀，默认「¥」 */
    prefix?: string
  }>(),
  { digits: 2, detail: false, trim: false, signed: false, tooltip: true, prefix: '¥' },
)

const micro = computed(() => toMicro(props.value))
const digits = computed(() => (props.detail || props.trim ? 6 : props.digits))

const text = computed(() => {
  const m = micro.value
  if (m === null) return EMPTY
  const absM = m < 0n ? -m : m
  const abs = props.trim ? microToYuanTrim(absM) : microToYuan(absM, digits.value)
  if (absM > 0n && abs.replace(/[0.,]/g, '') === '') {
    const sign = m < 0n ? (props.signed ? '−' : '-') : props.signed ? '+' : ''
    const unit = digits.value > 0 ? `0.${'0'.repeat(digits.value - 1)}1` : '1'
    return `${sign}<${props.prefix}${unit}`
  }
  const neg = m < 0n && abs.replace(/[0.,]/g, '') !== ''
  if (props.signed) {
    if (m > 0n) return `+${props.prefix}${abs}`
    if (neg) return `−${props.prefix}${abs}`
    return `${props.prefix}${abs}`
  }
  return `${neg ? '-' : ''}${props.prefix}${abs}`
})

const exact = computed(() => {
  const m = micro.value
  if (m === null) return ''
  const abs = microToYuan(m < 0n ? -m : m, 6)
  return `${m < 0n ? '-' : ''}${props.prefix}${abs}`
})

const tone = computed(() => {
  if (!props.signed || micro.value === null) return ''
  if (micro.value > 0n) return 'st-money--in'
  if (micro.value < 0n) return 'st-money--out'
  return ''
})

const showTip = computed(() => props.tooltip && digits.value < 6 && micro.value !== null && exact.value !== text.value)
</script>

<template>
  <a-tooltip v-if="showTip" :content="exact" mini>
    <span class="st-money st-num" :class="tone">{{ text }}</span>
  </a-tooltip>
  <span v-else class="st-money st-num" :class="tone">{{ text }}</span>
</template>

<style scoped>
.st-money { white-space: nowrap; }
.st-money--in { color: var(--st-success); }
.st-money--out { color: var(--st-danger); }
</style>
