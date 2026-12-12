<script setup lang="ts">
/**
 * 「风控 › 内容安全」顶部：阿里云 AI 安全护栏模式与费用看板。
 * 模式：关闭（默认，只用平台敏感词库）/ 抽检 x% / 全量；未配置护栏时禁用，只能保持关闭。
 * 今日与本月送检次数、估算费用（按 x 元 / 万次，以阿里云账单为准）。切换模式写审计，不需要两人复核。
 * 护栏未配置时只显示一行说明和「去配置」（系统设置 › 渠道 › AI 安全护栏，仅超管可见链接），不再占一整张全 0 的卡片。
 */
import { computed, onMounted, ref } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import { getGuard, putGuard, type GuardMode, type GuardState } from '@/api/admin/content-safety'
import { formatNumber } from '@/utils/format'
import { guardCostHint, guardModeHint, guardModeText, percentError, yuanText } from '@/utils/content-safety'
import { toastErr } from '../admin2/helpers'
import { useAdminSessionStore } from '@/stores/admin-session'

const props = defineProps<{ canEdit: boolean }>()
const session = useAdminSessionStore()
/** 护栏在「系统设置 › 渠道」配置，系统设置仅超管可进 */
const canConfigure = computed(() => session.role === 'super')

const g = ref<GuardState | null>(null)
const loading = ref(false)
const saving = ref(false)
const mode = ref<GuardMode>('off')
const percent = ref<number>(10)

async function load() {
  loading.value = true
  try {
    g.value = await getGuard({ silent: true })
    reset()
  } catch {
    g.value = null
  } finally {
    loading.value = false
  }
}
function reset() {
  if (!g.value) return
  mode.value = g.value.mode
  percent.value = g.value.percent > 0 ? g.value.percent : 10
}

const configured = computed(() => !!g.value?.configured)
const dirty = computed(() => !!g.value && (mode.value !== g.value.mode || (mode.value === 'sample' && percent.value !== g.value.percent)))
const err = computed(() => (mode.value === 'sample' ? percentError(percent.value) : ''))

function save() {
  if (!g.value || err.value) return
  const target = guardModeText(mode.value, percent.value)
  Modal.confirm({
    title: `护栏模式改为「${target}」？`,
    content:
      mode.value === 'off'
        ? '关闭后仅使用平台敏感词库检查，识别能力弱于 AI 安全护栏。修改约 30 秒内生效。'
        : '修改约 30 秒内生效，按送检次数计费。',
    okText: '确认修改',
    onBeforeOk: async () => {
      saving.value = true
      try {
        g.value = await putGuard({ mode: mode.value, ...(mode.value === 'sample' ? { percent: percent.value } : {}) })
        reset()
        Message.success(`护栏模式已改为「${guardModeText(g.value.mode, g.value.percent)}」`)
        return true
      } catch (e) {
        toastErr(e)
        return false
      } finally {
        saving.value = false
      }
    },
  })
}

onMounted(load)
defineExpose({ reload: load })
</script>

<template>
  <div class="st-card gp">
    <a-spin :loading="loading" class="gp__spin">
      <div v-if="!g && !loading" class="gp__muted">
        护栏状态加载失败。<a-link @click="load">重试</a-link>
      </div>
      <div v-else-if="g && !configured" class="gp__line">
        <span>阿里云 AI 安全护栏</span>
        <a-tag size="small" class="st-tag st-tag--gray">未配置</a-tag>
        <span class="gp__muted gp__inline">当前仅使用平台敏感词库检查（免费）；配置后可按抽检或全量送护栏检查。</span>
        <router-link v-if="canConfigure" class="gp__go" :to="{ path: '/admin/settings', query: { tab: 'channels', channel: 'guard' } }">去配置</router-link>
      </div>
      <div v-else-if="g" class="gp__row">
        <div class="gp__mode">
          <div class="gp__title">
            阿里云 AI 安全护栏
            <a-tag v-if="!configured" size="small" class="st-tag st-tag--gray">未配置</a-tag>
            <a-tag v-else size="small" :class="['st-tag', g.mode === 'off' ? 'st-tag--gray' : 'st-tag--blue']">当前：{{ guardModeText(g.mode, g.percent) }}</a-tag>
          </div>
          <div class="gp__ctl">
            <span class="gp__label">护栏模式</span>
            <a-radio-group v-model="mode" type="button" size="small" :disabled="!configured || !props.canEdit">
              <a-radio value="off">关闭</a-radio>
              <a-radio value="sample">抽检</a-radio>
              <a-radio value="always">全量</a-radio>
            </a-radio-group>
            <template v-if="mode === 'sample'">
              <span class="gp__label">抽检比例</span>
              <a-input-number v-model="percent" :min="1" :max="100" :step="5" size="small" style="width: 110px" :disabled="!configured || !props.canEdit">
                <template #suffix>%</template>
              </a-input-number>
            </template>
            <template v-if="props.canEdit && configured">
              <a-button type="primary" size="small" :disabled="!dirty || !!err" :loading="saving" @click="save">保存</a-button>
              <a-button v-if="dirty" size="small" @click="reset">取消</a-button>
            </template>
          </div>
          <div v-if="err" class="gp__err">{{ err }}</div>
          <div class="gp__muted">
            {{ guardModeHint(mode, configured, g.watch_days) }}<template v-if="configured && mode !== 'off'">平台敏感词库始终开启、免费。</template>
          </div>
        </div>
        <div class="gp__stats">
          <div class="gp__stat">
            <div class="gp__k">今日送检次数</div>
            <div class="gp__v st-num">{{ formatNumber(g.today_calls) }}</div>
          </div>
          <div class="gp__stat">
            <div class="gp__k">本月送检次数</div>
            <div class="gp__v st-num">{{ formatNumber(g.month_calls) }}</div>
          </div>
          <div class="gp__stat">
            <div class="gp__k">
              估算费用（今日 / 本月）
              <a-tooltip :content="guardCostHint(g.price_per_10k)"><icon-question-circle class="gp__help" /></a-tooltip>
            </div>
            <div class="gp__v st-num">{{ yuanText(g.est_cost_today) }} / {{ yuanText(g.est_cost_month) }}</div>
          </div>
        </div>
      </div>
    </a-spin>
  </div>
</template>

<style scoped>
.gp { margin-bottom: 12px; }
.gp__spin { display: block; }
.gp__row { display: flex; gap: 16px 32px; flex-wrap: wrap; align-items: flex-start; justify-content: space-between; }
.gp__mode { flex: 1 1 420px; min-width: 0; }
.gp__title { font-weight: 600; font-size: 14px; display: flex; gap: 8px; align-items: center; margin-bottom: 8px; }
.gp__ctl { display: flex; gap: 8px 10px; align-items: center; flex-wrap: wrap; }
.gp__label { font-size: 13px; color: var(--st-text-2); }
.gp__muted { font-size: 12px; color: var(--st-text-3); margin-top: 6px; line-height: 20px; }
.gp__err { font-size: 12px; color: var(--st-danger); margin-top: 4px; }
.gp__stats { display: flex; gap: 24px; flex-wrap: wrap; }
.gp__stat { min-width: 120px; }
.gp__k { font-size: 12px; color: var(--st-text-3); display: flex; align-items: center; gap: 4px; }
.gp__v { font-size: 20px; font-weight: 600; margin-top: 2px; }
.gp__help { color: var(--st-text-3); cursor: help; }
.gp__line { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; font-size: 14px; font-weight: 600; }
.gp__inline { margin-top: 0; font-weight: 400; }
.gp__go { font-size: 13px; font-weight: 400; color: var(--st-primary); }
</style>
