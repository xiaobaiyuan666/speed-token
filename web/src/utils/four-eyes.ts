/**
 * 单管理员模式下的界面文案切换：开着时同一名管理员自己发起、自己复核，
 * 界面不出现「另一人 / 第二人 / 双人复核」这类与事实不符的说法；关掉后恢复多人（四眼）写法。
 * 纯函数，不依赖 store，便于 node --test；页面里用 views/admin/admin2/helpers.ts 的 fourEyesText（读会话开关）。
 */
export function pickFourEyes(singleAdmin: boolean, multi: string, single: string): string {
  return singleAdmin ? single : multi
}

/** 顶栏账号名：单管理员模式显示「管理员 · 姓名」，多人模式显示「角色-姓名」（没有显示名时用登录名） */
export function staffTitle(singleAdmin: boolean, s: { display_name?: string; username?: string } | null | undefined, roleLabel: string): string {
  const name = s?.display_name || s?.username || ''
  if (singleAdmin) return name ? `管理员 · ${name}` : '管理员'
  return s?.display_name || `${roleLabel}-${s?.username ?? ''}`
}
