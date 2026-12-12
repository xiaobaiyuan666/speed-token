<script setup lang="ts">
/**
 * 页签「模型说明」：能力、上下文、支持的接口、官方参考价、计费说明；备案号 / 上线编号一行（没有的标「未公示备案号」）。
 */
import { filingText, NO_FILING_HELP, NO_FILING_LABEL, PER_REQUEST_NOTE, refPriceBasis } from '@/utils/legal'
import { computed, ref } from 'vue'
import UnitPrice from '@/components/UnitPrice.vue'
import type { ModelDetail } from '@/api/market'
import { formatNumber } from '@/utils/format'
import { CAPABILITY_LABEL, ORIGIN_LABEL_FULL } from './labels'
import { isEmbedLike, kindBillingNote, kindLabel } from '@/utils/model-kind'

const props = defineProps<{ model: ModelDetail }>()

const caps = computed(() =>
  Object.entries(props.model.capabilities ?? {})
    .filter(([, v]) => v)
    .map(([k]) => CAPABILITY_LABEL[k] ?? k),
)
const COUNT_METHOD: Record<string, string> = {
  ratio: '按字符比例估算',
  tokenizer: '按官方分词器计数',
}
/** 计费说明默认只显示前两条 */
const billingOpen = ref(false)
</script>

