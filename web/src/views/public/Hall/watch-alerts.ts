import type { WatchAlertSettings } from '@/api/console/hall'

export function validWatchAlerts(s: WatchAlertSettings | null | undefined): s is WatchAlertSettings {
  return !!s && typeof s.supply_enabled === 'boolean' && typeof s.drop_enabled === 'boolean' &&
    Number.isInteger(s.drop_percent) && s.drop_percent >= 1 && s.drop_percent <= 100
}

// 未改动时不提交。关闭降价提醒保留上次保存的门槛，未完成的输入不影响单独关闭。
export function watchAlertChange(
  saved: WatchAlertSettings | null, supply: boolean, drop: boolean, percent: string,
): { error: string; settings: WatchAlertSettings | null } {
  if (!saved) return { error: '', settings: null }
  const raw = percent.trim()
  const threshold = drop ? Number(raw) : saved.drop_percent
  const value = { supply_enabled: supply, drop_enabled: drop, drop_percent: threshold }
  if (drop && (!/^\d+$/.test(raw) || !validWatchAlerts(value))) {
    return { error: '降幅请填 1 到 100 的整数', settings: null }
  }
  const changed = supply !== saved.supply_enabled || drop !== saved.drop_enabled || threshold !== saved.drop_percent
  return { error: '', settings: changed ? value : null }
}
