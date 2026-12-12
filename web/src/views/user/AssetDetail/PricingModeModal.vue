<script setup lang="ts">
/**
 * 定价方式：一条挂牌的价格由谁维护，集中在这一个弹窗里设——手动 / 跟随上游成本 / 跟随本站最低价 / 跟随指导价。
 * 原「自动调价」弹窗并进来：按平台指导价的比例，或按本站当前最低价（前一日收盘时其他卖家的价格，不含你自己）减 x%，必须设底价。
 * 系统每天最多代你改一次，照 6.3 提交（降价下个整分钟生效、涨价公示后生效、占每日改价次数），每次改价写审计并发站内信。
 * 算出的价低于限价下限但不低于底价时照常自动调价，进入低价观察期；底价高于限价上限、改价次数用完时转待办确认（卖家待办）。
 * 保存时只动需要动的开关（规则、跟随上游成本），判定与 platform-utils.pricingMode 一致：
 *   手动 → 暂停已有规则（保留底价等设置）、关闭跟随上游成本；跟随上游成本 → 暂停已有规则、打开跟随；
 *   跟随本站最低价 / 指导价 → 保存并启用规则（规则优先，跟随上游成本只提醒）。
 * 跟随开关开着、但上游平台的成本同步不是「自动跟随」（暂不自动改价）时，打开弹窗默认选中「跟随上游成本」（开关的真实状态），
 *   不会因为默认选中「手动」直接保存而静默关掉跟随；选「手动」会关闭跟随开关，页面上提示并在保存前再确认一次。
 * 接口：PUT / DELETE /console/sell/listings/{id}/price-rule；PUT /console/sell/listings/{id}/follow-upstream。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import type { SellerListing } from '@/api/console/sell-listings'
import { deletePriceRule, PRICE_RULE_OUTCOME, putPriceRule, type PriceRule } from '@/api/console/sell-pricing'
import { setFollowUpstream, type SyncMode } from '@/api/console/sell-platforms'
import { formatTime } from '@/utils/format'
import { mpmToYuan, showErr, yuanToMpm } from './sell-utils'
import { PRICING_MODE_TEXT, pricingMode, SYNC_MODE_TEXT, type PricingModeKey } from '../PlatformDetail/platform-utils'

const props = defineProps<{
  listing: SellerListing | null
  rule: PriceRule | null
  /** 挂牌的「跟随上游成本」开关；不是上游平台的资产为 null（不显示这一项） */
  follow?: boolean | null
  /** 所属上游平台的成本同步方式 */
  syncMode?: SyncMode | null
  /** 上游平台详情地址（跟随上游成本不可选时给链接） */
  platformLink?: string | null
}>()
const visible = defineModel<boolean>('visible', { default: false })
const emit = defineEmits<{ done: [] }>()

const isPlatform = computed(() => props.follow !== null && props.follow !== undefined)
const upstreamBlocked = computed(() => (isPlatform.value && props.syncMode && props.syncMode !== 'auto' ? SYNC_MODE_TEXT[props.syncMode] : ''))
const current = computed(() => pricingMode({ rule: props.rule, follow: props.follow, syncMode: props.syncMode }))

