<script setup lang="ts">
/**
 * 自营售价调整。单管理员模式下发起即生效——符合系统自动通过条件的直接生效；不符合的由后端返回原因，
 * 页面列出原因与核对要点，勾选「已知悉」后带 confirm 再提交一次即生效（审计记一步完成）。多人模式照旧由财务（豁免下限的由超管）复核。
 * 页面先按采购价、开放挂牌价做一遍校验（四项逐项），限价上限由后端校验。复核通过后按现有改价规则生效：降价下一分钟、涨价走公示期；
 * 挂牌还没建（上线前）的直接改采购行上的上线售价。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { useAdminSessionStore } from '@/stores/admin-session'
import { requestSalePrice, type POItem, type Prices4, type SalePriceInput } from '@/api/admin/procurement'
import { ApiError } from '@/api/errors'
import { fourEyesText, toastErr } from '../admin2/helpers'
import { offerReview } from '../admin2/submit-review'
import { microsToUnitInput, prices4Full, unitPriceToMicros } from './labels'

const props = defineProps<{ visible: boolean; poId: string; poNo?: string; item: POItem | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; done: [] }>()

const form = reactive({ in: '', out: '', cr: '', cw: '', floor_override: false, reason: '' })
const errors = reactive<Record<string, string>>({})
const loading = ref(false)
const session = useAdminSessionStore()

watch(
  () => props.visible,
  (v) => {
    if (!v || !props.item) return
    const s = props.item.sale
    Object.assign(form, {
      in: microsToUnitInput(s?.in_micros_per_m),
      out: microsToUnitInput(s?.out_micros_per_m),
      cr: microsToUnitInput(s?.cache_read_micros_per_m),
      cw: microsToUnitInput(s?.cache_write_micros_per_m),
      floor_override: false,
      reason: '',
    })
    Object.keys(errors).forEach((k) => delete errors[k])
  },
)

const parsed = computed(() => {
  const i = unitPriceToMicros(form.in)
  const o = unitPriceToMicros(form.out)
  const cr = form.cr === '' ? i : unitPriceToMicros(form.cr)
  const cw = form.cw === '' ? i : unitPriceToMicros(form.cw)
  return { i, o, cr, cw }
})

function below(a: Prices4, b: Prices4) {
  return (
    a.in_micros_per_m < b.in_micros_per_m ||
    a.out_micros_per_m < b.out_micros_per_m ||
    a.cache_read_micros_per_m < b.cache_read_micros_per_m ||
    a.cache_write_micros_per_m < b.cache_write_micros_per_m
  )
}
const floorHit = computed(() => {
  const it = props.item
  const p = parsed.value
  if (!it || it.exclusive || !it.open_price || p.i === null || p.o === null || p.cr === null || p.cw === null) return false
  return below({ in_micros_per_m: p.i, out_micros_per_m: p.o, cache_read_micros_per_m: p.cr, cache_write_micros_per_m: p.cw }, it.open_price)
})

async function onOk() {
  const it = props.item
  if (!it) return false
  Object.keys(errors).forEach((k) => delete errors[k])
  const p = parsed.value
  if (!p.i) errors.in = '必填，最多 4 位小数，不能为 0'
  if (!p.o) errors.out = '必填，最多 4 位小数，不能为 0'
  if (p.cr === null) errors.cr = '最多 4 位小数'
  if (p.cw === null) errors.cw = '最多 4 位小数'
  if (!form.reason.trim()) errors.reason = '请写明调价原因'
  if (Object.keys(errors).length) return false
  const sale: Prices4 = { in_micros_per_m: p.i!, out_micros_per_m: p.o!, cache_read_micros_per_m: p.cr!, cache_write_micros_per_m: p.cw! }
  if (below(sale, it.cost)) {
    errors.in = '售价各项均不得低于采购价'
    return false
  }
  if (floorHit.value && !form.floor_override) {
    errors.floor = '非独家采购的售价默认不低于供应商开放挂牌价；合同约定可以更低时勾选豁免' + fourEyesText('（需超管复核）', '')
    return false
  }
  loading.value = true
  try {
    const body: SalePriceInput = {
      price_in_micros_per_m: sale.in_micros_per_m,
      price_out_micros_per_m: sale.out_micros_per_m,
      price_cache_read_micros_per_m: sale.cache_read_micros_per_m,
      price_cache_write_micros_per_m: sale.cache_write_micros_per_m,
      floor_override: form.floor_override,
      reason: form.reason.trim(),
    }
    let r
    try {
      r = await requestSalePrice(props.poId, it.id, body, { silent: true })
    } catch (e) {
      // 单管理员模式下不符合自动通过条件，后端返回原因（409）；列出原因，勾选「已知悉」后确认生效
      if (!(e instanceof ApiError) || e.status !== 409 || !session.singleAdmin || !e.serverMessage.includes('自动通过的条件')) throw e
      emit('update:visible', false)
      void offerReview({
        title: '确认自营售价调整',
        tip: e.serverMessage.replace(/确认仍要调价.*$/, '') + '确认无误后生效，原因记入采购单时间线。',
        okText: '已知悉，确认生效',
        points: [
          { label: '采购行', value: `${props.poNo ?? ''} · ${it.model_code}` },
          { label: '当前售价', value: prices4Full(it.sale) },
          { label: '新售价', value: prices4Full(sale) },
          { label: '豁免售价下限', value: form.floor_override ? '是' : '否' },
          { label: '原因', value: form.reason.trim() },
        ],
        approve: () => requestSalePrice(props.poId, it.id, { ...body, confirm: true }, { silent: true }),
        successText: '已确认，按改价规则生效',
        laterText: '已取消，本次调价未提交',
      }).then((ok) => {
        if (ok) emit('done')
      })
      return true
    }
    // 符合规则的系统直接通过（按现有改价规则生效）；多人模式其余待财务复核，原因见采购单时间线
    if (r.status === 'approved') Message.success('已生效，按改价规则执行')
    else Message.success(fourEyesText(form.floor_override ? '已提交，豁免售价下限须超管复核' : '已提交，待财务复核', '已提交，待复核'))
    emit('done')
    return true
  } catch (e) {
    toastErr(e)
    return false
  } finally {
    loading.value = false
  }
}
</script>

<template>
  <a-modal :mask-closable="false" :visible="visible" title="调整自营售价" :width="620" :ok-text="fourEyesText('提交复核', '确认调价')" :ok-loading="loading" :on-before-ok="onOk" unmount-on-close @cancel="emit('update:visible', false)">
    <template v-if="item">
      <a-descriptions :column="1" size="small" bordered class="sp-desc">
        <a-descriptions-item label="采购行">{{ poNo }} · {{ item.model_code }} · @{{ item.source_short_code }}{{ item.exclusive ? '（独家）' : '' }}</a-descriptions-item>
        <a-descriptions-item label="采购价">{{ prices4Full(item.cost) }}</a-descriptions-item>
        <a-descriptions-item label="供应商开放挂牌价">{{ prices4Full(item.open_price) }}</a-descriptions-item>
        <a-descriptions-item label="当前售价">{{ prices4Full(item.sale) }}</a-descriptions-item>
      </a-descriptions>
      <div class="sp-unit">单位：元 / 百万 tokens，最多 4 位小数；缓存两项不填按输入价</div>
      <a-form layout="vertical" :model="form">
        <a-row :gutter="12">
          <a-col :span="12">
            <a-form-item label="输入价" required :validate-status="errors.in ? 'error' : undefined" :help="errors.in || undefined">
              <a-input v-model="form.in" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item label="输出价" required :validate-status="errors.out ? 'error' : undefined" :help="errors.out || undefined">
              <a-input v-model="form.out" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item label="缓存读取价" :validate-status="errors.cr ? 'error' : undefined" :help="errors.cr || undefined">
              <a-input v-model="form.cr" placeholder="同输入价" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item label="缓存写入价" :validate-status="errors.cw ? 'error' : undefined" :help="errors.cw || undefined">
              <a-input v-model="form.cw" placeholder="同输入价" />
            </a-form-item>
          </a-col>
        </a-row>
        <a-form-item v-if="!item.exclusive" :validate-status="errors.floor ? 'error' : undefined" :help="errors.floor || undefined">
          <a-checkbox v-model="form.floor_override">豁免售价下限（合同约定可低于供应商开放挂牌价{{ fourEyesText('，需超管复核', '') }}）</a-checkbox>
          <span v-if="floorHit && !form.floor_override" class="sp-warn">当前填写低于开放挂牌价</span>
        </a-form-item>
        <a-form-item label="调价原因" required :validate-status="errors.reason ? 'error' : undefined" :help="errors.reason || undefined">
          <a-textarea v-model="form.reason" :max-length="500" show-word-limit :auto-size="{ minRows: 2, maxRows: 4 }" />
        </a-form-item>
      </a-form>
      <div class="sp-unit">降价即时生效，涨价经公示期后生效；售价不得高于模型限价。</div>
    </template>
  </a-modal>
</template>

<style scoped>
.sp-desc { margin-bottom: 12px; }
.sp-unit { font-size: 12px; color: var(--st-text-3); margin-bottom: 8px; }
.sp-warn { margin-left: 8px; font-size: 12px; color: var(--st-warning); }
</style>
