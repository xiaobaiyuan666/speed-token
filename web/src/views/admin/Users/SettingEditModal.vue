<script setup lang="ts">
/**
 * 修改一项系统设置（系统设置列表与审批面板共用）：写审计；
 * 标记为需复核的设置和资金门槛项生成待复核单，由另一名超管复核后生效；
 * 单管理员模式开着时这些项也保存即生效（后端照记一张已通过的复核单）。
 * 金额按元、比例按 % 填（utils/settings-format.ts 精确换算成微元 / ppm）；修改原因只对资金门槛类、复核类必填，
 * 其余选填（没填按 DEFAULT_REASON 提交，后端要求原因）。枚举类文本项用中文下拉；结构化配置用 JSON 文本框，可一键恢复默认值。
 * 设置键与原始值只在开发环境的「高级信息」里显示。
 */
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { putSettings, type SystemSetting } from '@/api/admin/users'
import { useAdminSessionStore } from '@/stores/admin-session'
import {
  DEFAULT_REASON,
  SETTING_ENUMS,
  UNIT_SUFFIX,
  cleanDescription,
  fromInputText,
  reasonRequired,
  settingKind,
  settingUnit,
  showSetting,
  toInputText,
  unitHint,
} from '@/utils/settings-format'
import { fourEyesText, toastErr } from '../admin2/helpers'
import ReasonModal from '@/components/ReasonModal.vue'

const props = defineProps<{ visible: boolean; setting: SystemSetting | null; /** 打开时直接把开关切到这个值（面板上点「打开 / 关闭」） */ preset?: boolean | null }>()
const emit = defineEmits<{ 'update:visible': [boolean]; saved: [SystemSetting[]] }>()
const session = useAdminSessionStore()
/** 单管理员模式的开关键：改了以后同步到会话，各页的复核按钮立即跟随 */
const SINGLE_ADMIN_KEY = 'approval_single_admin'

const boolVal = ref(false)
const intText = ref('')
const jsonVal = ref('')
const valueError = ref('')
const kind = computed(() => (props.setting ? settingKind(props.setting) : 'json'))
const unit = computed(() => (props.setting ? settingUnit(props.setting) : 'none'))
const needReason = computed(() => (props.setting ? reasonRequired(props.setting) : true))
const isDev = import.meta.env.DEV
/** 枚举类文本项（如内容安全的处理策略）：编辑框用中文下拉 */
const enumOptions = computed(() => (props.setting ? SETTING_ENUMS[props.setting.key] : undefined))
const enumVal = ref('')
/** 普通文本项（字符串）：直接填写文字，不用 JSON 写法 */
const isText = computed(() => !enumOptions.value && kind.value === 'json' && typeof (props.setting?.default_value ?? props.setting?.value) === 'string')
const textVal = ref('')
const desc = computed(() => (props.setting ? cleanDescription(props.setting.description) : ''))
watch(
  () => props.visible,
  (v) => {
    const s = props.setting
    if (!v || !s) return
    valueError.value = ''
    if (kind.value === 'bool') boolVal.value = props.preset ?? !s.value
    else if (kind.value === 'int') intText.value = toInputText(s)
    else if (enumOptions.value) enumVal.value = String(s.value ?? '')
    else if (isText.value) textVal.value = String(s.value ?? '')
    else jsonVal.value = JSON.stringify(s.value)
  },
)
function newValue(): unknown {
  if (kind.value === 'bool') return boolVal.value
  if (kind.value === 'int') {
    const r = fromInputText(props.setting!, intText.value)
    if ('error' in r) throw new Error(r.error)
    return r.value
  }
  if (enumOptions.value) return enumVal.value
  if (isText.value) return textVal.value
  try {
    return JSON.parse(jsonVal.value)
  } catch {
    throw new Error('格式不正确，请参照当前值填写')
  }
}
async function doEdit(reason: string) {
  const s = props.setting
  if (!s) return
  let v: unknown
  try {
    v = newValue()
  } catch (e) {
    valueError.value = (e as Error).message
    throw e
  }
  try {
    const r = await putSettings({ changes: [{ key: s.key, value: v }], reason: reason.trim() || DEFAULT_REASON }, { silent: true })
    if (r.pending_changes?.length) Message.success(fourEyesText('已提交，该项需另一名超管复核后生效', '已提交，该项复核通过后生效'))
    else Message.success('已保存并生效')
    if (s.key === SINGLE_ADMIN_KEY && r.applied?.includes(SINGLE_ADMIN_KEY)) session.setSingleAdmin(v === true)
    emit('saved', r.items ?? [])
  } catch (e) {
    toastErr(e)
    throw e
  }
}
const tip = computed(() => {
  const s = props.setting
  if (!s) return ''
  const base = !s.requires_review
    ? '保存后立即生效。'
    : fourEyesText('保存后需另一名超管复核方可生效。', '保存后核对确认即生效。')
  // 单管理员模式下改有未处理修改的项：本次修改取代那一笔（与列表行内提示一致）
  const replace = session.singleAdmin && s.pending_change ? '本次修改将取代未处理的修改。' : ''
  if (s.automation && kind.value === 'bool') return `${base}关闭后相关事项转为人工处理。${replace}`
  return base + replace
})
</script>

