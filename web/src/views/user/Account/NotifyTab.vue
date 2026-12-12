<script setup lang="ts">
/**
 * 「通知设置」：每个事件的站内信、邮件、短信开关（附 A「站内信必发，邮件可选」）。
 * 站内信不可关闭（site_locked）；短信渠道暂无（sms_available=false）；邮件需先绑定邮箱才会发送。
 * 只有 email_available 的事件发邮件（余额预警、Key 额度、在用挂牌涨价或下架、对账单待确认），其余邮件开关置灰。
 * 接口：GET/PUT /api/console/account/notify-settings（PUT 只改请求里出现的事件）。
 * 下方另有「Webhook 通知」（WebhookPanel，买家自己的回调地址）。
 */
import { computed, onMounted, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import { getNotifySettings, putNotifySettings, type NotifyItem } from '@/api/console/account'
import { MESSAGE_SIDE_LABEL, messageSide, type MessageSide } from '@/api/console/messages'
import { useSessionStore } from '@/stores/session'
import { errMsg } from '@/views/public/Login/helpers'
import WebhookPanel from './WebhookPanel.vue'

const props = defineProps<{ hasEmail: boolean }>()
const emit = defineEmits<{ goTab: [string] }>()

const loading = ref(true)
const saving = ref(false)
const items = ref<NotifyItem[]>([])
const saved = ref<Record<string, boolean>>({})

// 按工作台口径分组：买入 / 卖出 / 系统，资金类按单据归入买入或卖出，与消息中心筛选一致。
// 没开通卖出（也没被冻结）时不列卖出类事件，买家端不出现卖出内容；开通后这里自动出现。
const session = useSessionStore()
const ORDER: MessageSide[] = ['buy', 'sell', 'system']
const groups = computed(() =>
  ORDER.filter((s) => s !== 'sell' || session.sellAccess)
    .map((s) => ({
      side: s,
      label: MESSAGE_SIDE_LABEL[s],
      items: items.value.filter((i) => messageSide({ category: i.category, kind: i.event }) === s),
    }))
    .filter((g) => g.items.length),
)
const visibleItems = computed(() => groups.value.flatMap((g) => g.items))
/** 短信渠道开通前不显示「短信」列 */
const smsOn = computed(() => items.value.some((i) => i.sms_available === true))
const dirty = computed(() => items.value.some((i) => saved.value[i.event] !== i.email))

function snapshot() {
  saved.value = Object.fromEntries(items.value.map((i) => [i.event, i.email]))
}

async function load() {
  loading.value = true
  try {
    items.value = (await getNotifySettings({ silent: true }))?.items ?? []
    snapshot()
  } catch (e) {
    Message.error(errMsg(e, '通知设置加载失败'))
  } finally {
    loading.value = false
  }
}
onMounted(load)

function setAll(v: boolean) {
  // 只改页面上列出的事件（未开通卖出时卖出类不列，也不改）
  visibleItems.value.forEach((i) => (i.email = v && i.email_available !== false))
}

async function save() {
  saving.value = true
  try {
    const changed = items.value.filter((i) => saved.value[i.event] !== i.email).map((i) => ({ event: i.event, email: i.email }))
    const r = await putNotifySettings({ items: changed }, { silent: true })
    items.value = r?.items ?? items.value
    snapshot()
    Message.success('通知设置已保存')
  } catch (e) {
    Message.error(errMsg(e, '保存失败，请稍后再试'))
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <a-spin :loading="loading" style="width: 100%">
    <div class="st-card nt">
      <div class="nt__head">
        <div class="st-section-title" style="margin-bottom: 0">通知设置</div>
        <a-space>
          <a-button size="small" :disabled="!items.length" @click="setAll(true)">邮件全开</a-button>
          <a-button size="small" :disabled="!items.length" @click="setAll(false)">邮件全关</a-button>
          <a-button type="primary" :disabled="!dirty" :loading="saving" @click="save">保存</a-button>
        </a-space>
      </div>
      <p class="nt__desc">站内信必发，不可关闭；余额预警、Key 额度、在用挂牌涨价或下架、对账单待确认可另发邮件。</p>
      <a-alert v-if="!props.hasEmail" type="warning" style="margin-bottom: 16px">
        还没有绑定邮箱，邮件通知不会发送。<a class="nt__link" @click="emit('goTab', 'profile')">去绑定</a>
      </a-alert>

      <a-empty v-if="!loading && !items.length" description="暂无可设置的通知事件" />
      <table v-else class="nt__table">
        <thead>
          <tr>
            <th>事件</th>
            <th class="c">站内信</th>
            <th class="c">邮件</th>
            <th v-if="smsOn" class="c">短信</th>
          </tr>
        </thead>
        <tbody v-for="g in groups" :key="g.side">
          <tr class="nt__group">
            <td :colspan="smsOn ? 4 : 3">{{ g.label }}</td>
          </tr>
          <tr v-for="it in g.items" :key="it.event">
            <td>{{ it.label }}</td>
            <td class="c">
              <a-tooltip content="站内信必发，不能关闭"><a-switch size="small" :model-value="true" disabled /></a-tooltip>
            </td>
            <td class="c">
              <a-switch v-if="it.email_available !== false" v-model="it.email" size="small" />
              <a-tooltip v-else content="该事件暂不发邮件"><a-switch size="small" :model-value="false" disabled /></a-tooltip>
            </td>
            <td v-if="smsOn" class="c">
              <a-switch size="small" :model-value="false" disabled />
            </td>
          </tr>
        </tbody>
      </table>
    </div>
  </a-spin>
  <WebhookPanel />
</template>

<style scoped>
.nt { padding: 18px 20px; }
.nt__head { display: flex; align-items: center; justify-content: space-between; margin-bottom: 8px; }
.nt__desc { margin: 0 0 16px; font-size: 12px; color: var(--st-text-3); }
.nt__link { color: var(--st-primary-active); cursor: pointer; }
.nt__table { width: 100%; max-width: 760px; border-collapse: collapse; font-size: 13px; }
.nt__table th { text-align: left; font-weight: 600; padding: 8px 16px; border-bottom: 1px solid var(--st-table-line); }
.nt__table td { padding: 8px 16px; border-bottom: 1px solid var(--st-table-line); }
.nt__table .c { text-align: center; width: 100px; }
.nt__group td { background: var(--st-bg-page); color: var(--st-text-3); font-size: 12px; padding: 6px 16px; }
</style>
