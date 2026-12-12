<script setup lang="ts">
/**
 * 改价小表单（行内气泡、改价弹窗共用；规则）。
 * 四项单价 + 当前价、本站当前最低价、平台指导价、官方参考价、限价上下限 + 生效规则与今日剩余改价次数。
 * 上游平台分组的挂牌开着「跟随上游成本」时，提交前弹窗「下次上游改价时会按加价重新计算，是否关闭该挂牌的跟随」
 * （保持跟随 / 关闭跟随）。follow 由调用方传入；不传时提交前读一次 GET /sell/assets/{id}/cost（不是平台资产返回 404，按不跟随处理）。
 */
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import UnitPrice from '@/components/UnitPrice.vue'
import { getSellHint, type SellHint } from '@/api/console/hall'
import { changeListingPrice, type PriceChangeResp, type SellerListing } from '@/api/console/sell-listings'
import { getAssetCost, setFollowUpstream } from '@/api/console/sell-platforms'
import { formatTime } from '@/utils/format'
import { checkPrice, mpmToYuan, showErr, yuanToMpm } from './sell-utils'
import { checkInputOnlyPrice, isEmbedLike, kindBillingNote } from '@/utils/model-kind'

const props = defineProps<{ listing: SellerListing; follow?: boolean | null }>()
const emit = defineEmits<{ done: [resp: PriceChangeResp]; cancel: [] }>()

const hint = ref<SellHint | null>(null)
const loading = ref(true)
const saving = ref(false)
const cur = computed(() => props.listing.price)
const form = reactive({
  in: mpmToYuan(cur.value?.price_in_micros_per_m),
  out: mpmToYuan(cur.value?.price_out_micros_per_m),
  cr: cur.value?.cache_supported ? mpmToYuan(cur.value?.price_cache_read_micros_per_m) : '',
  cw: cur.value?.cache_supported ? mpmToYuan(cur.value?.price_cache_write_micros_per_m) : '',
  noCache: cur.value ? !cur.value.cache_supported : false,
})

onMounted(async () => {
  try {
    hint.value = await getSellHint(props.listing.model_code, { silent: true })
  } catch {
    hint.value = null
  } finally {
    loading.value = false
  }
})

/**
 * 缓存价跟随输入价：卖家只改输入价、没动过缓存价时，缓存读取 / 写入按原来与输入价的比例一起调。
 * 否则降输入价后缓存读取价会高于输入价（命中缓存反而更贵），而且「任一项上涨按涨价处理」容易误触。
 */
const cacheTouched = reactive({ cr: false, cw: false })
function followCache(newIn: string) {
  const c = cur.value
  const p = yuanToMpm(newIn)
  if (!c?.cache_supported || form.noCache || p === null || !c.price_in_micros_per_m) return
  const scale = (old: number) => Math.round((old * p) / c.price_in_micros_per_m / 100) * 100 // 4 位小数 = 100 微元
  // 缓存读取价不高于输入价（原价里就倒挂的也顺手拉平）；缓存写入可以高于输入价（如 Claude 的 1.25 倍），只按比例
  if (!cacheTouched.cr) form.cr = mpmToYuan(Math.min(scale(c.price_cache_read_micros_per_m), p))
  if (!cacheTouched.cw) form.cw = mpmToYuan(scale(c.price_cache_write_micros_per_m))
}
watch(() => form.in, followCache)

const pin = computed(() => yuanToMpm(form.in))
// 向量 / 重排模型只按输入价计费，输出价固定 0、不校验
const embed = computed(() => isEmbedLike(hint.value?.kind))
const pout = computed(() => (embed.value ? 0 : yuanToMpm(form.out)))
const check = computed(() => (embed.value ? checkInputOnlyPrice(hint.value, pin.value) : checkPrice(hint.value, pin.value, pout.value)))
const cacheErr = computed(() => {
  if (form.noCache) return ''
  if (form.cr && yuanToMpm(form.cr) === null) return '缓存读取价最多 4 位小数'
  if (form.cw && yuanToMpm(form.cw) === null) return '缓存写入价最多 4 位小数'
  return ''
})
/** 缓存读取价高于输入价：不拦，但提醒（命中缓存反而比不命中贵） */
const cacheWarn = computed(() => {
  if (form.noCache || embed.value || pin.value === null) return ''
  const cr = yuanToMpm(form.cr)
  return cr !== null && cr > pin.value ? '缓存读取价高于输入价，买家命中缓存反而更贵，请确认' : ''
})
const isRaise = computed(() => {
  const c = cur.value
  if (!c || pin.value === null || pout.value === null) return false
  const cr = form.noCache ? pin.value : (yuanToMpm(form.cr) ?? pin.value)
  const cw = form.noCache ? pin.value : (yuanToMpm(form.cw) ?? pin.value)
  return pin.value > c.price_in_micros_per_m || pout.value > c.price_out_micros_per_m || cr > c.price_cache_read_micros_per_m || cw > c.price_cache_write_micros_per_m
})
const left = computed(() => props.listing.price_changes_left)
const canSubmit = computed(() => !check.value.error && !cacheErr.value && left.value > 0 && !saving.value)

