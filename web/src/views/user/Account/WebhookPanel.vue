<script setup lang="ts">
/**
 * 账号 › 通知设置 › Webhook 通知。
 * 买家最多配 3 个回调地址：选订阅事件（Key 额度预警 / 用尽、余额预警、在用挂牌涨价 / 下架），签名密钥只在创建 / 重置时显示一次；
 * 每个地址可「发送测试」、看投递记录、对失败的投递重新投递。请求体只带金额、Key 名与 ID、模型，不含任何密钥。
 * 接口：/api/console/buy/webhooks*（src/api/console/webhooks.ts）。
 */
import { computed, onMounted, reactive, ref } from 'vue'
import { Message, Modal } from '@arco-design/web-vue'
import CopyText from '@/components/CopyText.vue'
import {
  createWebhook, deleteWebhook, listDeliveries, listWebhooks, redeliver, rotateWebhookSecret, testWebhook, updateWebhook,
  type Webhook, type WebhookDelivery, type WebhookEvent, type WebhookList,
} from '@/api/console/webhooks'
import { errMsg } from '@/views/public/Login/helpers'
import { formatTime } from '@/utils/format'
import { DELIVERY_STATUS, checkWebhookURL, eventsSummary, verifySample } from '@/utils/webhook'

const loading = ref(false)
const data = ref<WebhookList | null>(null)
const items = computed(() => data.value?.items ?? [])
const catalog = computed(() => data.value?.events ?? [])
const limit = computed(() => data.value?.limit ?? 3)

async function load() {
  loading.value = true
  try {
    data.value = await listWebhooks({ silent: true })
  } catch (e) {
    Message.error(errMsg(e, 'Webhook 列表加载失败'))
  } finally {
    loading.value = false
  }
}
onMounted(load)

// ---- 新建 / 编辑 ----
const formVisible = ref(false)
const editing = ref<Webhook | null>(null)
const form = reactive({ url: '', all: true, events: [] as WebhookEvent[], remark: '' })
const formErr = ref('')
const saving = ref(false)

function openForm(w: Webhook | null) {
  editing.value = w
  form.url = w?.url ?? ''
  form.all = !w || w.events.length === 0
  form.events = w ? [...w.events] : []
  form.remark = w?.remark ?? ''
  formErr.value = ''
  formVisible.value = true
}

async function saveForm() {
  formErr.value = checkWebhookURL(form.url, data.value?.allow_http)
  if (!formErr.value && !form.all && form.events.length === 0) formErr.value = '请至少选择一个事件，或选「全部事件」'
  if (formErr.value) return
  saving.value = true
  const events = form.all ? [] : form.events
  try {
    if (editing.value) {
      await updateWebhook(editing.value.id, { url: form.url.trim(), events, remark: form.remark.trim() || null }, { silent: true })
      Message.success('已保存')
    } else {
      const c = await createWebhook({ url: form.url.trim(), events, remark: form.remark.trim() || null }, { silent: true })
      showSecret(c.secret)
    }
    formVisible.value = false
    await load()
  } catch (e) {
    formErr.value = errMsg(e, '保存失败，请重试')
  } finally {
    saving.value = false
  }
}

// ---- 密钥（只显示一次） ----
const secret = ref('')
const secretVisible = ref(false)
function showSecret(s: string) {
  secret.value = s
  secretVisible.value = true
}

function rotate(w: Webhook) {
  Modal.confirm({
    title: '重置签名密钥？',
    content: '旧密钥立即失效，之后的投递按新密钥签名。请先准备好在接收端更新密钥。',
    okText: '重置',
    onOk: async () => {
      try {
        const c = await rotateWebhookSecret(w.id, { silent: true })
        showSecret(c.secret)
        await load()
      } catch (e) {
        Message.error(errMsg(e, '重置失败'))
      }
    },
  })
}

async function toggle(w: Webhook, enabled: boolean) {
  try {
    await updateWebhook(w.id, { enabled }, { silent: true })
    w.enabled = enabled
  } catch (e) {
    Message.error(errMsg(e, '操作失败'))
  }
}

function remove(w: Webhook) {
  Modal.confirm({
    title: '删除这个 Webhook？',
    content: `删除后不再向 ${w.url} 投递，投递记录保留。`,
    okText: '删除',
    okButtonProps: { status: 'danger' },
    onOk: async () => {
      try {
        await deleteWebhook(w.id, { silent: true })
        Message.success('已删除')
        await load()
      } catch (e) {
        Message.error(errMsg(e, '删除失败'))
      }
    },
  })
}

