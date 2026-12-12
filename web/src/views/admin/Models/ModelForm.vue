<script setup lang="ts">
/**
 * 新增 / 编辑模型（抽屉 760px）。金额按「元 / 百万 tokens」输入，提交时换成微元整数；比例按 % 输入，提交时换成 ppm。
 * 价格两列；官方参考价是按折算汇率折成人民币后存的（模型表 ref_currency），输入框前缀固定「¥」，
 * 选了外币标价时每项下面显示按汇率折回的原币价，便于和厂商公布价对照；成本基准价是美元，前缀「$」，与参考价之间加分隔线；
 * 校验错误逐项显示在各自输入框下面。
 * 编辑只提交改动过的字段（PATCH 字段级）。平台指导价由系统每日计算，本页只读。
 * 新建时不能指定验真基线、计量改判必须关闭；采集不到基线的模型不能开放上架。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { createModel, listBaselines, patchModel, type Baseline, type CatalogModel, type ModelInput } from '@/api/admin/models'
import UnitPrice from '@/components/UnitPrice.vue'
import { microToYuan, microToUnitPrice, yuanToMicro } from '@/utils/format'
import { MODEL_KINDS, isEmbedLike, kindBillingNote, kindEndpoints, kindLabel, type ModelKind } from '@/utils/model-kind'
import { COST_BASIS_KEYS, COST_BASIS_LABELS, costBasisForm, parseCostBasis } from './cost-basis'
import { refLabelProblem } from '@/utils/legal'
import { useUnsavedGuard } from '@/composables/unsaved'
import { refOrigHint } from './ref-price'

const props = defineProps<{ visible: boolean; model: CatalogModel | null; /** 从「待收录模型」加入目录时预填的模型名 */ presetCode?: string }>()
const emit = defineEmits<{ (e: 'update:visible', v: boolean): void; (e: 'saved', m: CatalogModel): void }>()

const KNOWN_CAPS: { key: string; label: string }[] = [
  { key: 'stream', label: '流式输出' },
  { key: 'tools', label: '工具调用' },
  { key: 'json_mode', label: 'JSON 输出' },
  { key: 'vision', label: '图片输入' },
  { key: 'messages_native', label: 'Anthropic 原生协议' },
]

const editing = computed(() => !!props.model)
const form = reactive({
  model_code: '',
  display_name: '',
  vendor: '',
  origin: 'overseas' as 'domestic' | 'overseas',
  kind: 'chat' as ModelKind,
  aliases: [] as string[],
  ref_in: '',
  ref_out: '',
  ref_cache_read: '',
  ref_cache_write: '',
  ref_currency: 'USD',
  ref_fx_rate: '',
  ref_source: '',
  ref_note: '',
  ref_date: '',
  cap_pct: 100 as number | undefined,
  floor_pct: 20 as number | undefined,
  context_length: undefined as number | undefined,
  max_output_tokens: undefined as number | undefined,
  caps: [] as string[],
  extra_caps: {} as Record<string, boolean>,
  count_method: 'ratio' as 'ratio' | 'tokenizer',
  tokenizer: '',
  meter_rebill: false,
  featured: false,
  baseline_version: '',
  filing_no: '',
  reason: '',
})
/** 成本基准价（美元 / 百万 tokens），见 cost-basis.ts */
const basis = reactive(costBasisForm(null))
const errors = reactive<Record<string, string>>({})
const saving = ref(false)
const baselines = ref<Baseline[]>([])
/** 改过未保存时关闭、离开页面先确认 */
const guard = useUnsavedGuard(() => [form, basis], { active: () => props.visible })

function unitYuan(v: number | null | undefined) {
  return v === null || v === undefined ? '' : microToUnitPrice(v).replace(/,/g, '')
}

