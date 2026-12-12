/**
 * 工作台右栏「系统状态」的行（纯函数，不依赖 Vue 与接口，便于 node --test：tests/workbench-home.test.ts）。
 * 只列有问题的行；全部正常时页面显示一行「各项运行正常」。状态统一写成「正常 / 异常 / 未启用」，原来的状态说明放进悬停提示。
 * 告警机器人未启用时仍列一行「未启用」（灰色），作为长期提示，排在最后；它在上线准备里是可选项（单管理员且短信、邮件可用时）。
 * 其他渠道「未启用」属于正常状态（可选的渠道可以不开），不列出；完整配置见「系统设置 › 渠道」。
 */

export type StatusTone = 'green' | 'red' | 'gray'

export interface StatusRow {
  key: string
  label: string
  /** 正常 / 异常 / 未启用 / 未能读取 */
  text: string
  tone: StatusTone
  /** 悬停提示：原来的状态说明与错误原因 */
  tip: string
}

/** 渠道状态（由 utils/channels.ts 的 channelStatus 算出的文字与颜色，加上错误原因） */
export interface ChannelState {
  code: string
  title: string
  /** channelStatus 的文字（后台配置生效中 / 已打开但不可用 / 使用服务器环境变量 / 未接入 / 已保存即生效） */
  text: string
  tone: 'green' | 'red' | 'blue' | 'gray'
  error?: string
}

export interface StatusInput {
  /** 渠道（只有超管读得到；读不到时为空数组） */
  channels: ChannelState[]
  /** 渠道读取失败（只对超管有意义）：列一行「渠道 / 未能读取」，不能当作全部正常 */
  channelsFailed?: boolean
  /** 调用服务是否正常；null = 没读到；undefined = 还在读取（不列） */
  engineHealthy: boolean | null | undefined
  /** 有核对不平待处理 */
  reconcileBad: boolean
  /**
   * 上游平台概况（GET A/upstream-platforms/summary，只有超管读得到）：undefined = 不适用或读取中（不列）；null = 没读到；
   * 平台自己没有上游平台时不列；余额低于提醒线、读取上游倍率失败、成本高于净收入已暂停时列「异常」（待确认项走待办，不在这里）
   */
  upstream?: { platforms: number; low_balance: number; sync_failed: number; loss_paused: number } | null
}

/** 上游平台概况里有问题的项（余额不足、读取失败、亏损暂停）合成一句话；没有问题返回空串。待确认项走待办，不算在这里 */
export function statusProblems(s: { low_balance: number; sync_failed: number; loss_paused: number }): string {
  const parts: string[] = []
  if (s.low_balance > 0) parts.push(`余额低于提醒线 ${s.low_balance} 个平台`)
  if (s.sync_failed > 0) parts.push(`读取上游倍率失败 ${s.sync_failed} 个分组`)
  if (s.loss_paused > 0) parts.push(`成本高于净收入已暂停 ${s.loss_paused} 个挂牌`)
  return parts.join('；')
}

export function statusRows(input: StatusInput): StatusRow[] {
  const bad: StatusRow[] = []
  const hints: StatusRow[] = []
  for (const c of input.channels) {
    if (c.tone === 'red') {
      bad.push({ key: c.code, label: c.title, text: '异常', tone: 'red', tip: [c.text, c.error].filter(Boolean).join('：') })
    } else if (c.code === 'robots' && c.tone === 'gray') {
      hints.push({
        key: c.code,
        label: c.title,
        text: '未启用',
        tone: 'gray',
        tip: '未启用时，服务器运行告警只进后台铃铛，并在邮件推送已开通时发送到告警接收邮箱，不推送到值班群；待办超期、核对不平、风控告警仍在后台铃铛与待办中提醒。',
      })
    }
  }
  if (input.channelsFailed) bad.push({ key: 'channels', label: '渠道', text: '未能读取', tone: 'gray', tip: '渠道状态暂时没有读到，请稍后刷新或到「系统设置 › 渠道」查看。' })
  if (input.engineHealthy === false) bad.push({ key: 'engine', label: '调用服务', text: '异常', tone: 'red', tip: '买家调用的转发服务出现异常，详见「运行监控 › 运行与对账」。' })
  else if (input.engineHealthy === null) bad.push({ key: 'engine', label: '调用服务', text: '未能读取', tone: 'gray', tip: '调用服务的状态暂时没有读到，请稍后刷新。' })
  if (input.upstream === null) bad.push({ key: 'upstream', label: '上游平台', text: '未能读取', tone: 'gray', tip: '上游平台的状态暂时没有读到，请稍后刷新或到「模型与运营 › 上游平台」查看。' })
  else if (input.upstream && input.upstream.platforms > 0) {
    const p = statusProblems(input.upstream)
    if (p) bad.push({ key: 'upstream', label: '上游平台', text: '异常', tone: 'red', tip: `${p}。详见「模型与运营 › 上游平台」。` })
  }
  if (input.reconcileBad) bad.push({ key: 'reconcile', label: '对账', text: '异常', tone: 'red', tip: '有核对不平待处理，详见待办列表或「运行监控 › 运行与对账」。' })
  return [...bad, ...hints]
}

/** 有没有真正的问题（不含「未启用」这类长期提示）；没有时页面显示「各项运行正常」 */
export const hasProblem = (rows: StatusRow[]): boolean => rows.some((r) => r.tone === 'red' || r.text === '未能读取')
