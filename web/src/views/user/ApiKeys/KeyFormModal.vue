<script setup lang="ts">
/**
 * 创建 / 编辑 Key 弹窗（宽 560px）：名称、额度上限、可用模型、过期时间、来源偏好、安全与限额（IP 白名单、单 Key 并发上限）、备注。
 * 周期额度（每天 / 每周 / 每月，北京时间）、RPM / TPM 上限、预警阈值（默认 80%、100%）。
 * 创建：按钮转圈直到后端确认 Key 已建好并带上额度限制才返回（不展示半成品 Key）。
 * 来源偏好：全站没有官方直连挂牌时「此 Key 只用官方直连挂牌」置灰并注明（已保存为开启的仍可取消）；账户已开启时指向路由配置的高级设置。
 * 只有名称必填，新建时默认只显示名称（编辑时展开）；其余字段收进「高级设置」，收起时显示一行摘要（utils/keyFormSummary.ts），
 *   校验出错的字段在高级设置里时自动展开。
 * 首次创建需确认隐私披露（后端 400 next=disclosure_ack）：披露文字和勾选框放在「创建」按钮正上方，勾选后按钮才可点，随创建一起提交 disclosure_ack。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { IconDown, IconRight } from '@arco-design/web-vue/es/icon'
import { ADVANCED_ERROR_KEYS, keyFormSummary } from '@/utils/keyFormSummary'
import dayjs from 'dayjs'
import { createKey, updateKey, type ApiKey, type ApiKeyCreated, type ApiKeyPatch } from '@/api/console/keys'
import { isApiError } from '@/api/errors'
import { microToYuan, yuanToMicro } from '@/utils/format'
import { errMsg, type ModelOption } from '../Usage/util'
import { CONCURRENCY_MAX, CONCURRENCY_MIN, parseAllowlistText } from '@/utils/keyRoutes'
import { NO_OFFICIAL_TEXT, officialSwitchDisabled, useOfficialAvailability } from '@/composables/official'
import {
  DEFAULT_THRESHOLDS, MAX_THRESHOLDS, PERIOD_OPTIONS, RPM_MAX, TPM_LOW_WARN, TPM_MAX,
  budgetPatch, budgetPayload, microsToYuanInput, periodBelowUsed, periodSuffix, ppmToPercents, resetText, thresholdOptions as mkThresholdOptions,
  validateBudget, type QuotaPeriod,
} from '@/utils/keyBudget'

const props = defineProps<{
  visible: boolean
  /** 传入为编辑，不传为创建 */
  editing: ApiKey | null
  modelOptions: ModelOption[]
  modelsLoading?: boolean
  /** 账号级「只用官方直连」已开启 */
  accountOfficialOnly: boolean
  /** 首次创建（还没有任何 Key）时预先显示隐私披露确认 */
  firstKey: boolean
  /** 平台单 Key 默认每分钟请求上限（Key 列表接口返回；0 / null = 不限）。自定义 RPM 不能高于它 */
  platformRpm?: number | null
}>()

const emit = defineEmits<{
  'update:visible': [v: boolean]
  created: [k: ApiKeyCreated]
  updated: [k: ApiKey]
}>()

type ExpiryMode = 'never' | '30' | '90' | 'custom'

const { none: noOfficial } = useOfficialAvailability()
const officialDisabled = computed(() => officialSwitchDisabled(props.editing?.route_source === 'official_only', noOfficial.value))

const form = reactive({
  name: '',
  quotaMode: 'unlimited' as 'unlimited' | 'custom',
  quotaYuan: '',
  modelMode: 'all' as 'all' | 'some',
  models: [] as string[],
  expiryMode: 'never' as ExpiryMode,
  expiryDate: '' as string,
  officialOnly: false,
  remark: '',
  disclosureAck: false,
  ipMode: 'any' as 'any' | 'some',
  ipText: '',
  concMode: 'none' as 'none' | 'custom',
  concValue: undefined as number | undefined,
  period: 'none' as QuotaPeriod,
  periodYuan: '',
  rpm: undefined as number | undefined,
  tpm: undefined as number | undefined,
  thresholds: [...DEFAULT_THRESHOLDS] as number[],
})
// 固定候选 ∪ 这把 Key 现有的阈值（经接口设的 85% 等也显示为「85%」并可保留）
const thresholdOptions = computed(() => mkThresholdOptions(ppmToPercents(props.editing?.alert_thresholds_ppm ?? [])))
const rpmMax = computed(() => (props.platformRpm && props.platformRpm > 0 ? Math.min(RPM_MAX, props.platformRpm) : RPM_MAX))

