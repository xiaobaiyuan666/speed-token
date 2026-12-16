import type { RecoveryLine, RecoveryReport, RecoveryStage } from '../../../api/admin/models'

export const stageNames = {
  cooling: '冷却中', trial: '验证中', due: '待验证', probation: '恢复观察',
} as const satisfies Record<RecoveryStage, string>

export function recoveryTotals(events: RecoveryReport['events']) {
  const { open = 0, limited = 0, trial_success = 0, trial_failed = 0, trial_released = 0, relapse = 0 } = events
  return {
    started: open + limited, limited, success: trial_success, completed: trial_success + trial_failed,
    released: trial_released, relapse,
  }
}

export function recoveryRows(items: RecoveryLine[], stage: RecoveryStage | 'all', query: string) {
  const q = query.trim().toLowerCase()
  return items.filter(row => (stage === 'all' || row.stage === stage) && (!q ||
    [row.model_code + '@' + row.short_code, row.listing_id, row.call_type].some(t => t.toLowerCase().includes(q))))
}

export function recoveryLink(row: RecoveryLine) {
  return { path: '/admin/reviews', query: { model: row.model_code, id: row.listing_id, tab: 'listed' } }
}
