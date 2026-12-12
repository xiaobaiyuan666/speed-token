<script setup lang="ts">
/**
 * 资产详情 · 成本与同步页签（只在资产属于上游平台时显示）。接口：GET/PUT /console/sell/assets/{id}/cost、
 * POST …/cost/ack-anomaly、…/cost/apply-suggestion、PUT /console/sell/listings/{id}/follow-upstream、GET …/cost-history。
 * - 倍率与来源：生效倍率、分组倍率、峰时倍率、同步值、最近读取；手动设倍率（手动值优先）/ 恢复同步值；
 * - 降幅异常：倍率比上次确认值下降超过 50% 时提示核对，确认前暂停与恢复不按这个值执行；
 * - 挂牌行：成本、建议售价、净利润率、待生效涨价、排队中的改价、「跟随上游成本」开关、按建议价改价（三种情况说明见 platform-utils）；
 * - 成本变动记录分页表。
 */
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import StatusTag from '@/components/StatusTag.vue'
import UnitPrice from '@/components/UnitPrice.vue'
import {
  ackCostAnomaly,
  applySuggestion,
  getAssetCost,
  setAssetCost,
  setCostMarkup,
  setFollowUpstream,
  type AssetCost,
  type CostListing,
  type SyncMode,
} from '@/api/console/sell-platforms'
import { formatTime } from '@/utils/format'
import { errText, up } from './sell-utils'
import { checkMult, marginText, ppmDecimal } from '../PlatformImport/import-utils'
import {
  applyResultText,
  applySummary,
  COST_SOURCE_TEXT,
  listingCase,
  pendingCaseText,
  pricingMode,
  samePrice,
  SYNC_STATE_COLOR,
  SYNC_STATE_TEXT,
  costListingRule,
} from '../PlatformDetail/platform-utils'
import CostHistoryTable from '../PlatformDetail/CostHistoryTable.vue'

/**
 * rules / syncMode：由资产详情传入（与「挂牌与价格」页签同一份），「定价方式」列与该页签用同一判定 platform-utils.pricingMode。
 * 没传 rules、rules 读取失败（空对象）或缺这条挂牌时按挂牌行的 price_rule_enabled 兜底（platform-utils.costListingRule；规则方式未知时按「跟随本站最低价」显示）。
 */
const props = defineProps<{
  assetId: string
  frozen?: boolean
  noticeHours?: number
  rules?: Record<string, { mode: 'market' | 'guide'; enabled: boolean }>
  syncMode?: SyncMode | null
}>()
const emit = defineEmits<{ changed: [] }>()
const modeOf = (l: CostListing) =>
  pricingMode({
    rule: costListingRule(props.rules, l.listing_id, l.price_rule_enabled),
    follow: l.follow,
    syncMode: props.syncMode ?? null,
  })
const hours = computed(() => props.noticeHours ?? 72)

const cost = ref<AssetCost | null>(null)
const loading = ref(true)
const err = ref('')
const historyKey = ref(0)

async function load() {
  err.value = ''
  try {
    cost.value = await getAssetCost(props.assetId, { silent: true })
  } catch (e) {
    err.value = errText(e)
  } finally {
    loading.value = false
  }
}
onMounted(load)
watch(
  () => props.assetId,
  () => {
    loading.value = true
    load()
  },
)
function afterChange(c?: AssetCost) {
  if (c) cost.value = c
  else void load()
  historyKey.value++
  emit('changed')
}

/* ---------------- 本分组加价 ---------------- */
const markupEdit = reactive({ visible: false, value: '', useGroup: false, saving: false })
const pct = (ppm: number) => String(Math.round(ppm / 100) / 100)
function openMarkup() {
  const c = cost.value
  markupEdit.useGroup = c?.group_markup_ppm != null
  markupEdit.value = c ? pct(c.group_markup_ppm ?? c.markup_ppm) : ''
  markupEdit.visible = true
}
async function saveMarkup() {
  const v = markupEdit.value.trim()
  if (markupEdit.useGroup && !/^\d{1,4}(\.\d{1,4})?$/.test(v)) {
    Message.warning('加价比例取 0～1000，最多 4 位小数')
    return
  }
  markupEdit.saving = true
  try {
    const c = await setCostMarkup(props.assetId, markupEdit.useGroup ? v : null, { silent: true })
    markupEdit.visible = false
    Message.success('已保存，之后的自动跟随与建议价按新加价计算；需要立即生效请点「全部按建议价改价」')
    afterChange(c)
  } catch (e) {
    Message.error(errText(e))
  } finally {
    markupEdit.saving = false
  }
}

