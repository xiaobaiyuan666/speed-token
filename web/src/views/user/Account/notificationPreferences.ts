import type { NotifyItem } from '@/api/console/account'

type Choice = Pick<NotifyItem, 'email' | 'sms'>
type Row = Pick<NotifyItem, 'event' | 'sms_available'> & Choice
export type SavedPreferences = Record<string, Choice>

export function notificationSnapshot(items: Row[]): SavedPreferences {
  return Object.fromEntries(items.map(({ event, email, sms }) => [event, { email, sms }]))
}

// 已订阅的模板停用后，保留取消开关直到保存成功。
export function showSMS(items: Row[], saved: SavedPreferences) {
  return items.some((i) => i.sms_available || i.sms || saved[i.event]?.sms)
}

// 一次保存只发送用户改过的渠道，避免另一设备的退订被旧页面覆盖。
export function notificationChanges(items: Row[], saved: SavedPreferences) {
  return items.flatMap(({ event, email, sms }) => {
    const prev = saved[event]
    if (!prev || (prev.email === email && prev.sms === sms)) return []
    return [{ event, ...(prev.email !== email && { email }), ...(prev.sms !== sms && { sms }) }]
  })
}
