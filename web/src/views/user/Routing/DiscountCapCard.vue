<script setup lang="ts">
/**
 * 折扣上限卡片：按厂商设「最高 N 折」（1～10 折，步长 0.5；10 折 = 不限）。
 * 挂牌单价超过该模型官方参考价 × N / 10 的不参与路由；没有官方参考价的模型不受限。查看态列出每个厂商的上限，点「编辑」改、「保存」提交。
 * 账号级与 Key 级（单独设置）共用；保存由父组件调接口（emit save，传完整的 vendor_caps，10 折的厂商不出现）。
 */
import { computed, reactive, ref } from 'vue'
import type { VendorCaps, VendorRow } from '@/api/console/routing'
import { DISCOUNT_MAX, DISCOUNT_MIN, DISCOUNT_STEP, discountText, discountsToCaps, ratioToDiscount, vendorRows } from '@/utils/routePrefs'

const props = defineProps<{
  vendors: VendorRow[] | null | undefined
  /** 当前生效的折扣上限（null = 不限） */
  caps: VendorCaps | null | undefined
  saving?: boolean
  /** 标题右侧的一句来源说明（Key 级用：「继承账户设置」等） */
  note?: string
}>()
const emit = defineEmits<{ save: [caps: VendorCaps] }>()

const editing = ref(false)
const draft = reactive<Record<string, number>>({})
const rows = computed(() => vendorRows(props.vendors, props.caps))
const anySet = computed(() => rows.value.some((r) => ratioToDiscount(props.caps?.[r.vendor]) < DISCOUNT_MAX))

function startEdit() {
  for (const k of Object.keys(draft)) delete draft[k]
  for (const r of rows.value) draft[r.vendor] = ratioToDiscount(props.caps?.[r.vendor])
  editing.value = true
}
function cancel() {
  editing.value = false
}
function save() {
  emit('save', discountsToCaps(draft))
}
/** 父组件保存成功后调用 */
function done() {
  editing.value = false
}
defineExpose({ done })
</script>

<template>
  <div class="dcc">
    <div class="dcc__head">
      <span class="dcc__t">折扣上限</span>
      <a-tag v-if="anySet && !editing" size="small" class="st-tag st-tag--blue">已设置</a-tag>
      <span v-if="note" class="dcc__note">{{ note }}</span>
      <span class="dcc__sp" />
      <template v-if="editing">
        <a-button size="small" :disabled="saving" @click="cancel">取消</a-button>
        <a-button size="small" type="primary" :loading="saving" @click="save">保存</a-button>
      </template>
      <a-button v-else size="small" :disabled="!rows.length" @click="startEdit">编辑</a-button>
    </div>
    <p class="dcc__p">实际单价不超过官方价的指定折扣；上限越低，可用挂牌越少。</p>
    <div v-if="!rows.length" class="dcc__muted">当前没有在售的模型。</div>
    <div v-for="r in rows" :key="r.vendor" class="dcc__row">
      <span class="dcc__v">{{ r.vendor }}</span>
      <template v-if="editing">
        <span class="dcc__k">最高</span>
        <a-input-number
          v-model="draft[r.vendor]"
          size="small"
          mode="button"
          :min="DISCOUNT_MIN"
          :max="DISCOUNT_MAX"
          :step="DISCOUNT_STEP"
          :precision="1"
          class="dcc__num"
        />
        <span class="dcc__k">折</span>
        <span v-if="(draft[r.vendor] ?? DISCOUNT_MAX) >= DISCOUNT_MAX" class="dcc__muted">不限</span>
      </template>
      <span v-else class="dcc__val" :class="{ 'dcc__val--on': discountText(caps?.[r.vendor]) !== '不限' }">{{ discountText(caps?.[r.vendor]) }}</span>
      <a-tooltip v-if="r.models > 0 && r.ref_models === 0" content="该厂商的模型暂无官方参考价，不受折扣上限限制">
        <span class="dcc__muted dcc__hint">暂无官方参考价</span>
      </a-tooltip>
      <span v-else-if="r.models === 0" class="dcc__muted dcc__hint">当前无在售模型</span>
    </div>
  </div>
</template>

<style scoped>
.dcc { border: 1px solid var(--st-table-line); border-radius: var(--st-radius-card, 6px); padding: 14px 16px; }
.dcc__head { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.dcc__t { font-size: 14px; font-weight: 600; color: var(--st-text-1); }
.dcc__note { font-size: 12px; color: var(--st-text-3); }
.dcc__sp { flex: 1; }
.dcc__p { margin: 6px 0 10px; font-size: 13px; color: var(--st-text-2); line-height: 20px; }
.dcc__row { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; min-height: 32px; font-size: 13px; }
.dcc__v { min-width: 140px; color: var(--st-text-1); }
.dcc__k { color: var(--st-text-3); }
.dcc__num { width: 128px; }
.dcc__val { color: var(--st-text-3); }
.dcc__val--on { color: var(--st-text-1); font-weight: 500; }
.dcc__muted { color: var(--st-text-3); font-size: 12px; }
.dcc__hint { margin-left: 4px; }
</style>