function budgetForm() {
  return { period: form.period, limitYuan: form.periodYuan, rpm: form.rpm ?? null, tpm: form.tpm ?? null, thresholds: form.thresholds }
}
const errors = reactive<Record<string, string>>({})
const saving = ref(false)
/** 「高级设置」展开状态（每次打开弹窗收起） */
const advOpen = ref(false)
const needDisclosure = ref(false)

const isEdit = computed(() => !!props.editing)
const title = computed(() => (isEdit.value ? '编辑 Key' : '创建 Key'))

function reset() {
  for (const k of Object.keys(errors)) delete errors[k]
  const k = props.editing
  form.name = k?.name ?? ''
  form.remark = k?.remark ?? ''
  form.quotaMode = k?.quota_limit_micros != null ? 'custom' : 'unlimited'
  form.quotaYuan = k?.quota_limit_micros != null ? microToYuan(k.quota_limit_micros, 2, false) : ''
  form.modelMode = k?.model_scope ? 'some' : 'all'
  form.models = k?.model_scope ? [...k.model_scope] : []
  form.expiryMode = k?.expires_at ? 'custom' : 'never'
  form.expiryDate = k?.expires_at ? dayjs(k.expires_at).format('YYYY-MM-DD') : ''
  form.officialOnly = k ? k.route_source === 'official_only' : false
  form.disclosureAck = false
  form.ipMode = k?.ip_allowlist?.length ? 'some' : 'any'
  form.ipText = k?.ip_allowlist?.length ? k.ip_allowlist.join('\n') : ''
  form.concMode = k?.max_concurrency != null ? 'custom' : 'none'
  form.concValue = k?.max_concurrency ?? undefined
  form.period = k?.quota_period ?? 'none'
  form.periodYuan = k?.period_limit_micros != null ? microsToYuanInput(k.period_limit_micros) : ''
  form.rpm = k?.rpm_limit ?? undefined
  form.tpm = k?.tpm_limit ?? undefined
  form.thresholds = k ? ppmToPercents(k.alert_thresholds_ppm ?? []) : [...DEFAULT_THRESHOLDS]
  needDisclosure.value = !k && props.firstKey
  advOpen.value = !!k // 编辑时直接展开（从报错「去改」等入口进来多半要改高级设置里的项）
}

watch(
  () => props.visible,
  (v) => {
    if (v) reset()
  },
  { immediate: true },
)

/** 编辑时若额度低于已用，提示保存后立即不可用 */
const quotaBelowUsed = computed(() => {
  const k = props.editing
  if (!k || form.quotaMode !== 'custom') return false
  const m = yuanToMicro(form.quotaYuan)
  return m !== null && m <= BigInt(k.quota_used_micros)
})

const usedText = computed(() => (props.editing ? microToYuan(props.editing.quota_used_micros) : ''))

// 编辑周期额度时显示本周期已用与重置时间；新额度不高于本周期已用时提示
const periodUsedText = computed(() => {
  const k = props.editing
  if (!k?.period_usage || form.period !== k.quota_period) return ''
  return `本周期已用 ¥${microToYuan(k.period_usage.used_micros)}，${resetText(k.period_usage.reset_at)}`
})
const periodBelow = computed(() => periodBelowUsed({ period: form.period, limitYuan: form.periodYuan }, props.editing))
const tpmLow = computed(() => form.tpm != null && form.tpm < TPM_LOW_WARN)

function disabledDate(d?: Date) {
  return !!d && dayjs(d).isBefore(dayjs(), 'day')
}

function expiresAtISO(): string | null {
  switch (form.expiryMode) {
    case 'never':
      return null
    case '30':
    case '90':
      return dayjs().add(Number(form.expiryMode), 'day').endOf('day').toISOString()
    case 'custom':
      return dayjs(form.expiryDate).endOf('day').toISOString()
  }
}

