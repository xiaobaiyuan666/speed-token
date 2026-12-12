// 对公入账批量复核的勾选记账：表格勾选会跨页保留，
// 所以按订单号记下勾选时看到的到账金额与订单金额，合计与「金额不一致」按全部已选的算，不只算当前页。
export interface OfflineSnap {
  arrived: number // 经办登记的到账金额（微元）
  amount: number // 订单金额（微元）
}

interface Row {
  order_no: string
  amount_micros: number | string
  confirm_payload?: { amount_micros?: number | string } | null
}

// syncSelection 按当前勾选的订单号更新快照：当前页有的行用最新数据，其他页的保留上次的快照，取消勾选的去掉。
// 没有快照又不在当前页的订单号（不该出现）直接丢掉，避免算不出金额。
export function syncSelection(prev: Map<string, OfflineSnap>, keys: string[], pageRows: Row[]): Map<string, OfflineSnap> {
  const page = new Map(pageRows.map((r) => [r.order_no, r]))
  const next = new Map<string, OfflineSnap>()
  for (const k of keys) {
    const r = page.get(k)
    if (r) next.set(k, { arrived: Number(r.confirm_payload?.amount_micros ?? -1), amount: Number(r.amount_micros) })
    else if (prev.has(k)) next.set(k, prev.get(k)!)
  }
  return next
}

export function selectionTotal(m: Map<string, OfflineSnap>): number {
  let n = 0
  for (const s of m.values()) n += Math.max(s.arrived, 0)
  return n
}

export function selectionMismatch(m: Map<string, OfflineSnap>): string[] {
  return [...m].filter(([, s]) => s.arrived !== s.amount).map(([k]) => k)
}
