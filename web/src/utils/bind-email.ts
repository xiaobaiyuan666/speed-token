/**
 * 只用手机号注册的买家收不到站外的余额提醒（短信通知未接入），往往等调用返回 402 才发现欠费。
 * 首次充值到账后提示绑定邮箱：余额预警、Key 额度用尽可另发邮件。每个账号只主动弹一次（本浏览器记住），钱包页另有常驻提示条。
 */

const KEY = (uid: string) => `st:bind-email-prompted:${uid}`

/** 账号没有绑定邮箱 */
export function lacksEmail(account: { email?: string | null } | null | undefined): boolean {
  return !!account && !(account.email ?? '').trim()
}

/** 充值到账后是否弹「绑定邮箱」提示：没绑邮箱且本浏览器没为这个账号弹过 */
export function shouldPromptBindEmail(account: { id?: string; email?: string | null } | null | undefined, storage: Pick<Storage, 'getItem'> | null): boolean {
  if (!account?.id || !lacksEmail(account)) return false
  try {
    return storage?.getItem(KEY(account.id)) !== '1'
  } catch {
    return true
  }
}

/** 记下已为这个账号弹过 */
export function markBindEmailPrompted(uid: string, storage: Pick<Storage, 'setItem'> | null) {
  try {
    storage?.setItem(KEY(uid), '1')
  } catch {
    /* 隐私模式等写不进去：下次再弹一次，无害 */
  }
}

export const BIND_EMAIL_TITLE = '绑定邮箱，接收余额预警'
export const BIND_EMAIL_TEXT = '当前账号只绑定了手机号，余额预警、Key 额度用尽只发站内信。绑定邮箱并在通知设置中开启邮件后，余额不足时会另发邮件提醒，避免调用因欠费中断。'
/** 去绑定：账号 › 基本资料 */
export const BIND_EMAIL_TARGET = { path: '/account', query: { tab: 'profile' } }
