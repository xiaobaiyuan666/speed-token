// 原报价超预算或不可比时，优先提示另一家可覆盖整批的报价。附加费上限也要在预算内。
export function budgetAlternative<T extends { quote: { listing_id: string }; total: bigint; upper: bigint | null }>(
  rows: T[], original: string, otherSellers: Set<string>, limit: bigint | null,
) {
  if (limit === null) return
  const prior = rows.find(r => r.quote.listing_id === original)
  if (prior && (prior.upper ?? prior.total) <= limit) return
  let best: T | undefined
  for (const row of rows) {
    if (row === prior || !otherSellers.has(row.quote.listing_id) || (row.upper ?? row.total) > limit) continue
    if (!best || row.total < best.total) best = row
  }
  return best
}
