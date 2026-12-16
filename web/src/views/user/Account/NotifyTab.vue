<script setup lang="ts">
/**
 * 自选模型提醒独立保存。下方业务事件的站内信不可关闭（site_locked）。
 * 短信按后台配置的模板开放，邮件需先绑定邮箱才会发送。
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
import WatchAlerts from '@/views/public/Hall/WatchAlerts.vue'
import { notificationChanges, notificationSnapshot, showSMS, type SavedPreferences } from './notificationPreferences'
import WebhookPanel from './WebhookPanel.vue'

const props = defineProps<{ hasEmail: boolean }>()
const emit = defineEmits<{ goTab: [string] }>()

const loading = ref(true)
const saving = ref(false)
const items = ref<NotifyItem[]>([])
const saved = ref<SavedPreferences>({})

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
const smsOn = computed(() => showSMS(visibleItems.value, saved.value))
const changes = computed(() => notificationChanges(visibleItems.value, saved.value))

async function load() {
  loading.value = true
  try {
    items.value = (await getNotifySettings({ silent: true }))?.items ?? []
    saved.value = notificationSnapshot(items.value)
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
  if (saving.value || !changes.value.length) return
  saving.value = true
  try {
    const r = await putNotifySettings({ items: changes.value }, { silent: true })
    items.value = r?.items ?? items.value
    saved.value = notificationSnapshot(items.value)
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
        <a-space wrap>
          <a-button size="small" :disabled="!items.length || saving" @click="setAll(true)">邮件全开</a-button>
          <a-button size="small" :disabled="!items.length || saving" @click="setAll(false)">邮件全关</a-button>
          <a-button type="primary" :disabled="!changes.length" :loading="saving" @click="save">保存</a-button>
        </a-space>
      </div>
      <div class="nt__watch">
        <span>自选模型恢复供应或降价时，可接收站内信。</span>
        <WatchAlerts label="设置自选提醒" />
      </div>
      <p class="nt__desc">下表中的站内信始终开启。可单独选择需要邮件提醒的事件。</p>
      <p v-if="smsOn" class="nt__desc">短信发送至当前绑定的手机号。余额、额度、对账单三类提醒各自每小时最多一条。</p>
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
              <a-switch v-if="it.email_available !== false" v-model="it.email" size="small" :disabled="saving" :aria-label="it.label + '邮件'" />
              <a-tooltip v-else content="该事件暂不发邮件"><a-switch size="small" :model-value="false" disabled /></a-tooltip>
            </td>
            <td v-if="smsOn" class="c">
              <a-switch v-if="it.sms_available" v-model="it.sms" size="small" :disabled="saving" :aria-label="it.label + '短信'" />
              <a-tooltip v-else-if="saved[it.event]?.sms" content="该通知已暂停，可取消订阅">
                <a-switch v-model="it.sms" size="small" :disabled="saving" :aria-label="it.label + '短信'" />
              </a-tooltip>
              <span v-else aria-label="暂不支持短信">—</span>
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
.nt__head { display: flex; align-items: center; justify-content: space-between; gap: 8px; flex-wrap: wrap; margin-bottom: 8px; }
.nt__watch { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 12px; margin: 12px 0; font-size: 13px; color: var(--st-text-2); }
.nt__desc { margin: 0 0 16px; font-size: 12px; color: var(--st-text-3); }
.nt__link { color: var(--st-primary-active); cursor: pointer; }
.nt__table { width: 100%; max-width: 760px; border-collapse: collapse; font-size: 13px; }
.nt__table th { text-align: left; font-weight: 600; padding: 8px 16px; border-bottom: 1px solid var(--st-table-line); }
.nt__table td { padding: 8px 16px; border-bottom: 1px solid var(--st-table-line); }
.nt__table .c { text-align: center; width: 100px; }
.nt__group td { background: var(--st-bg-page); color: var(--st-text-3); font-size: 12px; padding: 6px 16px; }
@media (max-width: 600px) {
  .nt { padding: 14px 12px; }
  .nt__table :is(th, td) { padding: 10px 4px; }
  .nt__table .c { width: 52px; }
}
</style>