/* ---------------- 倍率 ---------------- */
const manual = reactive({ visible: false, mult: '', peak: '', saving: false })
function openManual() {
  const m = cost.value?.mult
  manual.mult = m ? ppmDecimal(m.mult_ppm) : ''
  manual.peak = m && m.peak_ppm > 1_000_000 ? ppmDecimal(m.peak_ppm) : ''
  manual.visible = true
}
const manualErr = computed(() => checkMult(manual.mult) || (manual.peak.trim() ? checkMult(manual.peak) : ''))
async function saveManual() {
  if (manualErr.value) {
    Message.warning(manualErr.value)
    return false
  }
  manual.saving = true
  try {
    const c = await setAssetCost(props.assetId, { mult: manual.mult.trim(), ...(manual.peak.trim() ? { peak: manual.peak.trim() } : {}) }, { silent: true })
    Message.success('已按手动倍率重新计算成本')
    afterChange(c)
    return true
  } catch (e) {
    Message.error(errText(e))
    return false
  } finally {
    manual.saving = false
  }
}
function confirmReset() {
  Modal.confirm({
    title: '恢复同步值？',
    content: '恢复后改用倍率接口读到的值；没有读到过时用导入时公布的倍率。',
    okText: '恢复同步值',
    onBeforeOk: async () => {
      try {
        afterChange(await setAssetCost(props.assetId, { reset: true }, { silent: true }))
        Message.success('已恢复同步值')
        return true
      } catch (e) {
        Message.error(errText(e))
        return false
      }
    },
  })
}
async function ackAnomaly() {
  const cid = cost.value?.anomaly_change_id
  if (!cid) return
  try {
    afterChange(await ackCostAnomaly(props.assetId, cid, { silent: true }))
    Message.success('已确认')
  } catch (e) {
    Message.error(errText(e))
  }
}

/* ---------------- 跟随上游成本 ---------------- */
const followSaving = reactive<Record<string, boolean>>({})
async function toggleFollow(l: CostListing, v: boolean) {
  followSaving[l.listing_id] = true
  try {
    const r = await setFollowUpstream(l.listing_id, v, { silent: true })
    l.follow = r.follow_upstream_cost
    Message.success(r.follow_upstream_cost ? '已开启跟随上游成本' : '已关闭跟随上游成本')
  } catch (e) {
    Message.error(errText(e))
  } finally {
    followSaving[l.listing_id] = false
  }
}

/* ---------------- 按建议价改价 ---------------- */
/** 不能按建议价改价的原因；空串 = 可以 */
function applyBlock(l: CostListing): string {
  if (!l.suggest) return '成本未知，没有建议价'
  if (samePrice(l.suggest, l.current)) return '建议价与当前价相同'
  if (l.changes_left <= 0) return '今日改价次数已用完'
  return ''
}
const applying = ref(false)
async function doApply(ids: string[] | undefined, force: boolean) {
  applying.value = true
  try {
    const r = await applySuggestion(props.assetId, { ...(ids ? { listing_ids: ids } : {}), force_resubmit: force }, { silent: true })
    if (r.results.length === 1) Message.info(applyResultText(r.results[0]))
    else Message.info(applySummary(r.results))
    afterChange()
    return true
  } catch (e) {
    Message.error(errText(e))
    return false
  } finally {
    applying.value = false
  }
}
function applyOne(l: CostListing) {
  const c = listingCase(l)
  if (!c) return
  if (c === 'keep') {
    Modal.confirm({
      title: '已有待生效的涨价',
      content: pendingCaseText(c, hours.value),
      okText: '撤销原涨价并重新提交',
      cancelText: '保留原涨价',
      onBeforeOk: () => doApply([l.listing_id], true),
    })
    return
  }
  Modal.confirm({
    title: `按建议价改价 · ${l.model_code}`,
    content: pendingCaseText(c, hours.value),
    okText: '提交改价',
    onBeforeOk: () => doApply([l.listing_id], false),
  })
}
const applicable = computed(() => (cost.value?.listings ?? []).filter((l) => !applyBlock(l)))
function applyAll() {
  const n = applicable.value.length
  if (!n) return Message.info('没有可以按建议价改价的挂牌')
  const keep = applicable.value.filter((l) => listingCase(l) === 'keep').length
  Modal.confirm({
    title: `全部按建议价改价（${n} 个挂牌）`,
    content:
      `${pendingCaseText('normal', hours.value)}` +
      (keep ? `\n\n其中 ${keep} 个挂牌已有待生效的涨价且建议价有高于当前价的项：本次保留原涨价、不重新提交；如需重新提交，请在该挂牌行单独操作。` : ''),
    okText: '提交改价',
    onBeforeOk: () => doApply(undefined, false),
  })
}

