<script setup lang="ts">
/**
 * 创建 / 重置成功弹窗：绿色对勾 + 标题；灰底等宽框完整显示 Key +「复制」主按钮；
 * 红色 12px「关闭后无法再次查看完整 Key」；底部「我已保存」。只能点「我已保存」关闭。
 * 下方带完整 Key 的调用示例：curl / Python / Claude Code，与快速买入同一个生成函数（GET /api/console/hall/examples）；
 * Key 限定了模型时用第一个可用模型，否则后端按近 30 天最常用、再按在售挂牌最多选。
 * 有明文时给「一键导入到 CC Switch」（Claude Code / Codex，与 Sub2API 同一做法）。
 * 「立即试调」（第二部分）：用示例里的模型和这把明文 Key 让平台发一次最小请求（KeyTryButton），按正常计费。
 */
import { copyToClipboard } from '@/utils/clipboard'
import { computed, ref, watch } from 'vue'
import { Message } from '@arco-design/web-vue'
import { IconCheckCircleFill, IconCopy } from '@arco-design/web-vue/es/icon'
import type { ApiKeyCreated } from '@/api/console/keys'
import KeyTryButton from '@/components/KeyTryButton.vue'
import CcSwitchImport from '@/components/CcSwitchImport.vue'
import { getKeyExamples, QUICK_BUY_KEY_PLACEHOLDER, type KeyExamples, type QuickBuyExampleKey } from '@/api/console/hall'
import { exampleKeyOf, type ExampleLang } from '@/utils/apiExamples'
import { embedExampleKey, isEmbedLike } from '@/utils/model-kind'

const props = defineProps<{ visible: boolean; created: ApiKeyCreated | null; rotated?: boolean; baseUrl?: string }>()
const emit = defineEmits<{ 'update:visible': [v: boolean] }>()

const copied = ref(false)
const examples = ref<KeyExamples | null>(null)
const protocol = ref<'openai' | 'anthropic'>('openai')
const lang = ref<ExampleLang>('curl')

watch(
  () => props.visible,
  async (v) => {
    if (!v) return
    copied.value = false
    examples.value = null
    try {
      examples.value = await getKeyExamples(props.created?.model_scope ?? undefined, { silent: true })
    } catch {
      examples.value = null // 示例拿不到不影响保存 Key
    }
  },
)

// Claude Code、Codex 各自只有一种协议，不显示协议切换
// 示例模型是向量 / 重排模型时只有 curl、Python 两种（/v1/embeddings、/v1/rerank），不分协议
const embedKind = computed(() => isEmbedLike(examples.value?.kind))
const exampleKey = computed<QuickBuyExampleKey>(() =>
  embedKind.value ? (embedExampleKey(examples.value?.kind, lang.value === 'python' ? 'python' : 'curl') as QuickBuyExampleKey) : exampleKeyOf(lang.value, protocol.value),
)
const code = computed(() => {
  const raw = examples.value?.examples[exampleKey.value]
  if (!raw) return ''
  return raw.split(QUICK_BUY_KEY_PLACEHOLDER).join(props.created?.secret || '你的完整 Key')
})

async function copyExample() {
  if (!code.value) return
  if (await copyToClipboard(code.value)) Message.success(props.created?.secret ? '调用示例已复制（含完整 Key）' : '调用示例已复制')
  else Message.error('复制失败，请手动选择复制')
}

async function copy() {
  const s = props.created?.secret
  if (!s) return
  if (await copyToClipboard(s)) {
    copied.value = true
    Message.success('已复制 Key')
  } else Message.error('复制失败，请手动选择复制')
}
</script>