const testing = ref('')
async function sendTest(w: Webhook) {
  testing.value = w.id
  try {
    await testWebhook(w.id, { silent: true })
    Message.success('测试事件已排队，几秒内送达；可在投递记录里查看结果')
    setTimeout(() => {
      void load()
      if (logFor.value?.id === w.id) void loadLog()
    }, 3000)
  } catch (e) {
    Message.error(errMsg(e, '发送失败'))
  } finally {
    testing.value = ''
  }
}

// ---- 投递记录 ----
const logFor = ref<Webhook | null>(null)
const logVisible = ref(false)
const log = ref<WebhookDelivery[]>([])
const logTotal = ref(0)
const logPage = ref(1)
const logLoading = ref(false)
const expanded = ref('')

async function loadLog() {
  if (!logFor.value) return
  logLoading.value = true
  try {
    const r = await listDeliveries(logFor.value.id, { page: logPage.value, page_size: 10 }, { silent: true })
    log.value = r.items
    logTotal.value = r.total
  } catch (e) {
    Message.error(errMsg(e, '投递记录加载失败'))
  } finally {
    logLoading.value = false
  }
}
function openLog(w: Webhook) {
  logFor.value = w
  logPage.value = 1
  expanded.value = ''
  logVisible.value = true
  void loadLog()
}
async function retry(d: WebhookDelivery) {
  try {
    await redeliver(d.id, { silent: true })
    Message.success('已重新排队')
    setTimeout(loadLog, 3000)
  } catch (e) {
    Message.error(errMsg(e, '重新投递失败'))
  }
}
const eventLabel = (code: string) => (code === 'webhook.test' ? '测试事件' : catalog.value.find((c) => c.code === code)?.label ?? code)
</script>