function validate(): boolean {
  for (const k of Object.keys(errors)) delete errors[k]
  const name = form.name.trim()
  if (!name) errors.name = '请填写名称'
  else if ([...name].length > 30) errors.name = '名称最长 30 字'
  if (form.quotaMode === 'custom') {
    const s = form.quotaYuan.trim()
    const m = yuanToMicro(s)
    if (!s) errors.quota = '请填写额度上限'
    else if (m === null || !/^\d+(\.\d{1,2})?$/.test(s.replace(/,/g, ''))) errors.quota = '请输入金额，最多 2 位小数'
    else if (m <= 0n) errors.quota = '额度上限需大于 0'
    else if (m > 100_000_000n * 1_000_000n) errors.quota = '额度上限过大'
  }
  if (form.modelMode === 'some' && form.models.length === 0) errors.models = '请至少选择一个模型'
  if (form.expiryMode === 'custom') {
    if (!form.expiryDate) errors.expiry = '请选择过期日期'
    else if (dayjs(form.expiryDate).endOf('day').isBefore(dayjs())) errors.expiry = '过期时间必须晚于当前时间'
  }
  if (form.ipMode === 'some') {
    const r = parseAllowlistText(form.ipText)
    if (r.errors.length) errors.ip = r.errors.slice(0, 3).join('；') + (r.errors.length > 3 ? ` 等 ${r.errors.length} 处` : '')
    else if (r.items.length === 0) errors.ip = '请至少填一个 IP 或网段，或选「不限」'
  }
  if (form.concMode === 'custom') {
    const n = form.concValue
    if (n == null || !Number.isInteger(n) || n < CONCURRENCY_MIN || n > CONCURRENCY_MAX) errors.conc = `请填 ${CONCURRENCY_MIN}–${CONCURRENCY_MAX} 的整数`
  }
  Object.assign(errors, validateBudget(budgetForm(), { platformRpm: props.platformRpm, currentRpm: props.editing?.rpm_limit ?? null }))
  if ([...form.remark.trim()].length > 200) errors.remark = '备注最长 200 字'
  if (!isEdit.value && needDisclosure.value && !form.disclosureAck) errors.disclosure = '请先阅读并确认'
  if (ADVANCED_ERROR_KEYS.some((k) => errors[k])) advOpen.value = true
  return Object.keys(errors).length === 0
}

function allowlist(): string[] | null {
  if (form.ipMode !== 'some') return null
  const items = parseAllowlistText(form.ipText).items
  return items.length ? items : null
}
function concurrency(): number | null {
  return form.concMode === 'custom' && form.concValue != null ? form.concValue : null
}
/** 白名单条数（输入中） */
const ipCount = computed(() => (form.ipMode === 'some' ? parseAllowlistText(form.ipText).items.length : 0))
/** 「高级设置」收起时的一行摘要 */
const advSummary = computed(() => keyFormSummary({ ...form, ipCount: ipCount.value, officialOnly: form.officialOnly || props.accountOfficialOnly }))

function quotaMicros(): number | null {
  if (form.quotaMode !== 'custom') return null
  const m = yuanToMicro(form.quotaYuan)
  return m === null ? null : Number(m)
}

