<script setup lang="ts">
/**
 * 「渠道」面板（「渠道与告警在后台配置」；GET/PUT A/channels，仅超管）。
 * 短信、在线支付（微信支付、支付宝）、告警与员工通知机器人、阿里云 AI 安全护栏、邮件推送。保存后本进程立即生效，后台任务最长 30 秒后生效。
 *
 * 上面是各渠道的概览卡片（状态、要点、最近修改），点「配置」在右侧抽屉里编辑；
 * 选填项收进抽屉里的「更多设置」。阿里云 AccessKey 在本页底部「访问凭证」区块统一管理（由原「访问凭证」页签并入），渠道里从下拉框选；
 * 地址栏 ?section=credentials 时打开后滚动到该区块（旧地址 ?tab=credentials 转到这里）。
 * 密钥默认不显示：「查看」要当场两步验证；填了新值才替换，勾「清除」才删除，保存后输入框立即清空。
 * 打开渠道时服务器先按保存后的配置试加载（私钥、证书、格式），配错了保存不上并说明原因。保存后可点「测试」验证。
 * 站点信息（备案与公示）在「基本信息」里填，这里不列出。地址栏 ?channel=sms|… 时直接打开该渠道的抽屉（上线准备「去填写」直达）。
 */
import { computed, nextTick, onMounted, reactive, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import EmptyState from '@/components/EmptyState.vue'
import {
  getChannels, getCredentials, putChannel, revealChannelSecret, revealCredential, testChannel,
  type Channel, type ChannelField, type ChannelTestReq, type Credential,
} from '@/api/admin/channels'
import { formatTime } from '@/utils/format'
import { buildSave, channelSource, channelStatus, fieldActive, initialForm, missingRequired, optionText, type ChannelForm } from '@/utils/channels'
import { toastErr } from '../admin2/helpers'
import RevealSecretModal, { type RevealTarget } from './RevealSecretModal.vue'
import CredentialsCard from './CredentialsCard.vue'

const props = defineProps<{ focus?: string; section?: string }>()
const all = ref<Channel[]>([])
const creds = ref<Credential[]>([])
/** 站点信息在「基本信息」里填 */
const items = computed(() => all.value.filter((c) => c.code !== 'site'))
const forms = reactive<Record<string, ChannelForm>>({})
const loading = ref(false)
const error = ref(false)
const saving = ref(false)
const testing = ref(false)
const testInput = reactive<Record<string, ChannelTestReq>>({})
const editing = ref<string>('')
const current = computed(() => all.value.find((c) => c.code === editing.value) ?? null)
const reveal = ref<RevealTarget | null>(null)

function reset(ch: Channel) {
  forms[ch.code] = initialForm(ch)
  testInput[ch.code] = testInput[ch.code] ?? { target: 'alert' }
}

async function load() {
  loading.value = true
  error.value = false
  try {
    const [r, c] = await Promise.all([getChannels(), getCredentials()])
    all.value = r.items ?? []
    creds.value = c.items ?? []
    all.value.forEach(reset)
    if (props.focus && all.value.some((c) => c.code === props.focus)) editing.value = props.focus
  } catch {
    error.value = true
  } finally {
    loading.value = false
  }
  if (props.section === 'credentials') void scrollToCredentials()
}

/* ---- 访问凭证（页底区块） ---- */
const credBlock = ref<HTMLElement | null>(null)
async function scrollToCredentials() {
  editing.value = ''
  await nextTick()
  credBlock.value?.scrollIntoView({ behavior: 'smooth', block: 'start' })
}
watch(
  () => props.section,
  (s) => {
    if (s === 'credentials' && !loading.value) void scrollToCredentials()
  },
)
function openCredReveal(c: Credential) {
  reveal.value = {
    title: `查看访问凭证「${c.name}」`,
    fetch: async (otp) => {
      const r = await revealCredential(c.id, { otp }, { silent: true })
      return { value: r.access_key_secret, keyId: r.access_key_id }
    },
  }
}

function openEditor(ch: Channel) {
  reset(ch)
  editing.value = ch.code
}
function closeEditor() {
  if (current.value) reset(current.value)
  editing.value = ''
}

async function save() {
  const ch = current.value
  if (!ch) return
  const f = forms[ch.code]
  const miss = missingRequired(ch, f)
  if (miss.length) {
    Message.warning(`启用前要填：${miss.join('、')}`)
    return
  }
  saving.value = true
  try {
    const updated = await putChannel(ch.code, buildSave(ch, f), { silent: true })
    const i = all.value.findIndex((x) => x.code === ch.code)
    if (i >= 0) all.value[i] = updated
    reset(updated)
    creds.value = (await getCredentials().catch(() => ({ items: creds.value }))).items ?? creds.value
    Message.success(updated.error ? `已保存，但暂不可用：${updated.error}` : '已保存，立即生效')
  } catch (e) {
    toastErr(e)
  } finally {
    saving.value = false
  }
}

async function runTest() {
  const ch = current.value
  if (!ch) return
  testing.value = true
  try {
    const r = await testChannel(ch.code, testInput[ch.code] ?? {}, { silent: true })
    Message.success(r.message)
  } catch (e) {
    toastErr(e)
  } finally {
    testing.value = false
  }
}

function openReveal(ch: Channel, f: ChannelField) {
  reveal.value = {
    title: `查看${ch.title} · ${f.label}`,
    fetch: async (otp) => ({ value: (await revealChannelSecret(ch.code, { field: f.name, otp }, { silent: true })).value }),
  }
}

const toneClass = (tone: string) => `st-tag st-tag--${tone === 'red' ? 'red' : tone === 'green' ? 'green' : tone === 'blue' ? 'blue' : 'gray'}`
const credOptions = (f: ChannelField) => [
  { value: '', label: '在本渠道单独填写' },
  ...creds.value.filter((c) => c.provider === f.credential).map((c) => ({ value: c.id, label: `${c.name}（${c.access_key_id}）` })),
]
/** 主要字段：必填、发送方式、凭证选择、种类选择；其余选填项收进「更多设置」 */
const isPrimary = (f: ChannelField) => !!(f.required || f.credential || f.options)
const visible = (ch: Channel) => ch.fields.filter((f) => fieldActive(f, forms[ch.code]?.values ?? {}))
const primaryFields = (ch: Channel) => visible(ch).filter(isPrimary)
const moreFields = (ch: Channel) => visible(ch).filter((f) => !isPrimary(f))

/** 概览卡片上的要点（不含任何密钥） */
function highlights(ch: Channel): string[] {
  const v = ch.values
  const out: string[] = []
  if (ch.credential_field) {
    const id = v[ch.credential_field]
    if (ch.code === 'email' && v.mode === 'smtp') out.push('发送方式：SMTP')
    else if (id) out.push(`AccessKey：${creds.value.find((c) => c.id === id)?.name ?? '所选凭证已删除'}`)
    else if (v.access_key_id) out.push('AccessKey：在本渠道单独填写')
  }
  if (ch.code === 'sms' && v.sign_name) out.push(`签名：${v.sign_name}`)
  if (ch.code === 'email' && v.account_name) out.push(`发信地址：${v.account_name}`)
  if (ch.code === 'guard' && v.region) out.push(`地域：${v.region}`)
  if (ch.code === 'wechat_pay' && v.mch_id) out.push(`商户号：${v.mch_id}`)
  if (ch.code === 'alipay' && v.app_id) out.push(`APPID：${v.app_id}`)
  if (ch.code === 'robots' && v.alert_kind) out.push(`值班群：${optionText('alert_kind', v.alert_kind)}`)
  return out
}
const shortHint = (ch: Channel) => ch.hint.split('。')[0] + '。'

onMounted(load)
</script>

<template>
  <div>
    <div class="ch-tip">
      <span>配置保存后立即生效。密钥加密存储，需要时点「查看」并输入两步验证码。阿里云 AccessKey 在本页底部</span>
      <a-link @click="scrollToCredentials">访问凭证</a-link>
      <span>中统一管理。</span>
    </div>
    <div v-if="loading && !items.length" class="ch-loading"><a-spin /></div>
    <EmptyState v-else-if="error" title="加载失败"><a-button @click="load">重试</a-button></EmptyState>

    <div v-else class="ch-grid">
      <div v-for="ch in items" :key="ch.code" class="st-card ch-tile" :class="{ 'is-on': ch.enabled && ch.source === 'db' }">
        <div class="ch-tile__head">
          <span class="ch-tile__title">{{ ch.title }}</span>
          <a-tag size="small" :class="toneClass(channelStatus(ch).tone)">{{ channelStatus(ch).text }}</a-tag>
        </div>
        <p class="ch-tile__hint">{{ shortHint(ch) }}</p>
        <ul v-if="highlights(ch).length" class="ch-tile__facts">
          <li v-for="h in highlights(ch)" :key="h">{{ h }}</li>
        </ul>
        <div v-if="ch.enabled && ch.error" class="ch-tile__err">暂不可用：{{ ch.error }}</div>
        <div class="ch-tile__source">
          <span class="ch-sub">当前生效来源：</span><span class="ch-tile__source-val">{{ channelSource(ch).label }}</span>
          <p v-if="channelSource(ch).note" class="ch-sub ch-tile__source-note">{{ channelSource(ch).note }}</p>
        </div>
        <div class="ch-tile__foot">
          <span class="ch-sub">{{ ch.updated_at ? '最近修改 ' + formatTime(ch.updated_at) : '尚未配置' }}</span>
          <a-button size="small" type="primary" @click="openEditor(ch)">配置</a-button>
        </div>
      </div>
    </div>

    <div v-if="!error && !(loading && !items.length)" ref="credBlock" class="ch-creds">
      <CredentialsCard :items="creds" :channels="all" @changed="(v) => (creds = v)" @reveal="openCredReveal" />
    </div>

    <a-drawer :mask-closable="false" :visible="!!current" width="min(560px, 100vw)" :title="current?.title ?? ''" :footer="false" unmount-on-close @cancel="closeEditor">
      <template v-if="current && forms[current.code]">
        <p class="ch-hint">{{ current.hint }}</p>
        <a-alert v-if="current.enabled && current.error" type="error" class="ch-err">暂不可用：{{ current.error }}</a-alert>
        <p class="ch-sub ch-drawer-source">当前生效来源：{{ channelSource(current).label }}<template v-if="channelSource(current).note">。{{ channelSource(current).note }}</template></p>
        <a-form :model="forms[current.code]" layout="vertical">
          <a-form-item v-if="current.has_enabled" label="启用">
            <a-switch v-model="forms[current.code].enabled" />
            <span class="ch-sub ch-gap">{{ forms[current.code].enabled ? '已启用' : '未启用' }}</span>
          </a-form-item>
          <template v-for="group in [{ key: 'primary', fields: primaryFields(current) }, { key: 'more', fields: moreFields(current) }]" :key="group.key">
            <a-collapse v-if="group.key === 'more' && group.fields.length" :bordered="false" class="ch-more">
              <a-collapse-item key="more" :header="`更多设置（${group.fields.length} 项选填）`">
                <a-form-item v-for="f in group.fields" :key="f.name" :label="f.label">
                  <template v-if="!f.secret">
                    <a-select v-if="f.options" v-model="forms[current.code].values[f.name]" :options="f.options.map((o) => ({ value: o, label: optionText(f.name, o) }))" />
                    <a-input v-else v-model="forms[current.code].values[f.name]" allow-clear />
                  </template>
                  <div v-else class="ch-secret-box">
                    <div class="ch-secret">
                      <a-tag v-if="current.secrets[f.name]?.set" size="small" class="st-tag st-tag--green">已设置</a-tag>
                      <a-tag v-else size="small" class="st-tag st-tag--gray">未设置</a-tag>
                      <a-link v-if="current.secrets[f.name]?.set" @click="openReveal(current, f)">查看</a-link>
                      <a-checkbox v-if="current.secrets[f.name]?.set" v-model="forms[current.code].clear[f.name]" :disabled="!!forms[current.code].secrets[f.name]">清除</a-checkbox>
                    </div>
                    <a-textarea v-if="f.pem" v-model="forms[current.code].secrets[f.name]" :auto-size="{ minRows: 2, maxRows: 6 }"
                      :placeholder="current.secrets[f.name]?.set ? '填写新内容即替换；留空保持不变' : '粘贴完整内容（含 BEGIN / END 行）'" />
                    <a-input-password v-else v-model="forms[current.code].secrets[f.name]" :invisible-button="false" autocomplete="new-password"
                      :placeholder="current.secrets[f.name]?.set ? '填写新值即替换；留空保持不变' : '填写'" />
                  </div>
                  <template v-if="f.hint" #extra>{{ f.hint }}</template>
                </a-form-item>
              </a-collapse-item>
            </a-collapse>
            <template v-else-if="group.key === 'primary'">
              <a-form-item v-for="f in group.fields" :key="f.name" :label="f.label" :required="f.required && current.has_enabled && forms[current.code].enabled">
                <template v-if="!f.secret">
                  <a-select v-if="f.credential" v-model="forms[current.code].values[f.name]" :options="credOptions(f)" />
                  <a-select v-else-if="f.options" v-model="forms[current.code].values[f.name]" :options="f.options.map((o) => ({ value: o, label: optionText(f.name, o) }))" />
                  <a-input v-else v-model="forms[current.code].values[f.name]" allow-clear />
                </template>
                <div v-else class="ch-secret-box">
                  <div class="ch-secret">
                    <a-tag v-if="current.secrets[f.name]?.set" size="small" class="st-tag st-tag--green">
                      已设置{{ current.secrets[f.name]?.updated_at ? ' · ' + formatTime(current.secrets[f.name]!.updated_at!) : '' }}
                    </a-tag>
                    <a-tag v-else size="small" class="st-tag st-tag--gray">未设置</a-tag>
                    <a-link v-if="current.secrets[f.name]?.set" @click="openReveal(current, f)">查看</a-link>
                    <a-checkbox v-if="current.secrets[f.name]?.set" v-model="forms[current.code].clear[f.name]" :disabled="!!forms[current.code].secrets[f.name]">清除</a-checkbox>
                  </div>
                  <a-textarea v-if="f.pem" v-model="forms[current.code].secrets[f.name]" :auto-size="{ minRows: 2, maxRows: 6 }"
                    :placeholder="current.secrets[f.name]?.set ? '填写新内容即替换；留空保持不变' : '粘贴完整内容（含 BEGIN / END 行）'" />
                  <a-input-password v-else v-model="forms[current.code].secrets[f.name]" :invisible-button="false" autocomplete="new-password"
                    :placeholder="current.secrets[f.name]?.set ? '填写新值即替换；留空保持不变' : '填写'" />
                </div>
                <template v-if="f.hint" #extra>
                  {{ f.hint }}
                  <a-link v-if="f.credential && !creds.length" class="ch-gap" @click="scrollToCredentials">去添加访问凭证</a-link>
                </template>
              </a-form-item>
            </template>
          </template>
        </a-form>

        <div class="ch-actions">
          <a-button type="primary" :loading="saving" @click="save">保存</a-button>
          <a-button @click="reset(current)">还原</a-button>
        </div>

        <div v-if="current.testable" class="ch-test">
          <div class="ch-test__title">测试已保存的配置</div>
          <p class="ch-sub">使用已保存的配置发送一条测试消息；护栏测试按次计费；支付仅校验密钥与证书。</p>
          <div class="ch-test__row">
            <a-input v-if="current.code === 'sms'" v-model="testInput[current.code].phone" placeholder="接收测试短信的手机号" />
            <a-input v-if="current.code === 'email'" v-model="testInput[current.code].to" placeholder="接收测试邮件的邮箱" />
            <a-select v-if="current.code === 'robots'" v-model="testInput[current.code].target"
              :options="[{ value: 'alert', label: '值班群' }, { value: 'finance', label: '财务群' }, { value: 'staff', label: '员工通知机器人' }]" />
            <a-button :loading="testing" @click="runTest">发送测试</a-button>
          </div>
        </div>
      </template>
    </a-drawer>

    <RevealSecretModal :target="reveal" @close="reveal = null" />
  </div>
</template>

<style scoped>
.ch-tip { font-size: 13px; color: var(--st-text-2); margin-bottom: 12px; }
.ch-loading { padding: 40px; text-align: center; }
.ch-grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(300px, 1fr)); gap: 16px; }
.ch-tile { display: flex; flex-direction: column; gap: 8px; padding: 16px; min-width: 0; border: 1px solid var(--st-border); }
.ch-tile.is-on { border-color: var(--st-success, #00b42a); }
.ch-tile__head { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
.ch-tile__title { font-weight: 600; font-size: 15px; }
.ch-tile__hint { margin: 0; font-size: 13px; color: var(--st-text-2); line-height: 1.6; }
.ch-tile__facts { margin: 0; padding: 0; list-style: none; font-size: 12px; color: var(--st-text-2); line-height: 1.8; }
.ch-tile__facts li { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ch-tile__err { font-size: 12px; color: var(--st-danger, #f53f3f); }
.ch-tile__foot { display: flex; align-items: center; justify-content: space-between; margin-top: auto; padding-top: 4px; }
.ch-hint { font-size: 13px; color: var(--st-text-2); margin: 0 0 16px; line-height: 1.7; }
.ch-err { margin-bottom: 12px; }
.ch-more { margin: 4px 0 12px; }
.ch-more :deep(.arco-collapse-item-content) { padding-left: 0; padding-right: 0; }
.ch-secret-box { display: flex; flex-direction: column; width: 100%; }
.ch-secret { display: flex; align-items: center; flex-wrap: wrap; gap: 8px; margin-bottom: 6px; white-space: nowrap; }
.ch-actions { display: flex; gap: 8px; }
.ch-test { margin-top: 24px; padding-top: 16px; border-top: 1px solid var(--st-border); }
.ch-test__title { font-weight: 600; margin-bottom: 4px; }
.ch-test__row { display: flex; gap: 8px; margin-top: 8px; }
.ch-test__row > :first-child:not(:last-child) { flex: 1; }
.ch-sub { font-size: 12px; color: var(--st-text-3); }
.ch-tile__source { font-size: 12px; }
.ch-tile__source-val { color: var(--st-text-1); }
.ch-tile__source-note { margin: 2px 0 0; line-height: 1.5; }
.ch-drawer-source { margin: 0 0 12px; }
.ch-creds { margin-top: 24px; scroll-margin-top: 16px; }
.ch-gap { margin-left: 8px; }
</style>
