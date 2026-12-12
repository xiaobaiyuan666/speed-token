/**
 * 交易与售后 › 调账记录（/admin/adjustments，原「用户 › 调账记录」页签，独立成菜单项）：
 * - 默认显示全部状态（一个人管理时调账提交即入账，默认筛「待复核」每次都是空表）；
 *   工作台「调账复核」链接带 ?status=pending，照常只看待复核。
 * - 操作列只在当前页有可复核的单（待复核且当前账号是超管）时显示，避免整列都是「—」。
 */
export function initialAdjStatus(status: string | undefined, known: readonly string[]): string {
  return status !== undefined && known.includes(status) ? status : ''
}

export function showAdjOps(rows: readonly { status: string }[], isSuper: boolean): boolean {
  return isSuper && rows.some((r) => r.status === 'pending')
}
