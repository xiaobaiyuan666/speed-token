/**
 * 风控事件处理抽屉的一键处置操作。
 * 选了处置操作后结论由操作决定（不再显示「确认 / 排除」单选），处理说明按操作预填，可以修改；
 * 只登记结论（不选操作）时仍由管理员选择结论、填写说明。提交接口与必填校验不变。
 */
export type QuickOp = 'unpause' | 'delist' | 'pause' | 'disable_key'
export type RiskConclusion = 'confirmed' | 'dismissed'

export const QUICK_OP: Record<QuickOp, { label: string; status: RiskConclusion; tip: string; note: string }> = {
  delist: { label: '维持暂停并下架', status: 'confirmed', tip: '下架该挂牌，卖家需重新提交上架', note: '经核查情况属实，维持暂停并下架该挂牌，卖家需重新提交上架。' },
  unpause: { label: '解除暂停', status: 'dismissed', tip: '恢复挂牌在售（卖家自行暂停或采购单暂停的除外）', note: '经核查为误报，解除暂停，恢复该挂牌在售。' },
  pause: { label: '暂停该挂牌', status: 'confirmed', tip: '暂停该挂牌，仅平台可解除', note: '经核查情况属实，暂停该挂牌，待处理完毕后由平台解除。' },
  disable_key: { label: '停用该 Key', status: 'confirmed', tip: '停用该 API Key 并通知买家，买家可自行重新启用', note: '经核查情况属实，停用该 API Key 并通知买家。' },
}

export const CONCLUSION_TEXT: Record<RiskConclusion, string> = { confirmed: '确认（属实）', dismissed: '排除（误报）' }

/**
 * 切换处置操作后的结论与处理说明：
 * - 选了操作：结论取该操作的结论；说明为空或仍是上一个操作的预填文字时换成新操作的预填文字，已改写的保留；
 * - 改回「只登记结论」：结论保持原选择；说明仍是预填文字时清空。
 */
export function pickQuickOp(
  prev: { op: QuickOp | ''; status: RiskConclusion; note: string },
  op: QuickOp | '',
): { op: QuickOp | ''; status: RiskConclusion; note: string } {
  const untouched = !prev.note.trim() || (prev.op !== '' && prev.note === QUICK_OP[prev.op].note)
  if (!op) return { op, status: prev.status, note: untouched ? '' : prev.note }
  return { op, status: QUICK_OP[op].status, note: untouched ? QUICK_OP[op].note : prev.note }
}
