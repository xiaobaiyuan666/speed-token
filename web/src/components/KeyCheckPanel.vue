<script setup lang="ts">
/**
 * 自助验证：可信报告里的数字是平台测的，这里让买家用自己的 Key 亲手验一次。
 * 选一把自己的 Key，平台用它向这个挂牌（model 写「模型名@短码」）发 3 道有唯一标准答案的公开题
 * （POST /api/console/buy/keys/{id}/check，鉴权、选路、计费与正常调用完全相同，按正常价格计费），
 * 显示每题是否答对、耗时，再按请求 ID 取调用详情，给出供应挂牌、计量核对、合计费用（components/tryEvidence.ts）。
 * 只陈述这一次看到的事实，不下结论；未登录时只给登录入口。
 */
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { IconCheckCircleFill, IconCloseCircleFill, IconExclamationCircleFill } from '@arco-design/web-vue/es/icon'
import { useSessionStore } from '@/stores/session'
import { checkKeyById, listKeys, type ApiKey, type KeyCheckResult } from '@/api/console/keys'
import { getLog } from '@/api/console/usage'
import { isApiError } from '@/api/errors'
import { discountFromComposite, discountText } from '@/utils/discount'
import { checkEvidence, checkHeadline, checkItemText, type EvidenceLog, type EvidenceRow } from './tryEvidence'

const props = defineProps<{
  /** 要验证的对象：「模型名@短码」只验这个挂牌；只写模型名时由智能路由选择 */
  model: string
}>()

const session = useSessionStore()
const route = useRoute()
const router = useRouter()

const keys = ref<ApiKey[]>([])
const keysLoaded = ref(false)
const keyId = ref<string>('')
async function loadKeys() {
  if (!session.loggedIn) return
  try {
    const page = await listKeys({ status: 'enabled', page_size: 50 }, { silent: true })
    keys.value = page.items.filter((k) => !k.expired)
    if (!keys.value.some((k) => k.id === keyId.value)) keyId.value = keys.value[0]?.id ?? ''
  } catch {
    keys.value = []
  } finally {
    keysLoaded.value = true
  }
}
watch(() => session.loggedIn, loadKeys, { immediate: true })

const loading = ref(false)
const result = ref<KeyCheckResult | null>(null)
const failText = ref('')
const evidence = ref<EvidenceRow[]>([])
const evidenceState = ref<'idle' | 'loading' | 'done' | 'late'>('idle')
let seq = 0
onBeforeUnmount(() => seq++)
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms))

const headline = computed(() => (result.value ? checkHeadline(result.value) : null))
const isBalance = computed(() => result.value?.error_code === 'insufficient_balance')

/** 调用详情入账有几秒延迟：轮询到全部取到为止，最多 8 轮；取到一部分也先显示 */
async function loadEvidence(ids: string[]) {
  const my = ++seq
  evidenceState.value = 'loading'
  const got = new Map<string, EvidenceLog>()
  for (let i = 0; i < 8 && got.size < ids.length; i++) {
    await sleep(i === 0 ? 800 : 1500)
    if (my !== seq) return
    for (const id of ids) {
      if (got.has(id)) continue
      try {
        got.set(id, await getLog(id, { silent: true }))
      } catch {
        /* 还没入账：下一轮再取 */
      }
      if (my !== seq) return
    }
  }
  evidence.value = checkEvidence([...got.values()], (r, c) => discountText(discountFromComposite(r, c)))
  evidenceState.value = evidence.value.length ? 'done' : 'late'
}

async function run() {
  if (!keyId.value || loading.value) return
  loading.value = true
  failText.value = ''
  result.value = null
  evidence.value = []
  evidenceState.value = 'idle'
  seq++
  try {
    result.value = await checkKeyById(keyId.value, props.model, { silent: true })
    const ids = result.value.items.filter((x) => x.ok).map((x) => x.request_id)
    if (ids.length) void loadEvidence(ids)
  } catch (e) {
    failText.value = isApiError(e) ? e.message : '验证未能发起，请稍后重试'
  } finally {
    loading.value = false
  }
}
</script>