async function submit() {
  if (!validate()) return
  saving.value = true
  try {
    const remark = form.remark.trim() || null
    const scope = form.modelMode === 'some' ? [...form.models] : null
    const route = form.officialOnly ? 'official_only' : 'any'
    if (!props.editing) {
      const k = await createKey(
        {
          name: form.name.trim(),
          remark,
          quota_limit_micros: quotaMicros(),
          model_scope: scope,
          expires_at: expiresAtISO(),
          route_source: route,
          ip_allowlist: allowlist(),
          max_concurrency: concurrency(),
          ...budgetPayload(budgetForm()),
          disclosure_ack: needDisclosure.value ? form.disclosureAck : undefined,
        },
        { silent: true },
      )
      emit('created', k)
      emit('update:visible', false)
    } else {
      const k = props.editing
      const patch: ApiKeyPatch = {}
      if (form.name.trim() !== k.name) patch.name = form.name.trim()
      if (remark !== (k.remark ?? null)) patch.remark = remark
      const q = quotaMicros()
      if (q !== k.quota_limit_micros) patch.quota_limit_micros = q
      const sameScope = JSON.stringify(scope ? [...scope].sort() : null) === JSON.stringify(k.model_scope ? [...k.model_scope].sort() : null)
      if (!sameScope) patch.model_scope = scope
      const keepExpiry = form.expiryMode === 'custom' && k.expires_at && dayjs(k.expires_at).format('YYYY-MM-DD') === form.expiryDate
      if (!keepExpiry) {
        const e = expiresAtISO()
        if (e !== k.expires_at) patch.expires_at = e
      }
      if (route !== k.route_source) patch.route_source = route
      // 白名单按集合比较：后端返回规范形式，原样回显的条目不算修改；有改动时整组提交，保存后回显后端规范化的结果
      const al = allowlist()
      const sameAl = JSON.stringify(al ? [...al].map((x) => x.toLowerCase()).sort() : null) === JSON.stringify(k.ip_allowlist?.length ? [...k.ip_allowlist].map((x) => x.toLowerCase()).sort() : null)
      if (!sameAl) patch.ip_allowlist = al
      const cc = concurrency()
      if (cc !== (k.max_concurrency ?? null)) patch.max_concurrency = cc
      Object.assign(patch, budgetPatch(budgetForm(), k))
      if (Object.keys(patch).length === 0) {
        emit('update:visible', false)
        return
      }
      const nk = await updateKey(k.id, patch, { silent: true })
      Message.success('已保存，1 分钟内生效')
      emit('updated', nk)
      emit('update:visible', false)
    }
  } catch (e) {
    if (isApiError(e) && e.body?.next === 'disclosure_ack') {
      needDisclosure.value = true
      errors.disclosure = '请先阅读并勾选数据处理说明'
      return
    }
    const msg = errMsg(e, isEdit.value ? '保存失败，请重试' : '创建失败，请重试')
    if (msg) Message.error(isApiError(e) && (e.status === 0 || e.status >= 500) && !isEdit.value ? '创建失败，请重试' : msg)
  } finally {
    saving.value = false
  }
}

function close() {
  if (saving.value) return
  emit('update:visible', false)
}
</script>

