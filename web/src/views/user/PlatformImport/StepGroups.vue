<script setup lang="ts">
/**
 * 导入上游平台 · 第二步：分组（导入向导与平台详情「新增分组」共用）。
 * 默认方式 A；只有第一步识别结果明确支持读取分组时才默认方式 B。
 * - 方式 A「粘贴 Key」：表格逐行填分组名、Key、协议、倍率（可选）、说明（可选），可一次粘贴多行（最多 30 行）；
 *   POST /platforms/{id}/groups，单行错误写在该行，其他行照建。
 * - 方式 B「读取分组」（仅 Sub2API、未配出站代理）：粘贴上游账号的访问令牌，POST groups/read 读出可用分组，勾选、改名后
 *   POST groups/from-upstream 为每个分组创建 Key 并建草稿（新 Key 不回传浏览器）。
 *   访问令牌：输入框 autocomplete="off"，读取请求发出后立即清空输入框；令牌只放在本组件的普通变量里（不进响应式状态、pinia、localStorage），
 *   供紧接着的「创建分组」使用一次，创建后、离开本步或 10 分钟后丢弃，之后需要重新粘贴。
 * - 平台配了出站代理：代理明文随方式 A 请求提交；从平台详情来新增分组时代理需重新填写（账号密码不保存明文）。
 */
import { computed, onBeforeUnmount, reactive, ref } from 'vue'
import { Message } from '@arco-design/web-vue'
import {
  addGroupsByKey,
  addGroupsFromUpstream,
  readUpstreamGroups,
  type GroupCreateResult,
  type PlatformDTO,
  type UpstreamGroup,
} from '@/api/console/sell-platforms'
import { checkProxyForm, emptyProxyForm, proxyText, toProxyInput, type ProxyForm } from '@/utils/proxy'
import ProxyFields from '../AssetDetail/ProxyFields.vue'
import { errText, PROTOCOL_TEXT } from '../AssetDetail/sell-utils'
import { checkKeyRow, defaultGroupMode, emptyKeyRow, parsePastedRows, type KeyRowForm } from './import-utils'

const props = defineProps<{
  platform: PlatformDTO
  /** 第一步填的代理（内存）；从平台详情来新增分组时为 null */
  proxy: ProxyForm | null
  /** 平台识别结果：能否读取分组；未知为 undefined */
  groupReadSupported?: boolean
}>()
const emit = defineEmits<{ created: [assetIds: string[]] }>()

const MAX_ROWS = 30
const canReadGroups = computed(() => props.platform.platform_type === 'sub2api' && !props.platform.proxy && props.groupReadSupported !== false)
// 默认「粘贴 Key」：只有第一步识别结果明确支持读取分组时才默认「读取分组」（从平台详情新增分组时识别结果未知）
const mode = ref<'key' | 'read'>(defaultGroupMode(canReadGroups.value, props.groupReadSupported))

/** 平台有代理、但本页内存里没有代理明文：需要重新填写 */
const needProxy = computed(() => !!props.platform.proxy && !props.proxy)
const proxyForm = ref<ProxyForm>(props.proxy ? { ...props.proxy } : emptyProxyForm())
const proxyErr = computed(() => (needProxy.value ? (proxyForm.value.scheme === 'none' ? '平台配了出站代理，请重新填写代理' : checkProxyForm(proxyForm.value)) : ''))

/** 本次已建好的分组 */
const created = ref<GroupCreateResult[]>([])

/* ---------------- 方式 A ---------------- */
type Row = KeyRowForm & { error?: string; uid: number }
let uidSeq = 0
const newRow = (r: KeyRowForm = emptyKeyRow()): Row => ({ ...r, uid: ++uidSeq })
const rows = ref<Row[]>([newRow()])
const paste = reactive({ visible: false, text: '' })
const savingA = ref(false)
const rowErr = (i: number) => checkKeyRow(rows.value[i], rows.value)
const anyRowErr = computed(() => rows.value.some((_, i) => !!rowErr(i)))

function addRow() {
  if (rows.value.length >= MAX_ROWS) return Message.warning(`一次最多 ${MAX_ROWS} 行`)
  rows.value.push(newRow())
}
function removeRow(i: number) {
  rows.value.splice(i, 1)
  if (!rows.value.length) rows.value.push(newRow())
}
function applyPaste() {
  const room = MAX_ROWS - rows.value.filter((r) => r.name || r.api_key).length
  const parsed = parsePastedRows(paste.text, Math.max(0, room))
  if (!parsed.length) return Message.warning('没有识别到分组，请按「分组名、Key、倍率、说明」每行一个分组粘贴')
  rows.value = [...rows.value.filter((r) => r.name || r.api_key), ...parsed.map((r) => newRow(r))]
  paste.text = ''
  paste.visible = false
  Message.success(`已填入 ${parsed.length} 行`)
}