const form = reactive({ mode: 'manual' as PricingModeKey, pct: 1, floorIn: '', floorOut: '' })
const saving = ref(false)
watch(visible, (v) => {
  if (!v) return
  const r = props.rule
  // 跟随开关开着、没有启用的规则时按开关的真实状态选中「跟随上游成本」（同步方式非自动时 pricingMode 判为手动，这里不跟着判）
  form.mode = !r?.enabled && isPlatform.value && props.follow ? 'upstream' : current.value.key
  if (r) Object.assign(form, { pct: r.ratio_ppm / 10_000, floorIn: mpmToYuan(r.floor_in_micros_per_m), floorOut: mpmToYuan(r.floor_out_micros_per_m) })
  else Object.assign(form, { pct: 1, floorIn: '', floorOut: '' })
})
// 选到规则方式时：与已存规则同一方式用已存比例，否则用默认值（指导价 95%、比最低价低 1%）
watch(
  () => form.mode,
  (m) => {
    if (m !== 'market' && m !== 'guide') return
    const r = props.rule
    form.pct = r && r.mode === m ? r.ratio_ppm / 10_000 : m === 'guide' ? 95 : 1
  },
)
const isRule = computed(() => form.mode === 'market' || form.mode === 'guide')
/** 这次保存会关掉「跟随上游成本」开关（选了手动、开关原来开着） */
const willTurnOffFollow = computed(() => isPlatform.value && !!props.follow && form.mode === 'manual')
function confirmTurnOffFollow(): Promise<boolean> {
  return new Promise((resolve) => {
    Modal.confirm({
      title: '关闭「跟随上游成本」？',
      content: '改为手动后，这条挂牌的「跟随上游成本」开关会关闭，上游成本变化时系统不再代你改价（只提醒）。',
      okText: '关闭并保存',
      onOk: () => resolve(true),
      onCancel: () => resolve(false),
    })
  })
}
const err = computed(() => {
  // 开关已经开着时保持即可（只是暂不自动改价），不拦保存；要新打开才要求同步方式为自动跟随
  if (form.mode === 'upstream' && upstreamBlocked.value && !props.follow) return `上游平台的成本同步为「${upstreamBlocked.value}」，先到上游平台详情改为「自动跟随」`
  if (!isRule.value) return ''
  if (form.mode === 'guide' && !(form.pct >= 30 && form.pct <= 150)) return '按指导价的比例取 30%～150%'
  if (form.mode === 'market' && !(form.pct >= 0 && form.pct <= 50)) return '比本站当前最低价低的比例取 0～50%'
  if (!yuanToMpm(form.floorIn) || !yuanToMpm(form.floorOut)) return '底价必填（输入价、输出价），最多 4 位小数'
  return ''
})

async function save(): Promise<boolean> {
  const l = props.listing
  if (!l || err.value) return false
  if (willTurnOffFollow.value && !(await confirmTurnOffFollow())) return false
  saving.value = true
  try {
    const r = props.rule
    if (isRule.value) {
      await putPriceRule(
        l.id,
        { mode: form.mode as 'market' | 'guide', ratio_ppm: Math.round(form.pct * 10_000), floor_in_micros_per_m: yuanToMpm(form.floorIn)!, floor_out_micros_per_m: yuanToMpm(form.floorOut)!, enabled: true },
        { silent: true },
      )
    } else {
      // 手动 / 跟随上游成本：已有规则先暂停（保留设置，下次选回来不用重填）
      if (r?.enabled) {
        await putPriceRule(
          l.id,
          { mode: r.mode, ratio_ppm: r.ratio_ppm, floor_in_micros_per_m: r.floor_in_micros_per_m, floor_out_micros_per_m: r.floor_out_micros_per_m, enabled: false },
          { silent: true },
        )
      }
      const wantFollow = form.mode === 'upstream'
      if (isPlatform.value && !!props.follow !== wantFollow) await setFollowUpstream(l.id, wantFollow, { silent: true })
    }
    Message.success(`定价方式已改为「${PRICING_MODE_TEXT[form.mode]}」`)
    emit('done')
    return true
  } catch (e) {
    showErr(e)
    return false
  } finally {
    saving.value = false
  }
}
function remove() {
  if (!props.listing) return
  const id = props.listing.id
  Modal.confirm({
    title: '删除自动调价规则？',
    content: '删除后不再自动调价，底价等设置一并清除。',
    onBeforeOk: async () => {
      try {
        await deletePriceRule(id, { silent: true })
        Message.success('已删除')
        visible.value = false
        emit('done')
        return true
      } catch (e) {
        showErr(e)
        return false
      }
    },
  })
}
</script>