<template>
  <div class="st-card wh">
    <div class="wh__head">
      <div class="st-section-title" style="margin-bottom: 0">Webhook 通知</div>
      <a-button type="primary" size="small" :disabled="items.length >= limit" @click="openForm(null)">添加地址</a-button>
    </div>
    <p class="wh__desc">
      在余额预警、Key 额度预警、挂牌变动时向指定 HTTPS 地址推送通知，最多 {{ limit }} 个地址。签名与重试规则见<router-link to="/docs/webhook">开发者文档</router-link>。
    </p>
    <a-alert v-if="data?.allow_http" type="info" style="margin-bottom: 12px">当前是开发 / 测试环境：另放行 http 与本机地址（生产只接受 https 公网地址）。</a-alert>

    <a-spin :loading="loading" style="width: 100%">
      <a-empty v-if="!loading && !items.length" description="还没有配置 Webhook" />
      <div v-for="w in items" :key="w.id" class="wh__item">
        <div class="wh__row">
          <a-switch size="small" :model-value="w.enabled" @change="(v: string | number | boolean) => toggle(w, !!v)" />
          <span class="wh__url st-num">{{ w.url }}</span>
          <a-tag v-if="w.remark" size="small">{{ w.remark }}</a-tag>
        </div>
        <div class="wh__meta">
          <span>事件：{{ eventsSummary(w.events, catalog) }}</span>
          <span>密钥：<span class="st-num">{{ w.secret_masked }}</span></span>
          <span>近 7 天：成功 {{ w.stats.sent }} · 失败 {{ w.stats.failed }}</span>
          <span v-if="w.last_delivery">
            最近：<a-tag size="small" :color="DELIVERY_STATUS[w.last_delivery.status]?.color">{{ DELIVERY_STATUS[w.last_delivery.status]?.label }}</a-tag>
            {{ formatTime(w.last_delivery.created_at, 'MM-DD HH:mm') }}
          </span>
        </div>
        <a-space class="wh__ops" wrap>
          <a-button size="mini" :loading="testing === w.id" @click="sendTest(w)">发送测试</a-button>
          <a-button size="mini" @click="openLog(w)">投递记录</a-button>
          <a-button size="mini" @click="openForm(w)">编辑</a-button>
          <a-button size="mini" @click="rotate(w)">重置密钥</a-button>
          <a-button size="mini" status="danger" @click="remove(w)">删除</a-button>
        </a-space>
      </div>
    </a-spin>

    <a-collapse :bordered="false" class="wh__sample">
      <a-collapse-item key="1" header="接收端验签方法">
        <pre class="wh__code">{{ verifySample(data?.signature_header) }}</pre>
      </a-collapse-item>
    </a-collapse>

    <a-modal v-model:visible="formVisible" :title="editing ? '编辑 Webhook' : '添加 Webhook'" :width="520" :mask-closable="false" unmount-on-close>
      <a-form :model="form" layout="vertical">
        <a-form-item label="地址" required :validate-status="formErr ? 'error' : undefined" :help="formErr">
          <a-input v-model="form.url" placeholder="https://example.com/hooks/speedtoken" allow-clear />
        </a-form-item>
        <a-form-item label="订阅事件">
          <div class="wh__col">
            <a-radio-group v-model="form.all" type="button">
              <a-radio :value="true">全部事件</a-radio>
              <a-radio :value="false">指定</a-radio>
            </a-radio-group>
            <a-checkbox-group v-if="!form.all" v-model="form.events" direction="vertical">
              <a-checkbox v-for="c in catalog" :key="c.code" :value="c.code">{{ c.label }}（{{ c.code }}）</a-checkbox>
            </a-checkbox-group>
          </div>
        </a-form-item>
        <a-form-item label="备注">
          <a-input v-model="form.remark" :max-length="100" placeholder="选填，如「运维告警」" allow-clear />
        </a-form-item>
      </a-form>
      <template #footer>
        <a-button @click="formVisible = false">取消</a-button>
        <a-button type="primary" :loading="saving" @click="saveForm">{{ editing ? '保存' : '添加' }}</a-button>
      </template>
    </a-modal>

    <a-modal v-model:visible="secretVisible" title="签名密钥（只显示这一次）" :footer="false" :mask-closable="false" :width="520">
      <a-alert type="warning" style="margin-bottom: 12px">关闭后无法再次查看，请立即保存到接收端。丢失了可以「重置密钥」。</a-alert>
      <CopyText :text="secret" />
    </a-modal>

    <a-drawer v-model:visible="logVisible" :title="`投递记录 · ${logFor?.url ?? ''}`" :width="720" :footer="false" unmount-on-close>
      <a-table :data="log" :loading="logLoading" row-key="id" size="small"
        :pagination="{ current: logPage, pageSize: 10, total: logTotal, simple: true }"
        @page-change="(p: number) => { logPage = p; loadLog() }">
        <template #columns>
          <a-table-column title="时间" :width="130">
            <template #cell="{ record }">{{ formatTime(record.created_at, 'MM-DD HH:mm:ss') }}</template>
          </a-table-column>
          <a-table-column title="事件">
            <template #cell="{ record }">
              <a class="wh__link" @click="expanded = expanded === record.id ? '' : record.id">{{ eventLabel(record.event) }}</a>
              <pre v-if="expanded === record.id" class="wh__code">{{ JSON.stringify(record.payload, null, 2) }}</pre>
            </template>
          </a-table-column>
          <a-table-column title="结果" :width="200">
            <template #cell="{ record }">
              <a-tag size="small" :color="DELIVERY_STATUS[record.status]?.color">{{ DELIVERY_STATUS[record.status]?.label }}</a-tag>
              <span v-if="record.http_status" class="st-num"> HTTP {{ record.http_status }}</span>
              <span v-if="record.duration_ms != null" class="st-num"> · {{ record.duration_ms }} ms</span>
              <div v-if="record.last_error" class="wh__err">{{ record.last_error }}</div>
            </template>
          </a-table-column>
          <a-table-column title="次数" :width="60">
            <template #cell="{ record }">{{ record.attempts }}</template>
          </a-table-column>
          <a-table-column title="" :width="90">
            <template #cell="{ record }">
              <a-button v-if="record.status === 'failed' || record.status === 'skipped'" size="mini" @click="retry(record)">重新投递</a-button>
            </template>
          </a-table-column>
        </template>
      </a-table>
    </a-drawer>
  </div>
</template>

<style scoped>
.wh { padding: 18px 20px; margin-top: 16px; }
.wh__head { display: flex; align-items: center; justify-content: space-between; margin-bottom: 8px; }
.wh__desc { margin: 0 0 12px; font-size: 12px; color: var(--st-text-3); line-height: 20px; max-width: 860px; }
.wh__item { border: 1px solid var(--st-table-line); border-radius: 4px; padding: 10px 12px; margin-bottom: 10px; }
.wh__row { display: flex; align-items: center; gap: 8px; min-width: 0; }
.wh__url { font-size: 13px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; min-width: 0; }
.wh__meta { display: flex; flex-wrap: wrap; gap: 4px 16px; font-size: 12px; color: var(--st-text-3); margin: 6px 0; }
.wh__ops { margin-top: 2px; }
.wh__col { display: flex; flex-direction: column; gap: 8px; }
.wh__sample { margin-top: 8px; }
.wh__code { background: var(--st-bg-page); padding: 8px 10px; border-radius: 4px; font-size: 12px; white-space: pre-wrap; word-break: break-all; margin: 6px 0 0; }
.wh__link { color: var(--st-primary-active); cursor: pointer; }
.wh__err { font-size: 12px; color: var(--st-danger); }
</style>