<template>
  <ReasonModal
    :visible="visible"
    :title="`修改「${setting?.label ?? ''}」`"
    label="修改原因"
    :required="needReason"
    :placeholder="needReason ? '请填写修改依据' : '选填'"
    :tip="tip"
    :submit="doEdit"
    ok-text="保存"
    @update:visible="(v: boolean) => emit('update:visible', v)"
  >
    <template v-if="setting">
      <p v-if="desc" class="se-desc">{{ desc }}</p>
      <p class="se-sub">当前 {{ showSetting(setting) }} · 默认 {{ showSetting(setting, setting.default_value) }}</p>
      <a-form layout="vertical" :model="{}">
        <a-form-item label="新值" :validate-status="valueError ? 'error' : undefined" :help="valueError || unitHint(setting) || undefined">
          <a-switch v-if="kind === 'bool'" v-model="boolVal" checked-text="开" unchecked-text="关" />
          <a-input v-else-if="kind === 'int'" v-model="intText" style="width: 240px" class="st-num" @input="valueError = ''">
            <template v-if="unit === 'yuan'" #prefix>¥</template>
            <template v-if="UNIT_SUFFIX[unit]" #suffix>{{ UNIT_SUFFIX[unit] }}</template>
          </a-input>
          <a-select v-else-if="enumOptions" v-model="enumVal" :options="enumOptions" style="width: 320px" />
          <a-input v-else-if="isText" v-model="textVal" allow-clear @input="valueError = ''" />
          <template v-else>
            <div class="se-sub">结构化配置，修改前请咨询技术人员。<a-link v-if="setting.default_value !== null && setting.default_value !== undefined" class="se-reset" @click="jsonVal = JSON.stringify(setting.default_value); valueError = ''">恢复默认值</a-link></div>
            <a-textarea v-model="jsonVal" :auto-size="{ minRows: 2, maxRows: 6 }" class="st-num" @input="valueError = ''" />
          </template>
        </a-form-item>
      </a-form>
      <a-collapse v-if="isDev" :bordered="false" class="se-adv">
        <a-collapse-item key="adv" header="高级信息">
          <div class="se-sub">设置键：<span class="st-num">{{ setting.key }}</span></div>
          <div class="se-sub">原始值：<span class="st-num">{{ JSON.stringify(setting.value) }}</span>（默认 <span class="st-num">{{ JSON.stringify(setting.default_value) }}</span>）</div>
        </a-collapse-item>
      </a-collapse>
    </template>
  </ReasonModal>
</template>

<style scoped>
.se-desc { color: var(--st-text-2); margin: 0 0 4px; }
.se-sub { color: var(--st-text-3); font-size: 12px; margin: 0 0 8px; word-break: break-all; }
.se-adv { margin-top: 4px; }
.se-reset { font-size: 12px; margin-left: 6px; }
</style>