<template>
  <a-modal v-model:visible="visible" :title="`定价方式：${listing?.model_code ?? ''}`" :width="580" ok-text="保存" :ok-loading="saving" :ok-button-props="{ disabled: !!err }" :on-before-ok="save" unmount-on-close>
    <a-form :model="form" layout="vertical">
      <a-form-item label="定价方式" :extra="`当前：${current.label}${current.by ? `，${current.by}` : ''}${current.note ? `（${current.note}）` : ''}`">
        <a-radio-group v-model="form.mode" direction="vertical">
          <a-radio value="manual">手动：价格只由你自己改</a-radio>
          <a-radio v-if="isPlatform" value="upstream" :disabled="!!upstreamBlocked && !follow && form.mode !== 'upstream'">
            跟随上游成本：上游倍率变化后，系统按「成本 ×（1 + 加价比例）÷（1 − 服务费率）」代你改价
            <span v-if="upstreamBlocked" class="pr__muted">
              （上游平台的成本同步为「{{ upstreamBlocked }}」<template v-if="platformLink">，<router-link :to="platformLink">去上游平台详情修改</router-link></template>）
            </span>
          </a-radio>
          <a-radio value="market">跟随本站最低价：每天按其他卖家的最低价减一定比例</a-radio>
          <a-radio value="guide">跟随指导价：每天按平台指导价（近 7 天成交均价）的一定比例</a-radio>
        </a-radio-group>
      </a-form-item>
      <template v-if="isRule">
        <a-form-item :label="form.mode === 'market' ? '比本站当前最低价低' : '平台指导价的'" :extra="form.mode === 'market' ? '参考前一日 0 点（北京时间）其他卖家的最低价（不含本人），每日调整一次，不低于底价。' : '平台指导价 = 近 7 天成交量加权均价'">
          <a-input-number v-model="form.pct" :min="0" :max="150" :precision="2" style="width: 140px"><template #suffix>%</template></a-input-number>
        </a-form-item>
        <a-form-item label="底价（必填，系统不会调到比这更低）" :extra="'单位：¥ / 百万 token'">
          <div class="pr__floor">
            输入 <a-input v-model="form.floorIn" style="width: 120px" placeholder="0.00" />
            输出 <a-input v-model="form.floorOut" style="width: 120px" placeholder="0.00" />
          </div>
        </a-form-item>
      </template>
    </a-form>
    <p class="pr__muted">
      系统代你改价时按普通改价规则提交：降价于下一个整分钟生效，涨价需先公示，与手动改价共用每 24 小时的改价次数。计算价高于限价上限时按上限、低于底价时按底价；低于限价下限时照常调价并进入低价观察期（抽检频率提高）。每次自动改价均发送站内信。
    </p>
    <div v-if="rule?.last_run_at" class="pr__last">
      自动调价规则上次执行 {{ formatTime(rule.last_run_at, 'MM-DD HH:mm') }}：{{ rule.last_outcome ? PRICE_RULE_OUTCOME[rule.last_outcome] : '—' }}
      <div v-if="rule.last_note" class="pr__muted">{{ rule.last_note }}</div>
    </div>
    <a-alert v-if="isPlatform && follow && upstreamBlocked && form.mode === 'upstream'" type="warning" class="pr__alert">
      「跟随上游成本」开关已开，但上游平台的成本同步为「{{ upstreamBlocked }}」，目前不会自动改价；改为「自动跟随」后生效。
    </a-alert>
    <a-alert v-if="willTurnOffFollow" type="warning" class="pr__alert">保存后将关闭这条挂牌的「跟随上游成本」开关。</a-alert>
    <div v-if="err" class="pr__err">{{ err }}</div>
    <template v-if="rule" #footer>
      <a-button status="danger" @click="remove">删除自动调价规则</a-button>
      <a-button @click="visible = false">取消</a-button>
      <a-button type="primary" :loading="saving" :disabled="!!err" @click="save().then((ok) => ok && (visible = false))">保存</a-button>
    </template>
  </a-modal>
</template>

<style scoped>
.pr__floor { display: flex; align-items: center; gap: 8px; }
.pr__muted { font-size: 12px; color: var(--st-text-3); margin: 0; }
.pr__last { margin-top: 10px; font-size: 13px; }
.pr__alert { margin-top: 10px; }
.pr__err { margin-top: 8px; font-size: 12px; color: var(--st-danger, #f53f3f); }
</style>
