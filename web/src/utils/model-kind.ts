/**
 * 模型类型（/v1/embeddings、/v1/rerank）。
 * 目录 models_catalog.kind：chat 对话 / embedding 向量 / rerank 重排。纯函数，web/tests/model-kind.test.ts 覆盖。
 */

export type ModelKind = 'chat' | 'embedding' | 'rerank'

export const MODEL_KINDS: ModelKind[] = ['chat', 'embedding', 'rerank']

const LABEL: Record<ModelKind, string> = { chat: '对话', embedding: '向量', rerank: '重排' }

/** 中文名；未知或缺省按对话 */
export function kindLabel(kind?: string | null): string {
  return LABEL[normKind(kind)]
}

/** 缺省（旧接口没有 kind 字段）按对话 */
export function normKind(kind?: string | null): ModelKind {
  return kind === 'embedding' || kind === 'rerank' ? kind : 'chat'
}

/** 向量、重排：只按输入 token 计费，没有输出价 */
export function isEmbedLike(kind?: string | null): boolean {
  return normKind(kind) !== 'chat'
}

/** Arco a-tag 颜色：对话不打标签（返回空串），向量 / 重排各一种颜色 */
export function kindTagColor(kind?: string | null): string {
  const k = normKind(kind)
  return k === 'embedding' ? 'cyan' : k === 'rerank' ? 'purple' : ''
}

/** 该类型模型能调的接口路径 */
export function kindEndpoints(kind?: string | null): string[] {
  const k = normKind(kind)
  if (k === 'embedding') return ['/v1/embeddings']
  if (k === 'rerank') return ['/v1/rerank']
  return ['/v1/chat/completions', '/v1/messages', '/v1/responses']
}

/** 计费说明（挂牌、模型详情用） */
export function kindBillingNote(kind?: string | null): string {
  const k = normKind(kind)
  if (k === 'embedding') return '向量模型只按输入 token 计费（只用输入价，输出不计费）'
  if (k === 'rerank') return '重排模型只按输入 token（query + 全部 documents）计费，只用输入价'
  return ''
}

export type ExampleLang = 'curl' | 'python' | 'typescript'

/** 向量 / 重排模型的示例键（后端 market.EmbedExamples 的键名）；对话模型返回 null */
export function embedExampleKey(kind: string | null | undefined, lang: ExampleLang): string | null {
  const k = normKind(kind)
  if (k === 'chat') return null
  return `${lang}_${k === 'embedding' ? 'embeddings' : 'rerank'}`
}

/** 向量 / 重排模型挂牌提交的价格：输出价固定 0（后端也会忽略输出价） */
export function embedPriceOut(kind: string | null | undefined, out: number): number {
  return isEmbedLike(kind) ? 0 : out
}

/** 只看输入价的挂牌价格校验（向量、重排）：hint 只取用到的字段，便于单测 */
export interface InputOnlyHint {
  cap: { price_in_micros_per_m: number }
  floor: { price_in_micros_per_m: number }
  market_min_composite_micros_per_m: number | null
  composite_weights?: { in: number; out: number }
}

function yuan4(v: number): string {
  const s = (v / 1_000_000).toFixed(4).replace(/0+$/, '')
  return s.endsWith('.') ? s + '00' : s.split('.')[1].length < 2 ? s + '0' : s
}

/** 同 sell-utils.checkPrice 的口径，只校验输入价；综合单价按输出价 0 算 */
export function checkInputOnlyPrice(hint: InputOnlyHint | null | undefined, pin: number | null): { error?: string; warn?: string; lowest?: boolean } {
  if (pin === null) return { error: '请填写输入价（最多 4 位小数）' }
  if (pin <= 0) return { error: '价格不能为 0' }
  if (!hint) return {}
  if (pin > hint.cap.price_in_micros_per_m) return { error: `不得高于限价上限（输入 ${yuan4(hint.cap.price_in_micros_per_m)}）` }
  const r: { warn?: string; lowest?: boolean } = {}
  if (pin < hint.floor.price_in_micros_per_m) r.warn = '低于限价下限：将转人工审核并提高抽检频率'
  const w = hint.composite_weights ?? { in: 3, out: 1 }
  const comp = Math.floor((w.in * pin) / (w.in + w.out || 1))
  if (hint.market_min_composite_micros_per_m === null || comp < hint.market_min_composite_micros_per_m) r.lowest = true
  return r
}
