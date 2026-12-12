// 兑换码、邀请奖励、赠金拦截的纯函数。
// 与后端 server/internal/promo/code.go 同口径：16 位，字母表去掉易混的 0 O 1 I L，4 位一组短横线；兑换时不分大小写、忽略空格与短横线。

export const CODE_ALPHABET = 'ABCDEFGHJKMNPQRSTUVWXYZ23456789'
export const CODE_LEN = 16

/** 规范化：去掉空白与短横线并转大写；含其他字符或长度不对时返回空串。 */
export function normalizeCouponCode(s: string | null | undefined): string {
  if (!s) return ''
  let out = ''
  for (const ch of s.toUpperCase()) {
    if (ch === '-' || /\s/.test(ch)) continue
    if (!CODE_ALPHABET.includes(ch)) return ''
    out += ch
  }
  return out.length === CODE_LEN ? out : ''
}

/** 输入框边打边格式化：只留合法字符（最多 16 位），每 4 位插一个短横线。 */
export function formatCouponInput(s: string): string {
  let raw = ''
  for (const ch of s.toUpperCase()) {
    if (CODE_ALPHABET.includes(ch)) raw += ch
    if (raw.length >= CODE_LEN) break
  }
  return raw.replace(/(.{4})(?=.)/g, '$1-')
}

/** 管理端下载码表 CSV（带 BOM，Excel 直接打开不乱码）。 */
export function couponCsv(batchName: string, amountYuan: string, codes: readonly string[]): string {
  const esc = (v: string) => (/[",\n]/.test(v) ? `"${v.replace(/"/g, '""')}"` : v)
  const lines = ['兑换码,批次,金额（元）', ...codes.map((c) => [c, batchName, amountYuan].map(esc).join(','))]
  return '﻿' + lines.join('\r\n') + '\r\n'
}

/** 邀请链接：origin 不带结尾斜杠；path 由后端给（/register?invite=usr_xxx）。 */
export function inviteLink(origin: string, path: string): string {
  return origin.replace(/\/+$/, '') + (path.startsWith('/') ? path : '/' + path)
}

export const BATCH_STATE_LABEL: Record<string, string> = {
  running: '进行中',
  not_started: '未开始',
  ended: '已过期',
  exhausted: '已兑完',
  disabled: '已停用',
}

export const BATCH_STATE_COLOR: Record<string, string> = {
  running: 'green',
  not_started: 'arcoblue',
  ended: 'gray',
  exhausted: 'orange',
  disabled: 'red',
}

export const INVITE_STATUS_LABEL: Record<string, string> = {
  pending: '等待首次充值',
  rewarded: '已发放',
  skipped: '未发放',
}

/** 管理端：邀请奖励、兑换码被拦的原因。 */
export const PROMO_SKIP_LABEL: Record<string, string> = {
  disabled: '活动未开启',
  related: '关联账号',
  inviter_inactive: '邀请人账号不可用',
  invitee_inactive: '被邀请人账号不可用',
  inviter_daily: '邀请人当日次数已达上限',
  inviter_monthly: '邀请人当月次数已达上限',
  daily_total: '平台当日发放总额已达上限',
  inviter_unpaid: '邀请人未充值（仅发放被邀请人奖励）',
  not_new_user: '非新用户',
  unpaid: '未充值',
}

/** 赠金拦截命中（后端 acctgroup.GiftHit）的一句话说明。 */
export interface GiftHitLike {
  reason?: string
  score?: number
  evidence?: { signal: string; weight: number; detail?: string }[]
}

const HIT_LABEL: Record<string, string> = {
  same_group: '同一关联账户组',
  suspect: '疑似关联（待确认或已确认）',
  device: '同一设备',
  score: '弱信号得分',
}

export function giftHitText(h: GiftHitLike | null | undefined, signalName: (s: string) => string = (s) => s): string {
  if (!h || !h.reason) return '—'
  const head = HIT_LABEL[h.reason] ?? h.reason
  if (h.reason !== 'score' || !h.evidence?.length) return head
  const parts = h.evidence.map((e) => `${signalName(e.signal)} +${e.weight}${e.detail ? `（${e.detail}）` : ''}`)
  return `${head} ${h.score ?? 0}：${parts.join('，')}`
}
