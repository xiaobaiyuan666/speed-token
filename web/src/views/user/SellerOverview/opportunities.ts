import type { SellerOpportunity } from '@/api/console/sell-opportunities'

export const actionLabel: Record<SellerOpportunity['action'], string> = {
  add: '添加模型',
  draft: '继续定价',
  revise: '修改报价',
  relist: '重新上架',
  resume: '去恢复',
  reverify: '去验真',
  reprice: '调整价格',
  check_price: '核查价格',
}

export function opportunityTarget(item: SellerOpportunity, frozen: boolean) {
  if (frozen) return null
  const path = '/sell/assets/' + encodeURIComponent(item.asset_id)
  const id = item.listing_id
  switch (item.action) {
    case 'add':
    case 'draft':
    case 'revise':
    case 'relist':
      if ((item.action === 'add') !== !id) return null
      return { path: path + '/edit', query: { step: '2', source: 'opportunity', model: item.model_code, listing_id: id } }
    case 'resume':
    case 'reprice':
    case 'check_price':
    case 'reverify':
      if (!id) return null
      return { path, query: { listing_id: id, action: item.action === 'reverify' ? 'quality' : undefined } }
    default:
      return null
  }
}

type Draft = { model_code: string; upstream_model: string; locked?: boolean; listingId?: string; checked: boolean; autoChecked?: boolean }

// 只预选来源资产下的指定挂牌或检测结果，过期时不代选其他草稿，也不凭旧链接生成手填行。
export function focusOpportunity(rows: Draft[], model: string, listing?: string) {
  for (const row of rows) row.checked = false
  const index = rows.findIndex(row => model && row.model_code === model && !row.locked && row.upstream_model && row.listingId === listing)
  if (index < 0) return false
  const [row] = rows.splice(index, 1)
  Object.assign(row, { checked: true, autoChecked: true })
  rows.unshift(row)
  return true
}