const m = computed(() => cost.value?.mult ?? null)
</script>

<template>
  <a-spin :loading="loading" class="ucp">
    <a-alert v-if="err" type="error">{{ err }} <a-link @click="load">重试</a-link></a-alert>
    <template v-else-if="cost && m">
      <a-alert v-if="cost.anomaly_change_id" type="warning" class="ucp__mb">
        上游倍率比上次确认值下降超过 50%（降幅异常），请到上游核对。建议价照常给出；确认前，亏损暂停与恢复不按这个值执行，自动跟随也不会按它改价。
        <template #action><a-button size="mini" type="primary" :disabled="frozen" @click="ackAnomaly">确认</a-button></template>
      </a-alert>

      <a-descriptions :column="{ xs: 1, md: 3 }" size="medium" :label-style="{ width: '110px', color: 'var(--st-text-3)' }" class="ucp__mb">
        <a-descriptions-item label="上游倍率（生效倍率）">
          <span class="st-num ucp__big">{{ ppmDecimal(m.effective_ppm) }}</span>
          <a-tag v-if="m.manual" size="small" class="ucp__ml">手动</a-tag>
        </a-descriptions-item>
        <a-descriptions-item label="分组倍率"><span class="st-num">{{ ppmDecimal(m.mult_ppm) }}</span></a-descriptions-item>
        <a-descriptions-item label="峰时倍率"><span class="st-num">{{ m.peak_ppm > 1_000_000 ? ppmDecimal(m.peak_ppm) : '无' }}</span></a-descriptions-item>
        <a-descriptions-item label="加价比例">
          <span class="st-num">{{ pct(cost.markup_ppm) }}%</span>
          <span class="ucp__muted ucp__ml">{{ cost.group_markup_ppm == null ? '（平台统一）' : '（本分组单独设置）' }}</span>
        </a-descriptions-item>
        <a-descriptions-item label="倍率来源">{{ COST_SOURCE_TEXT[m.source] ?? m.source }}</a-descriptions-item>
        <a-descriptions-item label="同步值"><span class="st-num">{{ m.synced_mult_ppm === null ? '—' : ppmDecimal(m.synced_mult_ppm) }}</span></a-descriptions-item>
        <a-descriptions-item label="最近读取">
          <a-tag size="small" :color="SYNC_STATE_COLOR[m.sync_state] ?? 'gray'">{{ SYNC_STATE_TEXT[m.sync_state] ?? m.sync_state }}</a-tag>
          <span class="ucp__muted ucp__ml">{{ m.checked_at ? formatTime(m.checked_at, 'MM-DD HH:mm') : '—' }}</span>
        </a-descriptions-item>
      </a-descriptions>
      <div class="ucp__bar">
        <span>
          <a-button size="small" :disabled="frozen" @click="openManual">手动设倍率</a-button>
          <a-button size="small" class="ucp__ml" :disabled="frozen" @click="openMarkup">设置本分组加价</a-button>
          <a-button v-if="m.manual" size="small" class="ucp__ml" :disabled="frozen" @click="confirmReset">恢复同步值</a-button>
          <span class="ucp__muted ucp__ml">手动设置的倍率优先于同步值，直到恢复同步值；手动倍率不触发自动跟随与亏损暂停。</span>
        </span>
        <a-button size="small" type="primary" :loading="applying" :disabled="frozen || !applicable.length" @click="applyAll">全部按建议价改价</a-button>
      </div>

      <a-table row-key="listing_id" :data="cost.listings" :pagination="false" size="small" :scroll="{ x: 1500 }">
        <template #columns>
          <a-table-column title="模型" :width="190" fixed="left">
            <template #cell="{ record: l }">
              <div>{{ l.model_code }}</div>
              <div class="ucp__muted st-num">{{ l.short_code ?? '' }}</div>
            </template>
          </a-table-column>
          <a-table-column title="状态" :width="150"><template #cell="{ record: l }"><StatusTag kind="listing" :value="up(l.status)" /></template></a-table-column>
          <a-table-column title="当前价（输入 / 输出）" :width="160">
            <template #cell="{ record: l }">
              <template v-if="l.current"><UnitPrice :value="l.current.price_in_micros_per_m" bare /> / <UnitPrice :value="l.current.price_out_micros_per_m" bare /></template>
              <span v-else>—</span>
            </template>
          </a-table-column>
          <a-table-column title="成本（输入 / 输出）" :width="160">
            <template #cell="{ record: l }">
              <template v-if="l.cost && l.cost.in !== null && l.cost.out !== null"><UnitPrice :value="l.cost.in" bare /> / <UnitPrice :value="l.cost.out" bare /></template>
              <span v-else class="ucp__muted">未知</span>
            </template>
          </a-table-column>
          <a-table-column title="建议售价（输入 / 输出）" :width="180">
            <template #cell="{ record: l }">
              <template v-if="l.suggest"><UnitPrice :value="l.suggest.price_in_micros_per_m" bare /> / <UnitPrice :value="l.suggest.price_out_micros_per_m" bare /></template>
              <span v-else class="ucp__muted">—</span>
              <div v-if="l.capped.length" class="ucp__warn">成本超过限价，按限价给出</div>
              <div v-else-if="l.below_floor" class="ucp__muted">低于限价下限</div>
            </template>
          </a-table-column>
          <a-table-column title="净利润率" :width="120" align="right">
            <template #cell="{ record: l }">
              <span class="st-num" :class="{ 'ucp__danger': l.loss?.alert }">{{ marginText(l.margin_ppm) }}</span>
              <div v-if="l.loss?.in_loss || l.loss?.out_loss" class="ucp__danger">{{ l.loss.in_loss && l.loss.out_loss ? '输入、输出' : l.loss.in_loss ? '输入' : '输出' }}净收入低于成本</div>
            </template>
          </a-table-column>
          <a-table-column title="待生效 / 排队中" :width="190">
            <template #cell="{ record: l }">
              <div v-if="l.pending_increase">
                涨价 <UnitPrice :value="l.pending_increase.prices.price_in_micros_per_m" bare /> / <UnitPrice :value="l.pending_increase.prices.price_out_micros_per_m" bare />
                <span class="ucp__muted">{{ formatTime(l.pending_increase.effective_from, 'MM-DD HH:mm') }} 生效</span>
              </div>
              <a-tooltip v-if="l.follow_pending" content="今日改价次数已用完，额度恢复后按最新目标价提交">
                <div class="ucp__muted">排队中：<UnitPrice :value="l.follow_pending.prices.price_in_micros_per_m" bare /> / <UnitPrice :value="l.follow_pending.prices.price_out_micros_per_m" bare /></div>
              </a-tooltip>
              <span v-if="!l.pending_increase && !l.follow_pending" class="ucp__muted">—</span>
            </template>
          </a-table-column>
          <!-- 列名改「定价方式」，先写当前由谁维护价格；开关仍可在这里直接切「跟随上游成本」，完整设置在「挂牌与价格 › 定价方式」 -->
          <a-table-column title="定价方式" :width="180">
            <template #cell="{ record: l }">
              <div class="ucp__mode">{{ modeOf(l).label }}</div>
              <span class="ucp__muted">跟随上游成本</span>
              <a-switch size="small" class="ucp__ml" :model-value="l.follow" :loading="followSaving[l.listing_id]" :disabled="frozen" @change="(v: string | number | boolean) => toggleFollow(l, !!v)" />
              <div v-if="modeOf(l).note" class="ucp__muted">{{ modeOf(l).note }}</div>
            </template>
          </a-table-column>
          <a-table-column title="操作" :width="150" fixed="right">
            <template #cell="{ record: l }">
              <a-tooltip :content="applyBlock(l) || (listingCase(l) ? pendingCaseText(listingCase(l)!, hours) : '')">
                <a-link :disabled="frozen || !!applyBlock(l)" @click="applyOne(l)">按建议价改价</a-link>
              </a-tooltip>
              <div class="ucp__muted">今日剩余 {{ l.changes_left }} 次（与手动、系统自动改价共用）</div>
            </template>
          </a-table-column>
        </template>
        <template #empty><span class="ucp__muted">该分组还没有挂牌</span></template>
      </a-table>

      <div class="ucp__section">成本变动记录</div>
      <CostHistoryTable :asset-id="assetId" :refresh-key="historyKey" />
    </template>

    <a-modal v-model:visible="manual.visible" title="手动设倍率" ok-text="保存" :ok-loading="manual.saving" :on-before-ok="saveManual" unmount-on-close>
      <a-form :model="manual" layout="horizontal" :label-col-props="{ span: 6 }" :wrapper-col-props="{ span: 18 }">
        <a-form-item label="分组倍率" required :validate-status="manual.mult && checkMult(manual.mult) ? 'error' : undefined" :help="(manual.mult && checkMult(manual.mult)) || undefined">
          <a-input v-model="manual.mult" placeholder="例如 1.2" />
        </a-form-item>
        <a-form-item label="峰时倍率">
          <a-input v-model="manual.peak" placeholder="没有峰时倍率留空" />
          <template #extra>生效倍率 = 分组倍率 × 峰时倍率（峰时倍率小于 1 按 1 计）。</template>
        </a-form-item>
      </a-form>
      <p class="ucp__muted">手动值优先于倍率接口读到的值，直到点「恢复同步值」。保存后按新倍率重新计算成本与建议价，不会自动改价。</p>
    </a-modal>
  </a-spin>
  <a-modal :visible="markupEdit.visible" title="设置本分组加价" :ok-loading="markupEdit.saving" ok-text="保存" unmount-on-close
    @ok="saveMarkup" @cancel="markupEdit.visible = false">
    <a-radio-group v-model="markupEdit.useGroup" direction="vertical">
      <a-radio :value="false">使用平台统一加价</a-radio>
      <a-radio :value="true">本分组单独设置</a-radio>
    </a-radio-group>
    <a-input v-if="markupEdit.useGroup" v-model="markupEdit.value" class="ucp__mt" placeholder="如 30">
      <template #suffix>%</template>
    </a-input>
    <p class="ucp__muted ucp__mt">适合每次调用有固定额外成本的分组（如上游注入隐藏提示词）。建议价 = 成本 ×（1 + 加价比例）÷（1 − 服务费率），自动跟随也按它计算。</p>
  </a-modal>
</template>

<style scoped>
.ucp { display: block; width: 100%; }
.ucp__mb { margin-bottom: 12px; }
.ucp__big { font-size: 18px; font-weight: 600; }
.ucp__ml { margin-left: 8px; }
.ucp__bar { display: flex; justify-content: space-between; align-items: center; gap: 8px; flex-wrap: wrap; margin-bottom: 10px; }
.ucp__muted { color: var(--st-text-3); font-size: 12px; }
.ucp__warn { color: var(--st-warning); font-size: 12px; }
.ucp__danger { color: var(--st-danger); font-size: 12px; }
.ucp__section { font-weight: 600; margin: 20px 0 8px; }
.ucp__mt { margin-top: 12px; }
.ucp__mode { font-size: 13px; margin-bottom: 2px; }
</style>
