import type { Workload } from '../../public/ModelDetail/quoteEstimate'

// 只承接公开报价表的手动试算。地址中仅保留本标签页的引用，草稿和挂牌数据不含试算量。
interface MarketTrial {
  id: string
  model: string
  owner: string
  usage: Workload
}

const key = 'st-market-trial'
let memory: MarketTrial | null = null

function quantities(value: Workload): Workload | null {
  const { input, output, read, write, calls, batch } = value
  if (![input, output, read, write, calls].every(n => Number.isSafeInteger(n) && n >= 0)) return null
  if (!input || !calls || read + write > input || (batch && (output || read || write))) return null
  return { input, output, read, write, calls, batch: !!batch }
}

function save(trial: MarketTrial) {
  memory = trial
  try {
    sessionStorage.setItem(key, JSON.stringify(trial))
  } catch { /* 禁用存储时，仅在当前页面的跳转中可用 */ }
}

export function saveMarketTrial(model: string, owner: string, value: Workload): string | undefined {
  const usage = quantities(value)
  if (!model || !usage) return
  const id = Date.now().toString(36)
  save({ id, model, owner, usage })
  return id
}

/** 访客登录后第一次恢复时归入当前账号；切换模型、账号或普通上架入口均不自动回填。 */
export function readMarketTrial(query: { model?: unknown; trial?: unknown }, owner: string): MarketTrial | null {
  if (!owner || typeof query.model !== 'string' || typeof query.trial !== 'string' || !query.trial) return null
  let trial = memory
  if (!trial) {
    try {
      trial = JSON.parse(sessionStorage.getItem(key) ?? 'null') as MarketTrial | null
    } catch { return null }
  }
  if (!trial?.usage || trial.id !== query.trial || trial.model !== query.model || (trial.owner && owner !== trial.owner)) return null
  const usage = quantities(trial.usage)
  if (!usage) return null
  const current = { id: trial.id, model: trial.model, usage, owner }
  if (!trial.owner) save(current)
  return current
}