watch(
  () => props.visible,
  async (v) => {
    if (!v) return
    for (const k of Object.keys(errors)) delete errors[k]
    const m = props.model
    Object.assign(form, {
      model_code: m?.model_code ?? props.presetCode ?? '',
      display_name: m?.display_name ?? '',
      vendor: m?.vendor ?? '',
      origin: m?.origin ?? 'overseas',
      kind: m?.kind ?? 'chat',
      aliases: [...(m?.aliases ?? [])],
      ref_in: unitYuan(m?.ref_price_in_micros_per_m),
      ref_out: unitYuan(m?.ref_price_out_micros_per_m),
      ref_cache_read: unitYuan(m?.ref_price_cache_read_micros_per_m),
      ref_cache_write: unitYuan(m?.ref_price_cache_write_micros_per_m),
      ref_currency: m?.ref_currency ?? 'USD',
      ref_fx_rate: m?.ref_fx_rate ?? '',
      ref_source: m?.ref_source ?? '',
      ref_note: m?.ref_note ?? '',
      ref_date: m?.ref_date ?? '',
      cap_pct: m ? m.cap_ratio_ppm / 10_000 : 100,
      floor_pct: m ? m.floor_ratio_ppm / 10_000 : 20,
      context_length: m?.context_length ?? undefined,
      max_output_tokens: m?.max_output_tokens ?? undefined,
      caps: Object.entries(m?.capabilities ?? { stream: true }).filter(([k, v]) => v && KNOWN_CAPS.some((c) => c.key === k)).map(([k]) => k),
      extra_caps: Object.fromEntries(Object.entries(m?.capabilities ?? {}).filter(([k]) => !KNOWN_CAPS.some((c) => c.key === k))),
      count_method: m?.count_method ?? 'ratio',
      tokenizer: m?.tokenizer ?? '',
      meter_rebill: m?.meter_rebill ?? false,
      featured: m?.featured ?? false,
      baseline_version: m?.baseline_version ?? '',
      filing_no: m?.filing_no ?? '',
      reason: '',
    })
    Object.assign(basis, costBasisForm(m))
    guard.markClean()
    baselines.value = []
    if (m) {
      try {
        baselines.value = (await listBaselines({ model_code: m.model_code, page_size: 50 }, { silent: true })).items
      } catch {
        baselines.value = []
      }
    }
  },
)

/** 元 / 百万 tokens → 微元 / 百万 tokens；最多 4 位小数 */
function toUnitMicros(s: string, field: string, label: string): number | null {
  const t = s.trim()
  if (!t) return 0
  if (!/^\d+(\.\d{1,4})?$/.test(t)) {
    errors[field] = `${label}最多 4 位小数`
    return null
  }
  const v = yuanToMicro(t)
  return v === null ? null : Number(v)
}