async function submitKeys() {
  if (anyRowErr.value) return Message.warning(rows.value.map((_, i) => rowErr(i)).find(Boolean)!)
  if (proxyErr.value) return Message.warning(proxyErr.value)
  savingA.value = true
  try {
    const px = toProxyInput(needProxy.value ? proxyForm.value : (props.proxy ?? emptyProxyForm()))
    const r = await addGroupsByKey(
      props.platform.id,
      {
        ...(px ? { proxy: px } : {}),
        groups: rows.value.map((x) => ({
          name: x.name.trim(),
          api_key: x.api_key.trim(),
          protocol: x.protocol,
          ...(x.mult.trim() ? { mult: x.mult.trim() } : {}),
          ...(x.note.trim() ? { note: x.note.trim() } : {}),
        })),
      },
      { silent: true },
    )
    const ok = r.groups.filter((g) => g.ok)
    const failed = new Map(r.groups.filter((g) => !g.ok).map((g) => [g.index, g.error?.message ?? '创建失败']))
    created.value.push(...ok)
    // 建好的行移走（Key 不留在页面上），失败的行留下并标出原因
    const left = rows.value.map((x, i) => ({ ...x, error: failed.get(i) })).filter((_, i) => failed.has(i))
    rows.value = left.length ? left : [newRow()]
    if (ok.length) Message.success(`已添加 ${ok.length} 个分组${failed.size ? `，${failed.size} 行未通过，请按提示修改` : ''}`)
    else Message.error('没有添加成功的分组，请按每行提示修改')
  } catch (e) {
    Message.error(errText(e))
  } finally {
    savingA.value = false
  }
}

/* ---------------- 方式 B ---------------- */
const tokenInput = ref('')
// 令牌只放在普通变量里，不进响应式状态
let heldToken = ''
let tokenTimer: ReturnType<typeof setTimeout> | null = null
const hasToken = ref(false)
function dropToken() {
  heldToken = ''
  hasToken.value = false
  if (tokenTimer) clearTimeout(tokenTimer)
  tokenTimer = null
}
onBeforeUnmount(dropToken)

interface ReadRow extends UpstreamGroup {
  checked: boolean
}
const readRows = ref<ReadRow[]>([])
const reading = ref(false)
const creatingB = ref(false)
const readErr = ref('')

async function readGroups() {
  const t = tokenInput.value.trim()
  tokenInput.value = ''
  if (!t) return Message.warning('请粘贴访问令牌')
  readErr.value = ''
  reading.value = true
  try {
    const r = await readUpstreamGroups(props.platform.id, { access_token: t }, { silent: true })
    heldToken = t
    hasToken.value = true
    if (tokenTimer) clearTimeout(tokenTimer)
    tokenTimer = setTimeout(dropToken, 10 * 60 * 1000)
    readRows.value = r.groups.map((g) => ({ ...g, checked: g.supported }))
    if (!r.groups.length) readErr.value = '上游账号下没有可用分组'
  } catch (e) {
    readErr.value = errText(e)
  } finally {
    reading.value = false
  }
}

const checkedRead = computed(() => readRows.value.filter((r) => r.checked))
const readRowErr = (r: ReadRow) => (!r.name.trim() ? '请填写分组名' : [...r.name.trim()].length > 24 ? '分组名不超过 24 个字' : '')

async function createFromUpstream() {
  if (!checkedRead.value.length) return Message.warning('请至少勾选一个分组')
  const bad = checkedRead.value.find((r) => readRowErr(r))
  if (bad) return Message.warning(`${bad.name || '未命名分组'}：${readRowErr(bad)}`)
  if (checkedRead.value.length > MAX_ROWS) return Message.warning(`一次最多 ${MAX_ROWS} 个分组`)
  if (!heldToken) return Message.warning('访问令牌已丢弃，请重新粘贴并读取分组')
  creatingB.value = true
  const token = heldToken
  dropToken()
  try {
    const r = await addGroupsFromUpstream(
      props.platform.id,
      {
        access_token: token,
        groups: checkedRead.value.map((g) => ({ ref: g.ref, name: g.name.trim(), note: g.note, protocol: g.protocol, published_mult: g.published_mult })),
      },
      { silent: true },
    )
    const ok = r.groups.filter((g) => g.ok)
    created.value.push(...ok)
    const okRefs = new Set(ok.map((g) => checkedRead.value[g.index]?.ref))
    readRows.value = readRows.value.filter((x) => !okRefs.has(x.ref))
    const failed = r.groups.filter((g) => !g.ok)
    if (failed.length) readErr.value = failed.map((g) => `${g.name}：${g.error?.message ?? '创建失败'}`).join('；') + '。如需重试，请重新粘贴访问令牌并读取分组。'
    if (ok.length) Message.success(`已为 ${ok.length} 个分组创建 Key`)
  } catch (e) {
    readErr.value = errText(e) + '。如需重试，请重新粘贴访问令牌并读取分组。'
  } finally {
    creatingB.value = false
  }
}

