import test from 'node:test'
import assert from 'node:assert/strict'
import { reportChanged, todayBoard } from '../src/views/admin/Overview/trade-report.ts'
import type { AdminOverview, TradePage, TradeSeller } from '../src/api/admin/overview'

const week = {
  from: '2026-12-09', to: '2026-12-15', range: '7d',
  cards: { gross_micros: 12345, active_sellers: 2 }, today_cards: { gross_micros: 512, active_sellers: 1 },
} as AdminOverview

test('工作台今天的指标和明细都取报表最后一个北京时间自然日', () => {
  const board = todayBoard(week)!
  assert.equal(board.range, 'today')
  assert.equal(board.from, week.to)
  assert.equal(board.to, week.to)
  assert.equal(board.cards.gross_micros, 512)
  assert.equal(week.from, '2026-12-09')
  assert.equal(todayBoard({ ...week, today_cards: undefined }), null)
})

test('仅在同口径下提示报表变动，活跃卖家对比总人数，成交额对比全部页合计', () => {
  const page: TradePage<TradeSeller> = { items: [], page: 1, page_size: 1, total: 2, gross_micros: 12345 }
  assert.equal(reportChanged(week, 'gross', '', page), false)
  assert.equal(reportChanged(week, 'active', '', { ...page, gross_micros: null }), false)
  assert.equal(reportChanged(week, 'gross', '', { ...page, gross_micros: 12346 }), true)
  assert.equal(reportChanged(week, 'active', '', { ...page, total: 1 }), true)
  assert.equal(reportChanged(week, 'active', 'third', { ...page, total: 1 }), false)
  assert.equal(reportChanged(week, 'gross', 'self', { ...page, gross_micros: 512 }), false)
})