function build(): ModelInput | null {
  for (const k of Object.keys(errors)) delete errors[k]
  if (!editing.value && !/^[a-z0-9][a-z0-9._-]{0,63}$/.test(form.model_code.trim())) errors.model_code = '只能包含小写字母、数字和 . _ -，以字母或数字开头，最长 64 个字符'
  if (!form.display_name.trim() || form.display_name.trim().length > 64) errors.display_name = '展示名必填，最长 64 字'
  if (!form.vendor.trim() || form.vendor.trim().length > 32) errors.vendor = '厂商必填，最长 32 字'
  const rin = toUnitMicros(form.ref_in, 'ref_in', '输入价')
  const rout = toUnitMicros(form.ref_out, 'ref_out', '输出价')
  const rcr = toUnitMicros(form.ref_cache_read, 'ref_cache_read', '缓存读价')
  const rcw = toUnitMicros(form.ref_cache_write, 'ref_cache_write', '缓存写价')
  if (rin === 0 && rout === 0) errors.ref_in = '参考输入价、输出价不能都为 0（限价以参考价为基准）'
  const cur = form.ref_currency.trim().toUpperCase()
  if (!/^[A-Z]{3}$/.test(cur)) errors.ref_currency = '标价币种须为三位大写代码，如 CNY、USD'
  if (cur !== 'CNY' && !form.ref_fx_rate.trim()) errors.ref_fx_rate = '外币标价须填写折算汇率'
  if (form.ref_fx_rate.trim() && !/^\d{1,6}(\.\d{1,6})?$/.test(form.ref_fx_rate.trim())) errors.ref_fx_rate = '须为正数，最多 6 位整数、6 位小数'
  const labelErr = refLabelProblem(form.ref_source)
  if (labelErr) errors.ref_source = labelErr
  if (form.cap_pct === undefined || form.floor_pct === undefined) errors.cap_pct = '限价比例必填'
  else if (form.floor_pct < 0 || form.cap_pct < form.floor_pct) errors.cap_pct = '上限比例不能低于下限比例，下限不能为负'
  if (form.context_length !== undefined && form.max_output_tokens !== undefined && form.max_output_tokens > form.context_length) errors.max_output_tokens = '输出上限不能大于上下文长度'
  if (form.count_method === 'tokenizer' && !form.tokenizer.trim()) errors.tokenizer = '计数方法为分词器时须填写分词器'
  const cb = parseCostBasis(basis)
  Object.assign(errors, cb.errors)
  if (Object.keys(errors).length) return null

  const caps: Record<string, boolean> = { ...form.extra_caps }
  for (const c of KNOWN_CAPS) caps[c.key] = form.caps.includes(c.key)
  const full: ModelInput = {
    display_name: form.display_name.trim(),
    vendor: form.vendor.trim(),
    origin: form.origin,
    kind: form.kind,
    aliases: form.aliases.map((a) => a.trim()).filter(Boolean),
    ref_price_in_micros_per_m: rin!,
    ref_price_out_micros_per_m: rout!,
    ref_price_cache_read_micros_per_m: rcr!,
    ref_price_cache_write_micros_per_m: rcw!,
    ref_currency: cur,
    ref_fx_rate: cur === 'CNY' ? null : form.ref_fx_rate.trim() || null,
    ref_source: form.ref_source.trim() || null,
    ref_note: form.ref_note.trim() || null,
    ref_date: form.ref_date || null,
    cap_ratio_ppm: Math.round((form.cap_pct ?? 0) * 10_000),
    floor_ratio_ppm: Math.round((form.floor_pct ?? 0) * 10_000),
    context_length: form.context_length ?? null,
    max_output_tokens: form.max_output_tokens ?? null,
    capabilities: caps,
    count_method: form.count_method,
    tokenizer: form.count_method === 'tokenizer' ? form.tokenizer.trim() : null,
    meter_rebill: form.meter_rebill,
    featured: form.featured,
    filing_no: form.filing_no.trim() || null,
    ...cb.values!,
  }
  if (!editing.value) return { ...full, model_code: form.model_code.trim(), meter_rebill: false }
  // 只提交改动的字段
  const m = props.model!
  const diff: ModelInput = {}
  const stable = (x: unknown): string =>
    x && typeof x === 'object' && !Array.isArray(x)
      ? JSON.stringify(Object.fromEntries(Object.entries(x as Record<string, unknown>).filter(([, v]) => v !== false).sort(([a], [b]) => a.localeCompare(b))))
      : JSON.stringify(x ?? null)
  const same = (a: unknown, b: unknown) => stable(a) === stable(b)
  for (const [k, v] of Object.entries(full) as [keyof ModelInput, unknown][]) {
    const old = k === 'ref_fx_rate' ? m.ref_fx_rate : (m as unknown as Record<string, unknown>)[k]
    if (k === 'ref_fx_rate' && old !== null && v !== null && Number(old) === Number(v)) continue
    if (!same(old, v)) (diff as Record<string, unknown>)[k] = v
  }
  if ((form.baseline_version || null) !== (m.baseline_version ?? null)) diff.baseline_version = form.baseline_version || null
  return diff
}

async function onSave() {
  const body = build()
  if (!body) return false
  if (editing.value && !Object.keys(body).length) {
    Message.info('没有改动')
    return false
  }
  if (form.reason.trim()) body.reason = form.reason.trim()
  saving.value = true
  try {
    const m = editing.value ? await patchModel(props.model!.model_code, body) : await createModel(body as ModelInput & { model_code: string })
    Message.success(editing.value ? '已保存' : '已新增模型。登记验真基线后可开放上架')
    guard.markClean()
    emit('saved', m)
    emit('update:visible', false)
  } catch {
    /* 已提示 */
  } finally {
    saving.value = false
  }
  return false
}

/** 参考价输入框下面的提示：外币标价时按汇率折回原币价（如「≈ USD 3.0000」），否则空 */
const origHint = (v: string) => refOrigHint(v, form.ref_currency, form.ref_fx_rate)
/** 参考价各项：字段、标签、占位 */
const REF_FIELDS = [
  { key: 'ref_in', label: '输入', required: true, ph: '21.60' },
  { key: 'ref_out', label: '输出', required: true, ph: '108.00' },
  { key: 'ref_cache_read', label: '缓存读', required: false, ph: '0' },
  { key: 'ref_cache_write', label: '缓存写', required: false, ph: '0' },
] as const

