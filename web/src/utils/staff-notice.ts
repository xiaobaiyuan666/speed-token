/**
 * 顶栏铃铛的通知展示（-11-25）。纯函数，不依赖 Vue 与接口，便于单测（tests/staff-notice.test.ts）。
 * 只改显示：后端标题、群机器人消息、跳转地址都不动，新旧通知一起生效。
 */

type NoticeLike = { kind: string; title: string; target?: string | null; read_at?: string | null }

/** 标题里与类型标签重复的前缀（按类型去掉，例如「[风控告警] 风控告警：…」→「[风控告警] …」） */
const DUP_PREFIX: Record<string, RegExp> = {
  alert: /^风控告警[：:]\s*/,
  ops_alert: /^运行告警[：:]\s*/,
  upstream: /^上游平台[：:]\s*/,
  overdue: /^已超期[：:]\s*/,
  new_todo: /^有新待办[：:]\s*/,
}

/** 凭证导出包备好的提醒：后端记作 new_todo，但不需要处理，标签显示为「提醒」（灰色） */
export function isReminder(n: NoticeLike): boolean {
  return n.kind === 'new_todo' && ((n.target ?? '').startsWith('/admin/accounting?tab=status') || /凭证导出包/.test(n.title))
}

/** 一条通知在铃铛里的标签、标签样式与标题 */
export function noticeDisplay(n: NoticeLike, labels: Record<string, string>): { label: string; tone: string; title: string } {
  if (isReminder(n)) return { label: '提醒', tone: 'reminder', title: n.title }
  const re = DUP_PREFIX[n.kind]
  const title = re ? n.title.replace(re, '') : n.title
  return { label: labels[n.kind] ?? '通知', tone: n.kind, title: title || n.title }
}

/** 铃铛角标是否用红色：只有「核对不平」未读时才用红色，其余用普通颜色 */
export function bellDanger(list: NoticeLike[]): boolean {
  return list.some((n) => n.kind === 'mismatch' && !n.read_at)
}