<template>
  <a-modal
    :visible="visible"
    :title="title"
    :width="560"
    :mask-closable="false"
    unmount-on-close
    @cancel="close"
  >
    <a-form :model="form" layout="vertical" class="kf" @submit.prevent="submit">
      <a-form-item label="名称" required :validate-status="errors.name ? 'error' : undefined" :help="errors.name">
        <a-input v-model="form.name" :max-length="30" show-word-limit placeholder="如：生产-客服机器人" allow-clear />
      </a-form-item>

      <!-- 其余设置收进「高级设置」，收起时一行摘要 -->
      <button type="button" class="kf__adv" :aria-expanded="advOpen" @click="advOpen = !advOpen">
        <IconDown v-if="advOpen" /><IconRight v-else />
        <span class="kf__adv-t">高级设置</span>
        <span v-if="!advOpen" class="kf__adv-sum">{{ advSummary }}</span>
      </button>
      <div v-show="advOpen" class="kf__adv-body">

      <a-form-item label="总额度上限（累计，不重置）" :validate-status="errors.quota ? 'error' : undefined" :help="errors.quota">
        <div class="kf__col">
          <a-radio-group v-model="form.quotaMode" type="button">
            <a-radio value="unlimited">不限</a-radio>
            <a-radio value="custom">自定义</a-radio>
          </a-radio-group>
          <a-input v-if="form.quotaMode === 'custom'" v-model="form.quotaYuan" class="kf__amount" placeholder="例如 1000" allow-clear>
            <template #prefix>¥</template>
            <template #suffix>元</template>
          </a-input>
          <div class="kf__hint">达到上限后该 Key 的请求将被拒绝，不影响其他 Key。<template v-if="editing">已用 ¥{{ usedText }}。</template></div>
          <div v-if="quotaBelowUsed" class="kf__warn">上限不高于已用额度，保存后该 Key 会立即无法调用。</div>
        </div>
      </a-form-item>

      <a-form-item label="周期额度" :validate-status="errors.periodLimit ? 'error' : undefined" :help="errors.periodLimit">
        <div class="kf__col">
          <a-radio-group v-model="form.period" type="button">
            <a-radio v-for="o in PERIOD_OPTIONS" :key="o.value" :value="o.value">{{ o.label }}</a-radio>
          </a-radio-group>
          <a-input v-if="form.period !== 'none'" v-model="form.periodYuan" class="kf__amount" placeholder="例如 100" allow-clear>
            <template #prefix>¥</template>
            <template #suffix>{{ periodSuffix(form.period) }}</template>
          </a-input>
          <div class="kf__hint">按自然日 / 周（周一起）/ 月自动重置（北京时间），与总额度上限同时生效。<template v-if="periodUsedText">{{ periodUsedText }}。</template></div>
          <div v-if="periodBelow" class="kf__warn">每周期额度不高于本周期已用，保存后该 Key 在下次重置前会一直无法调用。</div>
        </div>
      </a-form-item>

      <a-form-item label="可用模型" :validate-status="errors.models ? 'error' : undefined" :help="errors.models">
        <div class="kf__col">
          <a-radio-group v-model="form.modelMode" type="button">
            <a-radio value="all">全部</a-radio>
            <a-radio value="some">指定</a-radio>
          </a-radio-group>
          <a-select
            v-if="form.modelMode === 'some'"
            v-model="form.models"
            :options="modelOptions"
            :loading="modelsLoading"
            multiple
            allow-search
            allow-clear
            :max-tag-count="4"
            placeholder="选择模型（在售的排在前面）"
          />
        </div>
      </a-form-item>

      <a-form-item label="过期时间" :validate-status="errors.expiry ? 'error' : undefined" :help="errors.expiry">
        <div class="kf__col">
          <a-radio-group v-model="form.expiryMode" type="button">
            <a-radio value="never">永不</a-radio>
            <a-radio value="30">30 天</a-radio>
            <a-radio value="90">90 天</a-radio>
            <a-radio value="custom">自定义日期</a-radio>
          </a-radio-group>
          <a-date-picker
            v-if="form.expiryMode === 'custom'"
            v-model="form.expiryDate"
            value-format="YYYY-MM-DD"
            :disabled-date="disabledDate"
            style="width: 200px"
            placeholder="选择日期（当天 23:59 过期）"
          />
        </div>
      </a-form-item>

      <a-form-item label="来源偏好">
        <div class="kf__col">
          <a-checkbox v-if="accountOfficialOnly" :model-value="true" disabled>此 Key 只用官方直连挂牌</a-checkbox>
          <a-checkbox v-else v-model="form.officialOnly" :disabled="officialDisabled">此 Key 只用官方直连挂牌</a-checkbox>
          <div v-if="accountOfficialOnly" class="kf__hint">账户已开启，对所有 Key 生效（可在<router-link to="/buy/routing?adv=1">路由配置</router-link>的高级设置中关闭）</div>
          <div v-else-if="officialDisabled" class="kf__hint">{{ NO_OFFICIAL_TEXT }}，开启后所有调用都会失败</div>
          <div class="kf__hint">来源为「中转」的挂牌，请求内容会经过卖家的中转站及其上游，平台无法保证这些环节不留存</div>
        </div>
      </a-form-item>

      <div class="kf__group">安全与限额</div>

      <a-form-item label="IP 白名单" :validate-status="errors.ip ? 'error' : undefined" :help="errors.ip">
        <div class="kf__col">
          <a-radio-group v-model="form.ipMode" type="button">
            <a-radio value="any">不限</a-radio>
            <a-radio value="some">指定</a-radio>
          </a-radio-group>
          <template v-if="form.ipMode === 'some'">
            <a-textarea
              v-model="form.ipText"
              :auto-size="{ minRows: 3, maxRows: 8 }"
              class="st-num"
              placeholder="一行一个，如&#10;203.0.113.7&#10;203.0.113.0/24&#10;2001:db8::/32"
            />
            <div class="kf__hint">支持 IPv4、IPv6 和 CIDR 网段，最多 50 条（已填 {{ ipCount }} 条）。请填写调用方服务器的出口公网 IP，设置后仅名单内的 IP 可使用该 Key。</div>
          </template>
        </div>
      </a-form-item>

      <a-form-item label="并发上限" :validate-status="errors.conc ? 'error' : undefined" :help="errors.conc">
        <div class="kf__col">
          <a-radio-group v-model="form.concMode" type="button">
            <a-radio value="none">不单独限制</a-radio>
            <a-radio value="custom">自定义</a-radio>
          </a-radio-group>
          <a-input-number
            v-if="form.concMode === 'custom'"
            v-model="form.concValue"
            :min="CONCURRENCY_MIN"
            :max="CONCURRENCY_MAX"
            :precision="0"
            class="kf__amount"
            placeholder="1–1000"
          >
            <template #suffix>个</template>
          </a-input-number>
          <div class="kf__hint">并发上限与账户并发上限同时生效，取较小值。</div>
        </div>
      </a-form-item>

      <a-form-item label="速率上限" :validate-status="errors.rpm || errors.tpm ? 'error' : undefined" :help="errors.rpm || errors.tpm">
        <div class="kf__row">
          <a-input-number v-model="form.rpm" :min="1" :max="rpmMax" :precision="0" class="kf__rate" placeholder="不限" allow-clear>
            <template #suffix>次 / 分钟</template>
          </a-input-number>
          <a-input-number v-model="form.tpm" :min="1" :max="TPM_MAX" :precision="0" class="kf__rate" placeholder="不限" allow-clear>
            <template #suffix>Token / 分钟</template>
          </a-input-number>
        </div>
        <div class="kf__hint">
          留空表示不单独限制<template v-if="platformRpm && platformRpm > 0">，平台默认上限为 {{ platformRpm.toLocaleString('en-US') }} 次/分钟，自定义值不能高于默认上限</template><template v-else>，仍受平台默认上限约束</template>。TPM 应不低于单次请求的最大输入 Token 数。
        </div>
        <div v-if="tpmLow" class="kf__warn">TPM 低于 {{ TPM_LOW_WARN.toLocaleString('en-US') }}，输入较长的请求可能无法通过。</div>
      </a-form-item>

      <a-form-item label="预警阈值" :validate-status="errors.thresholds ? 'error' : undefined" :help="errors.thresholds">
        <div class="kf__col">
          <a-select v-model="form.thresholds" :options="thresholdOptions" multiple allow-clear :limit="MAX_THRESHOLDS" placeholder="不预警" />
          <div class="kf__hint">额度使用达到所选比例时，按<router-link to="/account?tab=notify">通知设置</router-link>发送提醒，同一阈值每个周期仅提醒一次。</div>
        </div>
      </a-form-item>

      <a-form-item label="备注" :validate-status="errors.remark ? 'error' : undefined" :help="errors.remark">
        <a-input v-model="form.remark" :max-length="200" placeholder="选填" allow-clear />
      </a-form-item>
      </div>

    </a-form>
    <template #footer>
      <div v-if="!isEdit && needDisclosure" class="kf__ack">
        <a-checkbox v-model="form.disclosureAck">
          我已知悉：请求内容会经过所选卖家的接口及其上游。平台不保存请求和响应正文（内容未通过内容安全检查时，加密保存该次内容 6 个月，用于依法处置），但无法保证卖家及其上游不留存；处理敏感数据时可只用官方直连挂牌。
        </a-checkbox>
        <div v-if="errors.disclosure" class="kf__ack-err">{{ errors.disclosure }}</div>
      </div>
      <div class="kf__foot">
        <a-button @click="close">取消</a-button>
        <a-button type="primary" :loading="saving" :disabled="!isEdit && needDisclosure && !form.disclosureAck" @click="submit">
          {{ isEdit ? '保存' : '创建' }}
        </a-button>
      </div>
    </template>
  </a-modal>