function fillMarketMin() {
  const m = hint.value?.market_min
  if (!m) {
    Message.info('该模型暂时没有其他卖家的在售挂牌')
    return
  }
  form.in = mpmToYuan(m.price_in_micros_per_m)
  form.out = mpmToYuan(m.price_out_micros_per_m)
}

/** 该挂牌是否开着「跟随上游成本」：调用方传了就用；否则读资产的成本信息（非平台资产 404 → 不跟随） */
async function isFollowing(): Promise<boolean> {
  if (props.follow !== undefined && props.follow !== null) return props.follow
  try {
    const c = await getAssetCost(props.listing.asset_id, { silent: true })
    return !!c.listings.find((x) => x.listing_id === props.listing.id)?.follow
  } catch {
    return false
  }
}

/** 跟随中的挂牌手动改价前的选择：keep 保持跟随 / off 关闭跟随（只有这两个按钮，不能直接关掉弹窗） */
function askFollow(): Promise<'keep' | 'off'> {
  return new Promise((resolve) => {
    Modal.confirm({
      title: '该挂牌正在跟随上游成本',
      content: '下次上游改价时会按加价重新计算，是否关闭该挂牌的跟随？',
      okText: '关闭跟随',
      cancelText: '保持跟随',
      closable: false,
      maskClosable: false,
      escToClose: false,
      onOk: () => resolve('off'),
      onCancel: () => resolve('keep'),
    })
  })
}