const capRange = computed(() => {
  const m = props.model
  if (!m) return null
  return m
})
</script>

<template>
  <a-drawer :visible="visible" width="min(760px, 100vw)" :title="editing ? `编辑模型　${model?.model_code}` : '新增模型'" :ok-loading="saving" ok-text="保存" unmount-on-close
    :mask-closable="false" :on-before-cancel="guard.beforeCancel(() => emit('update:visible', false))"
    @before-ok="onSave" @cancel="emit('update:visible', false)">
    <a-form :model="form" layout="vertical" class="mf">
      <div class="st-section-title">基本信息</div>
      <a-row :gutter="12">
        <a-col :span="12">
          <a-form-item label="统一模型名" required :validate-status="errors.model_code ? 'error' : undefined" :help="errors.model_code || (editing ? '不可修改' : '小写字母、数字、. _ -')">
            <a-input v-model="form.model_code" :disabled="editing" placeholder="如 claude-sonnet-4" />
          </a-form-item>
        </a-col>
        <a-col :span="12">
          <a-form-item label="展示名" required :validate-status="errors.display_name ? 'error' : undefined" :help="errors.display_name">
            <a-input v-model="form.display_name" placeholder="如 Claude Sonnet 4" :max-length="64" />
          </a-form-item>
        </a-col>
        <a-col :span="12">
          <a-form-item label="厂商" required :validate-status="errors.vendor ? 'error' : undefined" :help="errors.vendor">
            <a-input v-model="form.vendor" placeholder="如 Anthropic" :max-length="32" />
          </a-form-item>
        </a-col>
        <a-col :span="12">
          <a-form-item label="产地" required>
            <a-radio-group v-model="form.origin" type="button"><a-radio value="domestic">境内</a-radio><a-radio value="overseas">境外</a-radio></a-radio-group>
          </a-form-item>
        </a-col>
        <a-col :span="24">
          <!-- 模型类型决定网关接受的接口与计费口径；有未下架挂牌时后端拒绝修改 -->
          <a-form-item label="模型类型" required
            :help="`接口：${kindEndpoints(form.kind).join('、')}${isEmbedLike(form.kind) ? '；' + kindBillingNote(form.kind) + '，参考输出价可填 0' : ''}${editing && (model?.listed_count ?? 0) > 0 ? '；有挂牌时不能修改' : ''}`">
            <a-radio-group v-model="form.kind" type="button">
              <a-radio v-for="k in MODEL_KINDS" :key="k" :value="k">{{ kindLabel(k) }}</a-radio>
            </a-radio-group>
          </a-form-item>
        </a-col>
        <a-col :span="24">
          <a-form-item label="别名" help="买家请求里写别名等同于统一模型名；全表唯一，回车添加">
            <a-input-tag v-model="form.aliases" placeholder="如 claude-sonnet-4-20250514" allow-clear unique-value />
          </a-form-item>
        </a-col>
      </a-row>

      <div class="st-section-title">官方参考价（人民币 元 / 百万 tokens，限价基准）</div>
      <a-row :gutter="12">
        <a-col :span="12">
          <a-form-item label="标价币种" :validate-status="errors.ref_currency ? 'error' : undefined" :help="errors.ref_currency || '厂商公布价的币种；外币价按折算汇率折成人民币后填写下面的参考价'">
            <a-select v-model="form.ref_currency" allow-create><a-option>CNY</a-option><a-option>USD</a-option><a-option>EUR</a-option></a-select>
          </a-form-item>
        </a-col>
        <a-col :span="12">
          <a-form-item label="折算汇率" :required="form.ref_currency !== 'CNY'" :validate-status="errors.ref_fx_rate ? 'error' : undefined" :help="errors.ref_fx_rate || (form.ref_currency === 'CNY' ? '人民币标价不需要汇率' : `1 ${form.ref_currency} 折合人民币`)">
            <a-input v-model="form.ref_fx_rate" :disabled="form.ref_currency === 'CNY'" placeholder="7.2" />
          </a-form-item>
        </a-col>
        <a-col v-for="f in REF_FIELDS" :key="f.key" :span="12">
          <a-form-item :label="f.label" :required="f.required" :validate-status="errors[f.key] ? 'error' : undefined" :help="errors[f.key] || origHint(form[f.key])">
            <a-input v-model="form[f.key]" :placeholder="f.ph"><template #prefix>¥</template></a-input>
          </a-form-item>
        </a-col>
        <a-col :span="12"><a-form-item label="采集日期"><a-date-picker v-model="form.ref_date" style="width: 100%" :disabled-date="(d?: Date) => !!d && d.getTime() > Date.now()" /></a-form-item></a-col>
        <a-col :span="12"><a-form-item label="对外来源" :validate-status="errors.ref_source ? 'error' : undefined" :help="errors.ref_source || '前台悬停显示的短标签，不含网址与待办；来源、采集日期（外币另需汇率）均已填写时，前台才显示划线参考价'"><a-input v-model="form.ref_source" placeholder="DeepSeek 官网" :max-length="40" /></a-form-item></a-col>
        <a-col :span="24"><a-form-item label="内部备注" help="仅后台可见：取价页地址、取价方式、待核对事项"><a-textarea v-model="form.ref_note" :auto-size="{ minRows: 1, maxRows: 4 }" :max-length="1000" placeholder="例如 https://api-docs.deepseek.com/zh-cn/quick_start/pricing，高峰时段刊例价" /></a-form-item></a-col>
      </a-row>
      <div v-if="editing && model" class="mf-note">
        平台指导价（系统按近 7 天成交量加权均价每日计算，只读）：输入 <UnitPrice :value="model.guide_price_in_micros_per_m" bare />，输出 <UnitPrice :value="model.guide_price_out_micros_per_m" bare />
        <span v-if="model.guide_price_is_default">（暂无成交，等于参考价）</span>
      </div>

      <a-divider class="mf-divider" />
      <div class="st-section-title">成本基准价（美元 $ / 百万 tokens）</div>
      <div class="mf-note mf-note-top">上游中转按美元标准价 × 倍率计费；Claude、GPT 填官方美元价；人民币定价模型填 Sub2API 默认价格表的美元价，不要用人民币价换算。未填写时，上游平台挂牌的成本显示「未知」。</div>
      <a-row :gutter="12">
        <a-col v-for="k in COST_BASIS_KEYS" :key="k" :span="12">
          <a-form-item :label="COST_BASIS_LABELS[k]" :validate-status="errors['cb_' + k] ? 'error' : undefined" :help="errors['cb_' + k]">
            <a-input v-model="basis[k]" :placeholder="k === 'in' ? '3' : k === 'out' ? '15' : ''"><template #prefix>$</template></a-input>
          </a-form-item>
        </a-col>
        <a-col :span="12">
          <a-form-item label="基准价来源" :validate-status="errors.cb_source ? 'error' : undefined" :help="errors.cb_source || '如厂商官网价格页地址、Sub2API 默认价格表'">
            <a-input v-model="basis.source" :max-length="200" placeholder="厂商官网价格页" />
          </a-form-item>
        </a-col>
        <a-col :span="12">
          <a-form-item label="基准价日期" :validate-status="errors.cb_date ? 'error' : undefined" :help="errors.cb_date">
            <a-date-picker v-model="basis.date" style="width: 100%" :disabled-date="(d?: Date) => !!d && d.getTime() > Date.now()" />
          </a-form-item>
        </a-col>
      </a-row>
      <a-divider class="mf-divider" />

      <div class="st-section-title">限价比例（相对官方参考价）</div>
      <a-row :gutter="12">
        <a-col :span="12">
          <a-form-item label="下限 %" required :validate-status="errors.cap_pct ? 'error' : undefined" :help="errors.cap_pct">
            <a-input-number v-model="form.floor_pct" :min="0" :max="1000" :precision="2" />
          </a-form-item>
        </a-col>
        <a-col :span="12"><a-form-item label="上限 %" required><a-input-number v-model="form.cap_pct" :min="0" :max="1000" :precision="2" /></a-form-item></a-col>
      </a-row>
      <div v-if="capRange && editing" class="mf-note">
        当前限价：输入 <UnitPrice :value="capRange.price_floor_in_micros_per_m" bare /> – <UnitPrice :value="capRange.price_cap_in_micros_per_m" bare />，
        输出 <UnitPrice :value="capRange.price_floor_out_micros_per_m" bare /> – <UnitPrice :value="capRange.price_cap_out_micros_per_m" bare />；低余额阈值 ¥{{ microToYuan(capRange.low_balance_threshold_micros) }}
      </div>

      <div class="st-section-title">能力与计量</div>
      <a-row :gutter="12">
        <a-col :span="12"><a-form-item label="上下文长度（tokens）"><a-input-number v-model="form.context_length" :min="1" placeholder="200000" /></a-form-item></a-col>
        <a-col :span="12">
          <a-form-item label="输出上限（tokens）" :validate-status="errors.max_output_tokens ? 'error' : undefined" :help="errors.max_output_tokens">
            <a-input-number v-model="form.max_output_tokens" :min="1" placeholder="32000" />
          </a-form-item>
        </a-col>
        <a-col :span="24">
          <a-form-item label="能力声明" help="验真时逐项检测，声明支持但实际不支持的判定为不通过">
            <a-checkbox-group v-model="form.caps"><a-checkbox v-for="c in KNOWN_CAPS" :key="c.key" :value="c.key">{{ c.label }}</a-checkbox></a-checkbox-group>
          </a-form-item>
        </a-col>
        <a-col :span="12">
          <a-form-item label="计数方法">
            <a-radio-group v-model="form.count_method" type="button"><a-radio value="ratio">按比例估算</a-radio><a-radio value="tokenizer">分词器</a-radio></a-radio-group>
          </a-form-item>
        </a-col>
        <a-col :span="12">
          <a-form-item v-if="form.count_method === 'tokenizer'" label="分词器" required :validate-status="errors.tokenizer ? 'error' : undefined" :help="errors.tokenizer">
            <a-input v-model="form.tokenizer" placeholder="如 cl100k_base" :max-length="64" />
          </a-form-item>
        </a-col>
        <a-col :span="24">
          <a-form-item label="按平台计数计费" :help="editing ? '上游上报用量超出允许误差时，按平台计数计费。' : '新建模型须先完成计数校准，之后方可开启'">
            <a-switch v-model="form.meter_rebill" :disabled="!editing" />
          </a-form-item>
        </a-col>
        <!-- 实时价格页精选 -->
        <a-col :span="24">
          <a-form-item label="实时价格页精选" help="开启后该模型优先展示在实时价格页（需有在售挂牌和官方参考价）；其余按近 24 小时成交量补足。">
            <a-switch v-model="form.featured" />
          </a-form-item>
        </a-col>
        <a-col v-if="editing" :span="24">
          <a-form-item label="验真基线版本" :help="baselines.length ? '未登记验真基线的模型不能上架；有在售挂牌时不能清空' : '未登记验真基线的模型不能上架'">
            <a-select v-model="form.baseline_version" allow-clear placeholder="选择已登记的基线">
              <a-option v-for="b in baselines" :key="b.id" :value="b.version">{{ b.version }}（{{ b.tokenizer_sample_count }} 个样本{{ b.active ? '，当前' : '' }}）</a-option>
            </a-select>
          </a-form-item>
        </a-col>
        <a-col :span="24">
          <a-form-item label="备案号 / 上线编号" help="在模型详情页公示，未填写时显示「未公示备案号」">
            <a-input v-model="form.filing_no" :max-length="64" />
          </a-form-item>
        </a-col>
        <a-col :span="24">
          <a-form-item label="变更说明">
            <a-textarea v-model="form.reason" :max-length="500" :auto-size="{ minRows: 2, maxRows: 4 }" placeholder="如：厂商 11 月调价" />
          </a-form-item>
        </a-col>
      </a-row>
    </a-form>
  </a-drawer>
</template>

<style scoped>
.mf :deep(.st-section-title) { margin-top: 8px; }
.mf-note { font-size: 12px; color: var(--st-text-3); margin: -8px 0 16px; }
.mf-note-top { margin: 0 0 12px; }
.mf-divider { margin: 4px 0 16px; }
</style>
