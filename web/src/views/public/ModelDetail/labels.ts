/** 用的展示文案 */

/** models_catalog.capabilities 的键 → 能力标签 */
export const CAPABILITY_LABEL: Record<string, string> = {
  tools: '工具调用',
  vision: '视觉',
  stream: '流式',
  cache: '缓存',
  json: 'JSON 输出',
  json_mode: 'JSON 输出',
  reasoning: '推理',
  thinking: '思考',
  messages_native: 'Claude 原生协议',
}

export const ORIGIN_LABEL_FULL: Record<string, string> = { domestic: '境内模型', overseas: '境外模型' }

/** 上下文长度：200000 →「200K」 */
export function shortTokens(n: number | null | undefined): string {
  if (!n) return '—'
  if (n >= 1_000_000) return `${+(n / 1_000_000).toFixed(1)}M`
  if (n >= 1000) return `${+(n / 1000).toFixed(0)}K`
  return String(n)
}