<template>
  <a-modal
    :visible="visible"
    :width="620"
    :closable="false"
    :mask-closable="false"
    :esc-to-close="false"
    hide-cancel
    ok-text="我已保存"
    unmount-on-close
    @ok="emit('update:visible', false)"
  >
    <div class="ks">
      <IconCheckCircleFill class="ks__icon" />
      <div class="ks__title">{{ rotated ? 'Key 已重置' : 'Key 创建成功' }}</div>
      <div class="ks__name">{{ created?.name }}</div>
      <template v-if="created?.secret">
        <div class="ks__box st-num">{{ created.secret }}</div>
        <a-button type="primary" @click="copy">
          <template #icon><IconCopy /></template>
          {{ copied ? '已复制' : '复制' }}
        </a-button>
        <div class="ks__danger">关闭后无法再次查看完整 Key</div>
      </template>
      <div v-else class="ks__warn">该 Key 已创建，完整 Key 无法再次显示，如未保存请重置。</div>
      <div v-if="rotated" class="ks__note">旧 Key 已立即失效，已用额度保留。</div>
      <div v-if="created && !created.engine_ready" class="ks__note">调用服务开通中，预计 1 分钟内可用。</div>
      <div v-if="baseUrl" class="ks__note">接入地址 <span class="st-num">{{ baseUrl }}</span></div>
      <CcSwitchImport v-if="created?.secret && baseUrl" class="ks__ccs" :secret="created.secret" :base="baseUrl" :scope="created.model_scope" />

      <div v-if="examples" class="ks__ex">
        <div class="ks__ex-head">
          <span class="ks__ex-title">调用示例</span>
          <a-radio-group v-model="lang" type="button" size="small">
            <a-radio value="curl">curl</a-radio>
            <a-radio value="python">Python</a-radio>
            <a-radio v-if="!embedKind" value="claude_code">Claude Code</a-radio>
            <a-radio v-if="!embedKind" value="codex">Codex</a-radio>
          </a-radio-group>
          <a-radio-group v-if="!embedKind && lang !== 'claude_code' && lang !== 'codex'" v-model="protocol" type="button" size="small">
            <a-radio value="openai">OpenAI 格式</a-radio>
            <a-radio value="anthropic">Claude 格式</a-radio>
          </a-radio-group>
        </div>
        <div class="ks__code">
          <a-button size="mini" type="text" class="ks__code-copy" aria-label="复制示例" @click="copyExample"><template #icon><IconCopy /></template></a-button>
          <pre>{{ code }}</pre>
        </div>
        <KeyTryButton
          v-if="!embedKind && created?.secret && examples.model_source !== 'none' && !examples.scope_unavailable"
          :secret="created.secret"
          :model="examples.model"
        />
        <div class="ks__note ks__ex-note">
          示例模型：<span class="st-num">{{ examples.model }}</span>，可替换为该 Key 可用的任一模型。<template v-if="examples.scope_unavailable"><span class="ks__warn">该 Key 限定的模型均已下架或停用，请先修改可用模型范围。</span></template><template v-if="created?.secret">示例含完整 Key，请勿公开。</template>
        </div>
      </div>
    </div>
  </a-modal>
</template>

<style scoped>
.ks { display: flex; flex-direction: column; align-items: center; gap: 10px; padding: 8px 0 4px; text-align: center; }
.ks__icon { font-size: 40px; color: var(--st-success); }
.ks__title { font-size: 16px; font-weight: 500; color: var(--st-text-1); }
.ks__name { font-size: 13px; color: var(--st-text-3); margin-top: -6px; }
.ks__box {
  width: 100%;
  background: var(--st-info-light);
  border: 1px solid var(--st-table-line);
  border-radius: 5px;
  padding: 12px;
  font-size: 13px;
  word-break: break-all;
  user-select: all;
  color: var(--st-text-1);
}
.ks__danger { font-size: 12px; color: var(--st-danger); }
.ks__warn { font-size: 13px; color: var(--st-warning); background: var(--st-warning-light); padding: 8px 12px; border-radius: 4px; }
.ks__note { font-size: 12px; color: var(--st-text-3); }
.ks__warn { color: var(--st-warning); }
.ks__ex { width: 100%; margin-top: 6px; padding-top: 12px; border-top: 1px solid var(--st-table-line); text-align: left; display: flex; flex-direction: column; gap: 8px; }
.ks__ex-head { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; }
.ks__ex-title { font-size: 13px; font-weight: 600; color: var(--st-text-1); margin-right: auto; }
.ks__code { position: relative; background: var(--st-ink); border-radius: 4px; }
.ks__code pre { margin: 0; padding: 10px 36px 10px 12px; color: var(--st-topbar-text); font-family: var(--st-mono); font-size: 12px; line-height: 18px; white-space: pre-wrap; word-break: break-all; max-height: 220px; overflow: auto; }
.ks__code-copy { position: absolute; top: 4px; right: 4px; color: var(--st-text-4); }
.ks__ex-note { line-height: 18px; }
.ks__ccs { margin-top: 10px; justify-content: center; text-align: center; }
</style>
