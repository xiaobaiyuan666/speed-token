/**
 * 「我的审批」的快捷处理：只是调用各业务原有的审批接口，不另造审批引擎；后端仍按四眼规则再校验。
 * 驳回一律要填原因（各接口的驳回意见必填或建议填）。其余类型只给「打开」，进原页面处理。
 */
import { reviewAdjustment, reviewSettingChange } from '@/api/admin/users'
import { reviewConfirmOffline } from '@/api/admin/recharge'
import { approveSettlementRequest, rejectSettlementRequest } from '@/api/admin/settlements'
import type { QuickKind } from '@/api/admin/workbench'

const silent = { silent: true }

export async function quickApprove(kind: QuickKind, id: string): Promise<void> {
  switch (kind) {
    case 'adjustment':
      await reviewAdjustment(id, { decision: 'approve' }, silent)
      return
    case 'offline_recharge':
      await reviewConfirmOffline(id, { decision: 'approve' }, silent)
      return
    case 'settlement':
      await approveSettlementRequest(id, {}, silent)
      return
    case 'setting':
      await reviewSettingChange(id, { approve: true }, silent)
      return
  }
}

export async function quickReject(kind: QuickKind, id: string, reason: string): Promise<void> {
  switch (kind) {
    case 'adjustment':
      await reviewAdjustment(id, { decision: 'reject', note: reason }, silent)
      return
    case 'offline_recharge':
      await reviewConfirmOffline(id, { decision: 'reject', note: reason }, silent)
      return
    case 'settlement':
      await rejectSettlementRequest(id, { reason }, silent)
      return
    case 'setting':
      await reviewSettingChange(id, { approve: false, opinion: reason }, silent)
      return
  }
}