<template>
  <div class="mi">
    <a-descriptions :column="1" size="medium" bordered :label-style="{ width: '150px' }">
      <a-descriptions-item label="平台统一模型名"><span class="st-num">{{ model.model_code }}</span></a-descriptions-item>
      <a-descriptions-item v-if="model.aliases?.length" label="别名">
        <span class="st-num">{{ model.aliases.join('、') }}</span>
      </a-descriptions-item>
      <a-descriptions-item label="模型类型">{{ kindLabel(model.kind) }}<template v-if="isEmbedLike(model.kind)">（{{ kindBillingNote(model.kind) }}）</template></a-descriptions-item>
      <a-descriptions-item label="厂商 / 产地">{{ model.vendor }} · {{ ORIGIN_LABEL_FULL[model.origin] ?? model.origin }}</a-descriptions-item>
      <a-descriptions-item label="能力">{{ caps.length ? caps.join('、') : '—' }}</a-descriptions-item>
      <a-descriptions-item label="上下文长度">
        {{ model.context_length ? `${formatNumber(model.context_length)} tokens` : '—' }}
      </a-descriptions-item>
      <a-descriptions-item label="最大输出">
        {{ model.max_output_tokens ? `${formatNumber(model.max_output_tokens)} tokens` : '—' }}
      </a-descriptions-item>
      <a-descriptions-item label="支持的接口">
        <div class="mi__lines">
          <span v-if="model.interfaces.chat_completions"><code>/v1/chat/completions</code>（OpenAI 格式）</span>
          <span v-if="model.interfaces.messages">
            <code>/v1/messages</code>（Claude 格式）<template v-if="model.interfaces.messages_native_listings === 0">
              —— 当前没有 Anthropic 原生协议挂牌，由平台转换格式</template>
          </span>
          <!-- 对话模型都支持 /v1/responses（Codex 等）。这里只留一句，直通 / 转换规则、响应头与限制见接口文档；
               快速开始页与接入面板仍用 utils/apiExamples 的 RESPONSES_NOTE，不受影响 -->
          <span v-if="!isEmbedLike(model.kind) && model.interfaces.chat_completions">
            <code>/v1/responses</code>（OpenAI Responses API，Codex 用）<template v-if="(model.interfaces.responses_native_listings ?? 0) > 0">
              —— 有 {{ model.interfaces.responses_native_listings }} 个挂牌原生支持，请求原样直通，Codex 可直接使用</template><template v-else-if="model.interfaces.responses_native_listings === 0">
              —— 当前没有原生支持的挂牌，由平台转换格式，Codex 改文件等自定义工具用不了</template>，规则与限制见<router-link to="/docs/responses" class="mi__link">接口文档</router-link>
          </span>
          <!-- 向量、重排模型各只有一个接口 -->
          <span v-if="model.interfaces.embeddings"><code>/v1/embeddings</code>（OpenAI 格式，input 可为字符串或数组；不支持流式）</span>
          <span v-if="model.interfaces.rerank"><code>/v1/rerank</code>（query + documents，返回 results[].index / relevance_score；不支持流式）</span>
          <span v-if="!isEmbedLike(model.kind)"><code>/v1/messages/count_tokens</code> 由平台本地计数应答，不转发、不计费</span>
          <span><code>/v1/models</code> 列出可用模型</span>
        </div>
      </a-descriptions-item>
      <a-descriptions-item label="官方参考价">
        <div class="mi__lines">
          <span>
            输入 <UnitPrice :value="model.ref_price_in_micros_per_m" /> · 输出
            <template v-if="isEmbedLike(model.kind)">—（不计费）</template><UnitPrice v-else :value="model.ref_price_out_micros_per_m" />
          </span>
          <span>
            缓存读取 <UnitPrice :value="model.ref_price_cache_read_micros_per_m" /> · 缓存写入
            <UnitPrice :value="model.ref_price_cache_write_micros_per_m" />
          </span>
          <span class="mi__muted">
            <template v-if="refPriceBasis(model)">{{ refPriceBasis(model) }}</template
            ><template v-else>原币 {{ model.ref_currency }}<template v-if="model.ref_date"> · {{ model.ref_date }}</template
            ><template v-if="model.ref_source"> · {{ model.ref_source }}</template></template>。任何挂牌价都不会超过这个上限。
          </span>
        </div>
      </a-descriptions-item>
      <a-descriptions-item label="计费说明">
        <ul class="mi__ul">
          <li>请求失败且未返回任何内容时不计费；被平台拦截（余额不足、Key 失效、限流等）的请求不计费。流式中途断开时，已收到的部分照常计费。</li>
          <li>按实际命中挂牌的挂牌价计费，四项单价分别计（输入、输出、缓存读取、缓存写入），价格以请求开始时为准。</li>
          <!-- 默认只显示前两条，其余折叠 -->
          <li v-if="!billingOpen" class="mi__more"><a-link :hoverable="false" @click="billingOpen = true">展开全部计费说明</a-link></li>
          <template v-if="billingOpen">
          <li>上游未返回用量时，平台自动补录；无法补录的，请求结束约 15 分钟后按平台计数估算（{{ COUNT_METHOD[model.count_method] ?? model.count_method }}），用量明细标注「已计费·估算」。</li>
          <li v-if="model.meter_rebill">本模型已开启计量改判：上游用量比平台计数多出超过平台公示的容差（见<router-link to="/help/billing" class="mi__link">《计费细则》</router-link>）时，按平台计数计费，用量明细标注「已计费·按平台计数」。</li>
          <li v-else>本模型未开启计量改判：上游报的用量比平台计数多出超过容差时，照常按上游值计费，平台记录异常并据此降权或暂停挂牌。</li>
          <li>不支持缓存的挂牌，缓存读写按普通输入计价，报价表缓存列显示「—」。</li>
          <li>
            附加提示词：有的中转上游每次会固定注入一段提示词，平台验真实测其大小。「纯净计费」的挂牌由平台扣除这部分、只按你自己的 token 计费；
            「附加提示词由买家承担」的挂牌把它计入费用，报价表公示「每次 +N 输入 token / 约 ¥x」（{{ PER_REQUEST_NOTE }}），默认智能路由不选（可在「路由配置 › 高级设置」中允许，或指定挂牌）。
          </li>
          <li>各情形的计费方式与核对方法见<router-link to="/help/billing" class="mi__link">《计费细则》</router-link>。</li>
          </template>
        </ul>
      </a-descriptions-item>
      <!-- 公示备案号或上线编号（网信办 2026-01-09 公告）；没有的标「未公示备案号」 -->
      <a-descriptions-item label="备案号 / 上线编号">
        <template v-if="filingText(model.filing_no)">{{ filingText(model.filing_no) }}</template>
        <template v-else><a-tag size="small" color="orangered">{{ NO_FILING_LABEL }}</a-tag> <span class="mi__muted">{{ NO_FILING_HELP }}</span></template>
      </a-descriptions-item>
    </a-descriptions>
  </div>
</template>

<style scoped>
.mi__lines { display: flex; flex-direction: column; gap: 4px; }
.mi__link { color: var(--st-primary-fill); }
.mi__muted { font-size: 12px; color: var(--st-text-3); }
.mi__ul { margin: 0; padding-left: 18px; }
.mi__ul li { line-height: 22px; }
code { font-family: var(--st-mono); font-size: 12px; }
</style>