async function submit() {
  if (!canSubmit.value || pin.value === null || pout.value === null) return
  saving.value = true
  try {
    if (await isFollowing()) {
      if ((await askFollow()) === 'off') {
        try {
          await setFollowUpstream(props.listing.id, false, { silent: true })
        } catch (e) {
          showErr(e)
          return
        }
      }
    }
    const body = form.noCache
      ? { price_in_micros_per_m: pin.value, price_out_micros_per_m: pout.value, cache_supported: false }
      : {
          price_in_micros_per_m: pin.value,
          price_out_micros_per_m: pout.value,
          cache_supported: true,
          ...(form.cr ? { price_cache_read_micros_per_m: yuanToMpm(form.cr)! } : {}),
          ...(form.cw ? { price_cache_write_micros_per_m: yuanToMpm(form.cw)! } : {}),
        }
    const r = await changeListingPrice(props.listing.id, body, { silent: true })
    Message.success(`改价已提交，${formatTime(r.version.effective_from, 'MM-DD HH:mm')} 生效${r.below_floor ? '（低于限价下限，进入低价观察期）' : ''}`)
    emit('done', r)
  } catch (e) {
    showErr(e)
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <a-spin :loading="loading" class="pcf">
    <div class="pcf__title">改价 · {{ listing.model_display_name || listing.model_code }}</div>
    <div class="pcf__grid">
      <label>输入价</label>
      <a-input v-model="form.in" size="small" placeholder="0.00" :error="!!check.error"><template #suffix>元</template></a-input>
      <label>输出价</label>
      <span v-if="embed" class="pcf__muted">{{ kindBillingNote(hint?.kind) }}</span>
      <a-input v-else v-model="form.out" size="small" placeholder="0.00" :error="!!check.error"><template #suffix>元</template></a-input>
      <label>缓存读取</label>
      <a-input v-model="form.cr" size="small" :disabled="form.noCache" placeholder="同输入价" @input="cacheTouched.cr = true"><template #suffix>元</template></a-input>
      <label>缓存写入</label>
      <a-input v-model="form.cw" size="small" :disabled="form.noCache" placeholder="同输入价" @input="cacheTouched.cw = true"><template #suffix>元</template></a-input>
    </div>
    <a-checkbox v-model="form.noCache" class="pcf__nocache">不支持缓存</a-checkbox>
    <div v-if="check.error || cacheErr" class="pcf__err">{{ check.error || cacheErr }}</div>
    <div v-else-if="check.warn" class="pcf__warn">{{ check.warn }}</div>
    <div v-else-if="check.lowest" class="pcf__ok">将成为最低价</div>
    <div v-if="cacheWarn && !check.error && !cacheErr" class="pcf__warn">{{ cacheWarn }}</div>

    <table class="pcf__ref">
      <tbody>
        <tr>
          <th>当前价</th>
          <td><UnitPrice :value="cur?.price_in_micros_per_m" bare /> / <UnitPrice :value="cur?.price_out_micros_per_m" bare /></td>
        </tr>
        <tr v-if="listing.scheduled_price">
          <th>待生效</th>
          <td>
            <UnitPrice :value="listing.scheduled_price.price_in_micros_per_m" bare /> / <UnitPrice :value="listing.scheduled_price.price_out_micros_per_m" bare />
            <span class="pcf__muted">{{ formatTime(listing.scheduled_price.effective_from, 'MM-DD HH:mm') }} 生效，再改会作废</span>
          </td>
        </tr>
        <tr>
          <th>在售最低</th>
          <td>
            <template v-if="hint?.market_min">
              <UnitPrice :value="hint.market_min.price_in_micros_per_m" bare /> / <UnitPrice :value="hint.market_min.price_out_micros_per_m" bare />
              <a-link class="pcf__fill" @click="fillMarketMin">按此填入</a-link>
            </template>
            <span v-else class="pcf__muted">暂无其他在售挂牌</span>
          </td>
        </tr>
        <tr>
          <th>平台指导价</th>
          <td>
            <template v-if="hint?.guide"><UnitPrice :value="hint.guide.price_in_micros_per_m" bare /> / <UnitPrice :value="hint.guide.price_out_micros_per_m" bare /></template>
            <span v-else>—</span>
          </td>
        </tr>
        <tr>
          <th>官方参考价</th>
          <td><template v-if="hint"><UnitPrice :value="hint.ref.price_in_micros_per_m" bare /> / <UnitPrice :value="hint.ref.price_out_micros_per_m" bare /></template><span v-else>—</span></td>
        </tr>
        <tr>
          <th>限价区间</th>
          <td>
            <template v-if="hint">
              输入 <UnitPrice :value="hint.floor.price_in_micros_per_m" bare />–<UnitPrice :value="hint.cap.price_in_micros_per_m" bare />，
              输出 <UnitPrice :value="hint.floor.price_out_micros_per_m" bare />–<UnitPrice :value="hint.cap.price_out_micros_per_m" bare />
            </template>
            <span v-else>—</span>
          </td>
        </tr>
      </tbody>
    </table>
    <p class="pcf__rule">
      单位：元 / 百万 token，最多 4 位小数。降价在下一个整分钟生效；任一项上涨按涨价处理，{{ hint?.price_raise_notice_hours ?? 24 }} 小时后生效。
      每 24 小时最多改 {{ hint?.price_change_daily_max ?? 3 }} 次，今日剩余 <b>{{ left }}</b> 次<template v-if="(listing.price_changes_system ?? 0) > 0">（其中系统自动改价已用 {{ listing.price_changes_system }} 次）</template>。已开始的请求按请求开始时的价格计费。
    </p>
    <p v-if="isRaise" class="pcf__warn">本次为涨价，{{ hint?.price_raise_notice_hours ?? 24 }} 小时后生效，期间按当前价成交。</p>
    <div class="pcf__foot">
      <a-button size="small" @click="emit('cancel')">取消</a-button>
      <a-button size="small" type="primary" :disabled="!canSubmit" :loading="saving" @click="submit">{{ left > 0 ? '提交改价' : '今日次数已用完' }}</a-button>
    </div>
  </a-spin>
</template>

<style scoped>
.pcf { width: 380px; display: block; }
.pcf__title { font-weight: 600; margin-bottom: 10px; }
.pcf__grid { display: grid; grid-template-columns: 60px 1fr 60px 1fr; gap: 8px; align-items: center; font-size: 12px; color: var(--st-text-2); }
.pcf__nocache { margin-top: 6px; font-size: 12px; }
.pcf__err { color: var(--st-danger); font-size: 12px; margin-top: 4px; }
.pcf__warn { color: var(--st-warning); font-size: 12px; margin: 4px 0 0; }
.pcf__ok { color: var(--st-success); font-size: 12px; margin-top: 4px; }
.pcf__ref { width: 100%; margin-top: 10px; font-size: 12px; border-collapse: collapse; }
.pcf__ref th { text-align: left; font-weight: normal; color: var(--st-text-3); width: 72px; padding: 2px 0; vertical-align: top; }
.pcf__ref td { color: var(--st-text-1); padding: 2px 0; }
.pcf__muted { color: var(--st-text-3); margin-left: 6px; }
.pcf__fill { margin-left: 6px; font-size: 12px; }
.pcf__rule { font-size: 12px; color: var(--st-text-3); margin: 8px 0 0; line-height: 1.6; }
.pcf__foot { display: flex; justify-content: flex-end; gap: 8px; margin-top: 10px; }
</style>
