/** 请求级选择。待选状态不能生成模型名，也不能发起调用。 */
export const SORT_SUFFIXES = [
  { suffix: ':cheap', label: '低价优先' },
  { suffix: ':fast', label: '首字延迟优先' },
  { suffix: ':stable', label: '成功率优先' },
] as const
export type Priority = '' | (typeof SORT_SUFFIXES)[number]['suffix']
export type SupplyChoice =
  | { kind: 'platform'; priority: Priority }
  | { kind: 'pick' }
  | { kind: 'pin'; listing: string }

export function platform(priority?: unknown): SupplyChoice {
  return { kind: 'platform', priority: SORT_SUFFIXES.find((v) => v.suffix === priority)?.suffix ?? '' }
}

export function supplyChoice(q: { listing?: unknown; priority?: unknown; pick?: unknown }): SupplyChoice {
  if (q.listing !== undefined) {
    return typeof q.listing === 'string' && /^[a-z0-9]{6}$/.test(q.listing)
      ? { kind: 'pin', listing: q.listing }
      : { kind: 'pick' }
  }
  return q.pick === '1' ? { kind: 'pick' } : platform(q.priority)
}

export function supplyQuery(choice: SupplyChoice) {
  return {
    listing: choice.kind === 'pin' ? choice.listing : undefined,
    pick: choice.kind === 'pick' ? '1' : undefined,
    priority: choice.kind === 'platform' ? choice.priority || undefined : undefined,
  }
}

export function supplyModelName(model: string, choice: SupplyChoice): string {
  if (choice.kind === 'pick') return ''
  return choice.kind === 'pin' ? `${model}@${choice.listing}` : model + choice.priority
}

export function quoteIssue(choice: SupplyChoice, quotes: readonly { short_code: string; mine: boolean; can_buy: boolean }[]): string {
  if (choice.kind !== 'pin') {
    if (!quotes.length) return '这个模型暂无在售报价。'
    if (quotes.every(q => q.mine)) return '在售报价均为自己发布，请到卖家中心自测。'
    if (!quotes.some(q => q.can_buy && !q.mine)) return '当前没有可选报价。'
    return choice.kind === 'pick' ? '请在报价表中选用一条报价。' : ''
  }
  const q = quotes.find((row) => row.short_code === choice.listing)
  if (q?.mine) return '不能调用自己的报价。请在卖家中心自测，或另选报价。'
  if (!q?.can_buy) return `报价 ${choice.listing} 当前不可用，请重新选择。`
  return ''
}

/** 只替换示例中的 model 字段，避免模型名恰好出现在网址、Key 或其它代码里。 */
export function withPriority(example: string, model: string, priority: Priority): string {
  if (!priority) return example
  return example.replace(/("model"\s*:\s*|\bmodel\s*[:=]\s*|--model\s+)(["']?)([^"'\s,}]+)\2/g,
    (match, key, quote, value) => value === model ? key + quote + value + priority + quote : match)
}

/** 把手工输入或试用结果中的模型名还原为独立的模型和选择。 */
export function parseSupplyModel(param: string) {
  const value = param.trim()
  const split = value.lastIndexOf('@')
  if (split > 0 && /^[a-z0-9]{6}$/.test(value.slice(split + 1))) {
    return { model: value.slice(0, split), choice: supplyChoice({ listing: value.slice(split + 1) }) }
  }
  const priority = SORT_SUFFIXES.find((s) => value.endsWith(s.suffix))?.suffix
  return { model: priority ? value.slice(0, -priority.length) : value, choice: platform(priority) }
}

/** 按这次的模型和选择返回接入页。自动选择不会因为本次命中某个卖家而变成指定。 */
export function trialAccess(param: string, actualListing?: string) {
  const { model, choice } = parseSupplyModel(param)
  const selection = actualListing ? supplyChoice({ listing: actualListing }) : choice
  return { name: 'model-detail', params: { modelCode: model }, query: { ...supplyQuery(selection), buy: '1' } }
}
