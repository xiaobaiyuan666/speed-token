/**
 * 调用示例与调用类型的纯逻辑（/v1/responses 与 Codex CLI）。
 * 快速开始页、模型详情的快捷购买面板、新建 Key 弹窗共用：按「语言 + 协议」挑后端 examples 里的哪一段。
 */
import type { QuickBuyExampleKey } from '@/api/console/hall'

/** 示例语言：curl / Python / TS 分 OpenAI、Claude 两种协议；Claude Code 只走 Claude 格式；Codex 与 Responses curl 只走 OpenAI 格式 */
export type ExampleLang = 'curl' | 'python' | 'typescript' | 'claude_code' | 'codex' | 'responses'
export type ExampleProtocol = 'openai' | 'anthropic'

/** 只属于某一种协议的语言：切协议时要换回 curl */
const langProtocol: Partial<Record<ExampleLang, ExampleProtocol>> = {
  claude_code: 'anthropic',
  codex: 'openai',
  responses: 'openai',
}

/** 该语言在这个协议下能不能选 */
export function langFits(lang: ExampleLang, protocol: ExampleProtocol): boolean {
  const p = langProtocol[lang]
  return !p || p === protocol
}

/** 后端 examples 里的键 */
export function exampleKeyOf(lang: ExampleLang, protocol: ExampleProtocol): QuickBuyExampleKey {
  switch (lang) {
    case 'claude_code':
      return 'claude_code'
    case 'codex':
      return 'codex'
    case 'responses':
      return 'curl_responses'
    default:
      return `${lang}_${protocol}` as QuickBuyExampleKey
  }
}

/** 选 Responses / Codex 示例时的说明（快速开始页与模型详情共用） */
export const RESPONSES_NOTE =
  '接口 /v1/responses（OpenAI Responses API，Codex CLI 只走它）。挂牌上游原生支持时直通；不支持时平台转成 chat/completions 再转回，' +
  '响应头带 X-ST-Protocol-Converted: 1，这时不支持 previous_response_id 等会话状态，请把完整上下文放进 input。' +
  '上游按次收费的内置工具（web_search、file_search、code_interpreter 等）一律不支持（费用无法计入账单）。'

/** 用量记录 call_type 英文码 → 接口路径（未知的按 chat） */
export function endpointOf(callType: string | null | undefined): string {
  switch (callType) {
    case 'messages':
      return '/v1/messages'
    case 'responses':
      return '/v1/responses'
    case 'embeddings':
      return '/v1/embeddings'
    case 'rerank':
      return '/v1/rerank'
    default:
      return '/v1/chat/completions'
  }
}
