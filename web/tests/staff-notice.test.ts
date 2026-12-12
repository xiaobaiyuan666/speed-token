// 顶栏铃铛的标签与标题去重、凭证包提醒、角标颜色；风控规则中文名补齐。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { bellDanger, isReminder, noticeDisplay } from '../src/utils/staff-notice.ts'

const LABELS = { new_todo: '新待办', overdue: '已超期', mismatch: '核对不平', reviewed: '复核结果', alert: '风控告警' }

test('标题去掉与类型标签重复的前缀', () => {
  assert.deepEqual(noticeDisplay({ kind: 'alert', title: '风控告警：在售挂牌检测未通过 · 3 个挂牌' }, LABELS), {
    label: '风控告警', tone: 'alert', title: '在售挂牌检测未通过 · 3 个挂牌',
  })
  assert.equal(noticeDisplay({ kind: 'overdue', title: '已超期：上架审核' }, LABELS).title, '上架审核')
  assert.equal(noticeDisplay({ kind: 'new_todo', title: '有新待办：实名审核', target: '/admin/kyc' }, LABELS).title, '实名审核')
  // 旧通知（英文冒号）一样去掉
  assert.equal(noticeDisplay({ kind: 'alert', title: '风控告警:verification_failed_listed' }, LABELS).title, 'verification_failed_listed')
  // 不是同类的前缀不动
  assert.equal(noticeDisplay({ kind: 'reviewed', title: '你发起的调账单已通过' }, LABELS).title, '你发起的调账单已通过')
  assert.equal(noticeDisplay({ kind: 'mismatch', title: '每日核对不平' }, LABELS).title, '每日核对不平')
  // 只有前缀时保留原标题
  assert.equal(noticeDisplay({ kind: 'alert', title: '风控告警：' }, LABELS).title, '风控告警：')
})

test('运行告警（Alertmanager 经 api 写入铃铛）显示为「运行告警」并去掉重复前缀', () => {
  const labels = { ...LABELS, ops_alert: '运行告警' }
  assert.deepEqual(noticeDisplay({ kind: 'ops_alert', title: '运行告警：数据盘剩余不足 10%', target: '/admin/system-status' }, labels), {
    label: '运行告警', tone: 'ops_alert', title: '数据盘剩余不足 10%',
  })
})

test('凭证导出包提醒显示为「提醒」', () => {
  const pkg = { kind: 'new_todo', title: '2026-10 凭证导出包已备好', target: '/admin/accounting?tab=status' }
  assert.equal(isReminder(pkg), true)
  assert.deepEqual(noticeDisplay(pkg, LABELS), { label: '提醒', tone: 'reminder', title: '2026-10 凭证导出包已备好' })
  assert.equal(isReminder({ kind: 'new_todo', title: '2026-10 凭证导出包已重新备好', target: null }), true)
  assert.equal(isReminder({ kind: 'new_todo', title: '有新待办：上架审核', target: '/admin/reviews' }), false)
})

test('角标只在「核对不平」未读时用红色', () => {
  assert.equal(bellDanger([{ kind: 'new_todo', title: 'x' }, { kind: 'alert', title: 'y' }, { kind: 'overdue', title: 'z' }]), false)
  assert.equal(bellDanger([{ kind: 'mismatch', title: 'x', read_at: '2026-11-25T00:00:00Z' }]), false)
  assert.equal(bellDanger([{ kind: 'alert', title: 'y' }, { kind: 'mismatch', title: 'x', read_at: null }]), true)
})

// 风控规则中文名（views/admin/admin2/helpers.ts RISK_RULE）与后端 ruleSummary 的一致性由后端
// server/internal/risk/rulenames_test.go 校验（helpers.ts 依赖界面组件库，不在这里直接引入）。
