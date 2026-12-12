<script setup lang="ts">
/**
 * 兑换码兑换：兑到的是赠送余额——只能用于平台自营模型、不可退。每批每人限一次。
 * 错误原样显示后端文案（「该兑换码不适用于当前账号」等，不细说风控原因）；首次实付前不能兑时带「去充值」。
 */
import { GIFT_TERMS } from '@/utils/legal' // 赠送余额「只能用于自营、不可退、不可提现、不可转让」
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import Money from '@/components/Money.vue'
import { redeemCoupon, listMyCoupons, type MyCoupon } from '@/api/console/promo'
import { isApiError } from '@/api/errors'
import { formatCouponInput, normalizeCouponCode } from '@/utils/promo'
import { formatTime } from '@/utils/format'

const props = defineProps<{ visible: boolean }>()
const emit = defineEmits<{ (e: 'update:visible', v: boolean): void; (e: 'done'): void; (e: 'recharge'): void }>()

const input = ref('')
const submitting = ref(false)
const error = ref('')
const needRecharge = ref(false)
const history = ref<MyCoupon[]>([])

/** 后端给了中文说明（「该兑换码已被使用」等）就用它，否则用通用中文提示 */
function errText(e: unknown): string {
  if (!isApiError(e)) return '兑换失败，请稍后再试'
  if (e.serverMessage && /[\u4e00-\u9fa5]/.test(e.serverMessage)) return e.serverMessage
  return e.message
}

const valid = computed(() => normalizeCouponCode(input.value) !== '')

watch(
  () => props.visible,
  (v) => {
    if (!v) return
    input.value = ''
    error.value = ''
    needRecharge.value = false
    listMyCoupons({ silent: true })
      .then((r) => (history.value = r.items))
      .catch(() => (history.value = []))
  },
)

function onInput(v: string) {
  input.value = formatCouponInput(v)
  error.value = ''
}

async function submit() {
  if (!valid.value || submitting.value) return
  submitting.value = true
  error.value = ''
  needRecharge.value = false
  try {
    const r = await redeemCoupon(normalizeCouponCode(input.value), { silent: true })
    Message.success(`兑换成功，赠送余额 +¥${(r.amount_micros / 1_000_000).toFixed(2)}`)
    emit('done')
    emit('update:visible', false)
  } catch (e) {
    error.value = errText(e)
    needRecharge.value = isApiError(e) && e.body?.next === 'recharge'
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <a-modal :visible="visible" title="兑换码兑换" :footer="false" :width="460" @cancel="emit('update:visible', false)">
    <div class="rd">
      <a-input
        :model-value="input"
        placeholder="XXXX-XXXX-XXXX-XXXX"
        size="large"
        allow-clear
        class="rd__input"
        @input="onInput"
        @clear="input = ''"
        @press-enter="submit"
      />
      <div v-if="error" class="rd__err">
        {{ error }}
        <a-link v-if="needRecharge" @click="emit('recharge')">去充值</a-link>
      </div>
      <a-button type="primary" long :disabled="!valid" :loading="submitting" class="rd__btn" @click="submit">兑换</a-button>
      <div class="rd__note">兑换所得为赠送余额：{{ GIFT_TERMS }}。同一批次兑换码每人限兑一次。</div>
      <template v-if="history.length">
        <div class="rd__h">我兑换过的</div>
        <div v-for="h in history" :key="h.code_tail + h.redeemed_at" class="rd__row">
          <span class="rd__name">{{ h.batch_name }}<span class="rd__tail">尾号 {{ h.code_tail }}</span></span>
          <span><Money :value="h.amount_micros" /></span>
          <span class="rd__time">{{ formatTime(h.redeemed_at, 'YYYY-MM-DD HH:mm') }}</span>
        </div>
      </template>
    </div>
  </a-modal>
</template>

<style scoped>
.rd__input :deep(input) { font-family: var(--st-font-mono, monospace); letter-spacing: 1px; }
.rd__err { margin-top: 8px; color: rgb(var(--danger-6)); font-size: 13px; }
.rd__btn { margin-top: 12px; }
.rd__note { margin-top: 10px; font-size: 12px; color: var(--color-text-3); }
.rd__h { margin: 16px 0 6px; font-size: 13px; font-weight: 600; }
.rd__row { display: grid; grid-template-columns: 1fr auto auto; gap: 12px; font-size: 13px; padding: 4px 0; border-top: 1px solid var(--color-border-1); }
.rd__name { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.rd__tail { margin-left: 6px; color: var(--color-text-3); font-size: 12px; }
.rd__time { color: var(--color-text-3); }
</style>
