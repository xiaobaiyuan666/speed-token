/**
 * 模型目录（CatalogTab.vue）每行的显示辅助：
 * - 上下文 / 输出上限、能力、计量方式、备案号四列不再单列，悬停模型名查看（detailLines）；
 * - 每行只留「编辑」与「更多」（验真基线、接入进度、停用 / 启用）；不可上架的模型另外显示醒目的「接入进度」（needsOnboarding）。
 * 纯函数，不依赖其他模块（只有类型导入），便于 node --test。
 */
import type { CatalogModel } from '../../../api/admin/models'

export const CAP_LABEL: Record<string, string> = { stream: '流式输出', tools: '工具调用', json_mode: 'JSON 输出', vision: '图片输入', messages_native: 'Anthropic 原生协议' }

type Row = Pick<CatalogModel, 'status' | 'listable' | 'baseline_version' | 'kind'>

/**
 * 启用中但还不能上架：已登记基线却不可上架，或向量、重排模型还没登记基线（对话模型未登记基线也可上架，首个挂牌上架时采集）。
 * 停用的模型是有意停用的，不算接入未完成。
 */
export function needsOnboarding(m: Row): boolean {
  if (m.status !== 'enabled') return false
  if (m.baseline_version) return !m.listable
  return m.kind !== 'chat' && !m.listable
}

const num = (v: number | null | undefined) => (v === null || v === undefined ? '—' : v.toLocaleString('en-US'))

/** 悬停模型名显示的详情（原上下文 / 输出上限、能力、计量方式、备案号四列，以及别名） */
export function detailLines(m: Pick<CatalogModel, 'aliases' | 'context_length' | 'max_output_tokens' | 'capabilities' | 'count_method' | 'tokenizer' | 'meter_rebill' | 'filing_no'>): { label: string; value: string }[] {
  const caps = Object.entries(m.capabilities ?? {})
    .filter(([, v]) => v)
    .map(([k]) => CAP_LABEL[k] ?? k)
  return [
    ...(m.aliases?.length ? [{ label: '别名', value: m.aliases.join('、') }] : []),
    { label: '上下文 / 输出上限', value: `${num(m.context_length)} / ${num(m.max_output_tokens)}` },
    { label: '能力', value: caps.join('、') || '—' },
    { label: '计量方式', value: `${m.count_method === 'tokenizer' ? `分词器 ${m.tokenizer ?? ''}`.trim() : '按比例估算'}；按平台计数计费：${m.meter_rebill ? '开' : '关'}` },
    { label: '备案号', value: m.filing_no || '—' },
  ]
}
