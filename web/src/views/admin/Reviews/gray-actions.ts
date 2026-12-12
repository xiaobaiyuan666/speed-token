/**
 * 上架审核里灰区与通过 / 驳回按钮的口径：
 * - 「放行灰区并上架」只在灰区是唯一阻碍时可用（后端 gray_decidable）；卖出能力无效等其他原因挡着时按钮置灰、显示真正原因。
 * - 驳回时只有选了「模型一致性不符」才同时登记灰区「不予放行」；价格、联系方式等原因驳回，灰区报告保持待裁决。
 */
export interface GrayInput {
  grayPending: boolean
  grayDecidable?: boolean
  canApprove?: boolean
  reasons: string[]
}

export interface GrayActions {
  /** 「通过」按钮可点 */
  approveEnabled: boolean
  /** 通过时同时放行灰区（按钮文案「放行灰区并上架」） */
  decideGrayOnApprove: boolean
  /** 驳回时同时登记灰区不予放行 */
  decideGrayOnReject: boolean
}

export function grayActions(x: GrayInput): GrayActions {
  const decideGrayOnApprove = x.grayPending && !!x.grayDecidable
  return {
    approveEnabled: !!x.canApprove || decideGrayOnApprove,
    decideGrayOnApprove,
    decideGrayOnReject: x.grayPending && x.reasons.includes('model_identity'),
  }
}