<template>
  <div class="kc">
    <div class="kc__head">
      <span class="kc__title">自助验证</span>
      <span class="kc__sub">用你自己的 Key 向这个挂牌发 3 道有标准答案的题，核对回答、供应挂牌与计量。</span>
    </div>

    <div v-if="!session.loggedIn" class="kc__row">
      <a-button size="small" type="outline" @click="router.push({ path: '/login', query: { redirect: route.fullPath } })">登录后验证</a-button>
      <span class="kc__muted">上面的数字由平台测得；登录后可以用自己的 Key 亲自验证一次。</span>
    </div>
    <div v-else-if="keysLoaded && !keys.length" class="kc__row">
      <a-button size="small" type="outline" @click="router.push('/buy/keys')">创建 API Key</a-button>
      <span class="kc__muted">还没有可用的 API Key，创建后回到本页验证。</span>
    </div>
    <div v-else class="kc__row">
      <a-select v-model="keyId" size="small" class="kc__select" placeholder="选择 API Key" :loading="!keysLoaded">
        <a-option v-for="k in keys" :key="k.id" :value="k.id">{{ k.name }}（{{ k.key_masked }}）</a-option>
      </a-select>
      <a-button size="small" type="primary" :loading="loading" :disabled="!keyId" @click="run">发起验证</a-button>
      <span class="kc__muted">共 3 次短请求，按正常价格从余额计费，可在用量明细逐条查看。</span>
    </div>

    <div v-if="loading" class="kc__muted">正在依次发出 3 道题，通常需要几秒到几十秒…</div>
    <div v-if="failText" class="kc__res is-fail">{{ failText }}</div>

    <div v-if="result && headline" class="kc__res" :class="`is-${headline.tone}`">
      <div class="kc__line">
        <IconCheckCircleFill v-if="headline.tone === 'ok'" class="kc__icon" />
        <IconExclamationCircleFill v-else-if="headline.tone === 'warn'" class="kc__icon" />
        <IconCloseCircleFill v-else class="kc__icon" />
        {{ headline.text }}
      </div>
      <ul v-if="result.items.length" class="kc__items">
        <li v-for="it in result.items" :key="it.request_id">
          {{ checkItemText(it) }}
          <a-link :hoverable="false" class="kc__req" @click="router.push({ path: '/buy/usage', query: { request_id: it.request_id } })">{{ it.request_id }}</a-link>
        </li>
      </ul>
      <div v-if="result.error_code" class="kc__err">
        <template v-if="isBalance">余额不足，充值后即可验证。<a-link :hoverable="false" @click="router.push('/wallet')">去充值</a-link></template>
        <template v-else>未成功的原因（{{ result.error_code }}）：{{ result.message }}<span v-if="result.fix">　处理建议：{{ result.fix }}</span></template>
      </div>
      <div v-if="evidenceState === 'loading'" class="kc__muted">正在读取这几次调用的供应挂牌、计量核对与费用…</div>
      <dl v-else-if="evidenceState === 'done'" class="kc__ev">
        <template v-for="r in evidence" :key="r.label">
          <dt>{{ r.label }}</dt>
          <dd :class="{ 'kc__ev-strong': r.strong }">{{ r.text }}</dd>
        </template>
      </dl>
      <div v-else-if="evidenceState === 'late'" class="kc__muted">这几次调用的供应挂牌与费用稍后可在用量明细查看。</div>
      <div v-if="result.called > 0" class="kc__muted">以上是这一次验证看到的结果，题量少，仅供你自行核对；长期表现见本页各组指标。</div>
    </div>
  </div>
</template>

<style scoped>
.kc { display: flex; flex-direction: column; gap: 8px; }
.kc__head { display: flex; align-items: baseline; gap: 10px; flex-wrap: wrap; }
.kc__title { font-size: 14px; font-weight: 600; color: var(--st-text-1); }
.kc__sub { font-size: 12px; color: var(--st-text-3); }
.kc__row { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.kc__select { width: 260px; }
.kc__muted { font-size: 12px; color: var(--st-text-3); line-height: 18px; }
.kc__res { font-size: 13px; line-height: 20px; color: var(--st-text-1); display: flex; flex-direction: column; gap: 6px; }
.kc__line { font-weight: 500; }
.kc__res.is-ok .kc__line { color: var(--st-success); }
.kc__res.is-warn .kc__line { color: var(--st-warning); }
.kc__res.is-fail, .kc__res.is-fail .kc__line { color: var(--st-danger); }
.kc__icon { margin-right: 4px; vertical-align: -2px; }
.kc__items { margin: 0; padding-left: 18px; font-size: 12px; color: var(--st-text-2); }
.kc__req { margin-left: 8px; font-size: 12px; }
.kc__err { font-size: 12px; color: var(--st-danger); }
.kc__ev {
  margin: 0; padding: 8px 10px; border-radius: 6px; background: var(--st-bg-2, var(--st-table-line));
  display: grid; grid-template-columns: max-content 1fr; gap: 4px 12px; font-size: 12px; line-height: 18px;
}
.kc__ev dt { color: var(--st-text-3); }
.kc__ev dd { margin: 0; color: var(--st-text-1); word-break: break-all; }
.kc__ev-strong { font-weight: 500; }
</style>
