<script setup lang="ts">
/**
 * 上游平台详情 · 成本同步设置（PATCH /console/sell/platforms/{id}，只提交改动的字段）。
 * 充值汇率、加价比例、成本同步（自动跟随 / 仅提醒 / 关闭）与授权、亏损时暂停挂牌（默认关）、余额提醒线、读取余额用的分组。
 * 改了汇率或加价后后端返回 reprice_preview，由父组件弹出批量改价（RepriceModal）。取消授权同时把成本同步置为关闭。
 * 设了自动调价规则的挂牌不自动跟随上游成本、只提醒。
 */
import { computed, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { patchPlatform, type PatchPlatformReq, type PatchPlatformResp, type PlatformDTO, type PlatformGroup, type SyncMode } from '@/api/console/sell-platforms'
import { formatPpm, formatTime } from '@/utils/format'
import { errText } from '../AssetDetail/sell-utils'
import { checkFx, checkMarkup, checkUsd, usdNanoToInput } from '../PlatformImport/import-utils'
import { alertInput, SYNC_MODE_HELP } from './platform-utils'

const props = defineProps<{ platform: PlatformDTO; groups: PlatformGroup[]; disabled?: boolean }>()
const emit = defineEmits<{ saved: [resp: PatchPlatformResp] }>()

const form = reactive({
  recharge_fx: '',
  markup_percent: '',
  sync_consent: false,
  sync_mode: 'off' as SyncMode,
  pause_on_loss: false,
  balance_alert_usd: '',
  balance_key_asset_id: '' as string,
})
function reset() {
  const p = props.platform
  form.recharge_fx = p.recharge_fx
  form.markup_percent = p.markup_percent
  form.sync_consent = !!p.sync_consent_at
  form.sync_mode = p.sync_mode
  form.pause_on_loss = p.pause_on_loss
  form.balance_alert_usd = usdNanoToInput(p.balance_alert_usd_nano)
  form.balance_key_asset_id = p.balance_key_asset_id ?? ''
}
watch(() => props.platform, reset, { immediate: true })

/** 卖家勾选 / 取消授权：取消时成本同步置为关闭；重新勾选时回到默认「自动跟随」 */
function onConsent(v: boolean | (string | number | boolean)[]) {
  if (!v) form.sync_mode = 'off'
  else if (form.sync_mode === 'off') form.sync_mode = 'auto'
}

const errs = computed(() => ({ fx: checkFx(form.recharge_fx), markup: checkMarkup(form.markup_percent), alert: checkUsd(form.balance_alert_usd) }))
const firstErr = computed(() => Object.values(errs.value).find(Boolean) ?? '')

const body = computed<PatchPlatformReq>(() => {
  const p = props.platform
  const b: PatchPlatformReq = {}
  if (form.recharge_fx.trim() !== p.recharge_fx) b.recharge_fx = form.recharge_fx.trim()
  if (form.markup_percent.trim() !== p.markup_percent) b.markup_percent = form.markup_percent.trim()
  if (form.sync_consent !== !!p.sync_consent_at) b.sync_consent = form.sync_consent
  if (form.sync_mode !== p.sync_mode) b.sync_mode = form.sync_mode
  if (form.pause_on_loss !== p.pause_on_loss) b.pause_on_loss = form.pause_on_loss
  if (form.balance_alert_usd.trim() !== usdNanoToInput(p.balance_alert_usd_nano)) b.balance_alert_usd = alertInput(form.balance_alert_usd)
  if (form.balance_key_asset_id && form.balance_key_asset_id !== (p.balance_key_asset_id ?? '')) b.balance_key_asset_id = form.balance_key_asset_id
  return b
})
const dirty = computed(() => Object.keys(body.value).length > 0)

const saving = ref(false)
async function save() {
  if (firstErr.value) return Message.warning(firstErr.value)
  if (!dirty.value) return
  saving.value = true
  try {
    const r = await patchPlatform(props.platform.id, body.value, { silent: true })
    Message.success('设置已保存')
    emit('saved', r)
  } catch (e) {
    Message.error(errText(e))
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <div class="st-card ss">
    <div class="ss__title">成本同步设置</div>
    <a-alert v-if="platform.sync_mode !== 'off' && !platform.sync_enabled" type="warning" class="ss__mb">平台已临时停用全站成本同步，恢复后按这里的设置继续。</a-alert>
    <a-form :model="form" layout="horizontal" :label-col-props="{ span: 6 }" :wrapper-col-props="{ span: 18 }" :disabled="disabled || saving" size="small">
      <a-form-item label="充值汇率" :validate-status="errs.fx ? 'error' : undefined" :help="errs.fx || undefined">
        <a-input v-model="form.recharge_fx" class="ss__num"><template #suffix>元 / 美元</template></a-input>
        <template #extra>在上游充 1 美元余额需支付的人民币金额。</template>
      </a-form-item>
      <a-form-item label="加价比例" :validate-status="errs.markup ? 'error' : undefined" :help="errs.markup || undefined">
        <a-input v-model="form.markup_percent" class="ss__num"><template #suffix>%</template></a-input>
        <template #extra>改了充值汇率或加价比例，保存后会给出批量改价预览（当前服务费率 {{ formatPpm(platform.fee_rate_ppm) }}）。</template>
      </a-form-item>
      <a-form-item label="成本同步授权">
        <a-checkbox v-model="form.sync_consent" @change="onConsent">授权平台用分组 Key 读取上游的倍率、用量与余额</a-checkbox>
        <template #extra>
          <span v-if="platform.sync_consent_at">授权时间 {{ formatTime(platform.sync_consent_at, 'YYYY-MM-DD HH:mm') }}。</span>
          只读取数字，不读取、不保存上游文字与登录凭证；取消授权后成本同步关闭、不再读取余额。
        </template>
      </a-form-item>
      <a-form-item label="成本同步">
        <a-radio-group v-model="form.sync_mode" :disabled="!form.sync_consent">
          <a-radio value="auto">自动跟随</a-radio>
          <a-radio value="notify">仅提醒</a-radio>
          <a-radio value="off">关闭</a-radio>
        </a-radio-group>
        <template #extra>
          {{ SYNC_MODE_HELP[form.sync_mode] }}
          <template v-if="form.sync_mode === 'auto'">可在资产详情「成本与同步」里对单个挂牌关闭「跟随上游成本」；设了自动调价规则的挂牌不自动跟随，只提醒。</template>
          <!-- 检测到上游不提供倍率接口时，「自动跟随 / 仅提醒」读不到新倍率、实际不生效，这里说清 -->
          <div v-if="form.sync_mode !== 'off' && platform.groups_n > 0 && platform.sync_caps && !platform.sync_caps.billing" class="ss__warn">
            上游倍率接口不可用：读不到新倍率，{{ form.sync_mode === 'auto' ? '自动跟随' : '仅提醒' }}暂不生效，成本按导入时公布的倍率计算；上游改倍率后，请在分组「成本与同步」里点「手动设倍率」更新。
          </div>
        </template>
      </a-form-item>
      <a-form-item label="亏损时暂停挂牌">
        <a-switch v-model="form.pause_on_loss" :disabled="!form.sync_consent" />
        <template #extra>默认关闭。开启后，成本来自倍率接口、且加权净收入低于成本的 95% 时暂停挂牌（你这边显示「系统暂停：售价低于上游成本」，买家看到「卖家调价中，暂停服务」）；不暂停全站该模型最后一个在售挂牌，7 天内第 3 次起只提醒。把售价调到建议价以上、净收入回到成本的 102% 以上后自动恢复，也可以改价后手动恢复。</template>
      </a-form-item>
      <a-form-item label="余额提醒线" :validate-status="errs.alert ? 'error' : undefined" :help="errs.alert || undefined">
        <a-input v-model="form.balance_alert_usd" class="ss__num" placeholder="不提醒" allow-clear><template #prefix>$</template></a-input>
        <template #extra>上游余额低于这条线、或预计可用不足 24 小时时发站内信，同一档每天最多一次。</template>
      </a-form-item>
      <a-form-item v-if="groups.length" label="读取余额的分组">
        <a-select v-model="form.balance_key_asset_id" class="ss__sel" placeholder="选择一个分组">
          <a-option v-for="g in groups" :key="g.asset_id" :value="g.asset_id">{{ g.group_name }}</a-option>
        </a-select>
        <template #extra>余额是上游账号级的，每轮只用一个分组的 Key 读取一次。</template>
      </a-form-item>
    </a-form>
    <div class="ss__foot">
      <a-button size="small" :disabled="!dirty || saving" @click="reset">还原</a-button>
      <a-button size="small" type="primary" :loading="saving" :disabled="!dirty || disabled" @click="save">保存设置</a-button>
    </div>
  </div>
</template>

<style scoped>
.ss { padding: 16px 20px; }
.ss__title { font-weight: 600; margin-bottom: 12px; }
.ss__mb { margin-bottom: 12px; }
.ss__num { width: 200px; }
.ss__sel { width: 240px; }
.ss__foot { display: flex; justify-content: flex-end; gap: 8px; }
.ss__warn { margin-top: 4px; color: var(--st-warning); }
</style>