function next() {
  if (!created.value.length) return Message.warning('还没有添加分组')
  emit(
    'created',
    created.value.map((g) => g.asset_id!).filter(Boolean),
  )
}
defineExpose({ next, created })
</script>

<template>
  <div class="sg">
    <div class="sg__head">
      <span>平台：<b>{{ platform.name }}</b> <span class="sg__muted st-num">{{ platform.base_host }}</span></span>
      <span v-if="platform.proxy" class="sg__muted">出站代理：{{ proxyText(platform.proxy) }}</span>
    </div>

    <a-form v-if="needProxy" :model="proxyForm" layout="horizontal" :label-col-props="{ span: 4 }" :wrapper-col-props="{ span: 20 }" class="sg__proxy">
      <ProxyFields v-model="proxyForm" label="出站代理" none-label="未填写">
        <template #extra>平台配了出站代理。代理账号密码不保存明文，新增分组时请重新填写，新分组按此代理访问上游。</template>
      </ProxyFields>
    </a-form>

    <a-radio-group v-model="mode" type="button" class="sg__mode">
      <a-radio value="key">粘贴 Key</a-radio>
      <a-radio v-if="canReadGroups" value="read">读取分组（Sub2API）</a-radio>
    </a-radio-group>
    <div v-if="!canReadGroups" class="sg__muted sg__mb">
      {{ platform.proxy ? '平台配了出站代理，只能粘贴分组 Key。' : platform.platform_type !== 'sub2api' ? '读取分组仅支持 Sub2API 平台，请逐个粘贴分组 Key。' : '该平台不支持读取分组，请逐个粘贴分组 Key。' }}
    </div>

    <!-- 方式 B -->
    <div v-if="mode === 'read'" class="sg__panel">
      <a-form :model="{}" layout="vertical">
        <a-form-item label="访问令牌">
          <div class="sg__token">
            <a-input-password v-model="tokenInput" placeholder="粘贴上游账号的访问令牌" allow-clear autocomplete="off" />
            <a-button type="primary" :loading="reading" @click="readGroups">读取分组</a-button>
          </div>
          <template #extra>令牌只用于本次读取分组和创建分组 Key，不保存、不记录。每个勾选的分组会自动创建一个名为「SpeedToken-分组名」的 Key。</template>
        </a-form-item>
      </a-form>
      <a-alert v-if="readErr" type="warning" class="sg__mb">{{ readErr }}</a-alert>
      <a-table v-if="readRows.length" row-key="ref" :data="readRows" :pagination="false" size="small" :scroll="{ x: 760 }">
        <template #columns>
          <a-table-column title="" :width="44">
            <template #cell="{ record: r }"><a-checkbox v-model="r.checked" :disabled="!r.supported" /></template>
          </a-table-column>
          <a-table-column title="分组名" :width="220">
            <template #cell="{ record: r }">
              <a-input v-model="r.name" size="small" :max-length="24" :error="r.checked && !!readRowErr(r)" />
            </template>
          </a-table-column>
          <a-table-column title="协议" :width="130"><template #cell="{ record: r }">{{ PROTOCOL_TEXT[r.protocol] ?? r.protocol }}</template></a-table-column>
          <a-table-column title="公布倍率" :width="100" align="right"><template #cell="{ record: r }"><span class="st-num">{{ r.published_mult }}</span></template></a-table-column>
          <a-table-column title="分组说明">
            <template #cell="{ record: r }">
              <a-input v-model="r.note" size="small" placeholder="可选" />
              <div v-if="!r.supported" class="sg__muted">该分组的协议暂不支持</div>
            </template>
          </a-table-column>
        </template>
      </a-table>
      <div v-if="readRows.length" class="sg__actions">
        <span class="sg__muted">已勾选 {{ checkedRead.length }} 个{{ hasToken ? '' : '；访问令牌已丢弃，请重新读取' }}</span>
        <a-button type="primary" :loading="creatingB" :disabled="!hasToken || !checkedRead.length" @click="createFromUpstream">创建分组 Key 并添加</a-button>
      </div>
    </div>

    <!-- 方式 A -->
    <div v-else class="sg__panel">
      <a-table row-key="uid" :data="rows" :pagination="false" size="small" :scroll="{ x: 900 }">
        <template #columns>
          <a-table-column title="分组名" :width="180">
            <template #cell="{ record: r }"><a-input v-model="r.name" size="small" :max-length="24" placeholder="例如 claude-Max" /></template>
          </a-table-column>
          <a-table-column title="Key" :width="240">
            <template #cell="{ record: r }"><a-input-password v-model="r.api_key" size="small" placeholder="分组 Key" autocomplete="new-password" /></template>
          </a-table-column>
          <a-table-column title="协议" :width="150">
            <template #cell="{ record: r }">
              <a-select v-model="r.protocol" size="small">
                <a-option value="openai">OpenAI 兼容</a-option>
                <a-option value="anthropic">Anthropic 原生</a-option>
              </a-select>
            </template>
          </a-table-column>
          <a-table-column title="上游倍率" :width="100">
            <template #cell="{ record: r }"><a-input v-model="r.mult" size="small" placeholder="可选" /></template>
          </a-table-column>
          <a-table-column title="分组说明">
            <template #cell="{ record: r, rowIndex }">
              <a-input v-model="r.note" size="small" placeholder="可选" />
              <div v-if="r.error || ((r.name || r.api_key) && rowErr(rowIndex))" class="sg__err">{{ r.error || rowErr(rowIndex) }}</div>
            </template>
          </a-table-column>
          <a-table-column title="" :width="60">
            <template #cell="{ rowIndex }"><a-link status="danger" @click="removeRow(rowIndex)">删除</a-link></template>
          </a-table-column>
        </template>
      </a-table>
      <div class="sg__actions">
        <span>
          <a-button size="small" @click="addRow">添加一行</a-button>
          <a-button size="small" class="sg__ml" @click="paste.visible = true">粘贴多行</a-button>
          <span class="sg__muted sg__ml">倍率可不填：读取不到倍率接口时按你填的值计算成本。</span>
        </span>
        <a-button type="primary" :loading="savingA" @click="submitKeys">添加分组</a-button>
      </div>
    </div>

    <div v-if="created.length" class="sg__done">
      <div class="sg__done-title">已添加 {{ created.length }} 个分组，下一步将检测每个分组可用的模型：</div>
      <a-tag v-for="g in created" :key="g.asset_id ?? g.index" class="sg__tag">{{ g.name }}<span v-if="g.key_masked" class="st-num sg__muted"> {{ g.key_masked }}</span></a-tag>
    </div>

    <a-modal v-model:visible="paste.visible" title="粘贴多行" ok-text="识别并填入" :on-before-ok="() => (applyPaste(), true)" unmount-on-close @close="paste.text = ''">
      <a-textarea v-model="paste.text" :auto-size="{ minRows: 6, maxRows: 14 }" placeholder="每行一个分组：分组名、Key、倍率（可选）、说明（可选），用 Tab 或逗号分隔。可直接从表格复制。" />
      <p class="sg__muted">粘贴的内容只在本页使用，不保存。一次最多 {{ MAX_ROWS }} 行。</p>
    </a-modal>
  </div>
</template>

<style scoped>
.sg { max-width: 1000px; margin: 0 auto; }
.sg__head { display: flex; gap: 16px; flex-wrap: wrap; margin-bottom: 12px; }
.sg__proxy { max-width: 760px; }
.sg__mode { margin-bottom: 8px; }
.sg__panel { margin-top: 8px; }
.sg__token { display: flex; gap: 8px; width: 100%; }
.sg__actions { display: flex; justify-content: space-between; align-items: center; gap: 8px; margin-top: 12px; flex-wrap: wrap; }
.sg__muted { color: var(--st-text-3); font-size: 12px; }
.sg__err { color: var(--st-danger); font-size: 12px; margin-top: 2px; }
.sg__ml { margin-left: 8px; }
.sg__mb { margin-bottom: 8px; }
.sg__done { margin-top: 16px; padding: 12px; background: var(--st-fill-1, var(--color-fill-1)); border-radius: 4px; }
.sg__done-title { margin-bottom: 8px; font-size: 13px; }
.sg__tag { margin: 0 6px 6px 0; }
</style>