</template>

<style scoped>
.kf :deep(.arco-form-item) { margin-bottom: 18px; }
.kf__col { display: flex; flex-direction: column; gap: 8px; width: 100%; }
.kf__amount { width: 220px; }
.kf__row { display: flex; gap: 8px; flex-wrap: wrap; width: 100%; }
.kf__rate { width: 200px; max-width: 100%; }
.kf__hint { font-size: 12px; color: var(--st-text-3); line-height: 18px; }
.kf__warn { font-size: 12px; color: var(--st-warning); }
.kf__group { font-size: 13px; font-weight: 600; color: var(--st-text-1); margin: 4px 0 12px; padding-top: 12px; border-top: 1px solid var(--st-table-line); }
.kf__ack { background: var(--st-warning-light); border-radius: 4px; padding: 8px 12px; font-size: 13px; text-align: left; margin-bottom: 12px; }
.kf__ack-err { font-size: 12px; color: var(--st-danger); margin-top: 4px; }
.kf__foot { display: flex; justify-content: flex-end; gap: 8px; }
.kf__adv { display: flex; align-items: center; gap: 6px; width: 100%; margin: 0 0 14px; padding: 6px 0; border: 0; border-top: 1px solid var(--st-table-line); background: transparent; color: var(--st-text-1); font-size: 13px; text-align: left; cursor: pointer; }
.kf__adv-t { font-weight: 600; white-space: nowrap; }
.kf__adv-sum { min-width: 0; color: var(--st-text-3); font-size: 12px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
</style>
