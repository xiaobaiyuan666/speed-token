/**
 * 卖家回应争议后的成功提示。卖家同意退款但被转人工（开关关闭、买卖双方疑似关联）时，
 * 后端只记下意见（seller_offer.manual_reason），一分没退，不能说「退款已先退回」。
 */
export function replySuccessText(
  decision: string,
  nd: { status: string; seller_offer?: { manual_reason?: string | null } | null },
): string {
  if (decision === 'contest') return '已提交回应，等待平台裁决'
  if (nd.seller_offer?.manual_reason) return '已记录你的意见，由平台裁决'
  if (nd.status === 'full_refund') return '已同意全额退款，争议结案'
  return '已提交，退款已先退回'
}
