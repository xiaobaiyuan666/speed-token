// 自营挂牌值守、模型页「允许附加提示词的挂牌」、自营近 7 天毛利——按源码核对，防止回退
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { join, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'
import { lastVerifyText, pausedForText, retestStateText, yuanText } from '../src/views/admin/UpstreamPlatforms/view.ts'

const repo = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p: string) => readFileSync(join(repo, p), 'utf8')

test('上游平台页：暂停区（?focus=paused）带重新验真、解除暂停；每个挂牌近 7 天毛利', () => {
  const s = read('src/views/admin/UpstreamPlatforms.vue')
  assert.match(s, /id="up-paused"/)
  assert.match(s, /route\.query\.focus === 'paused' \? 'up-paused'/)
  assert.match(s, /triggerVerification\(\{ listing_id: id, scope: 'full'/)
  assert.match(s, /unpauseListing\(unpauseID\.value, \{ reason \}\)/)
  assert.match(s, /近 7 天毛利（估算）/)
  assert.match(read('src/api/admin/upstream.ts'), /paused: SelfOpPausedItem\[\]/)
})

test('待办「自营挂牌暂停」：标签、分类、员工通知名称一致', () => {
  assert.match(read('src/api/admin/overview.ts'), /selfop_paused: '自营挂牌暂停'/)
  assert.match(read('src/utils/todo-view.ts'), /selfop_paused: 'alert'/)
  assert.match(read('../server/internal/report/staffnotify.go'), /"selfop_paused": +"自营挂牌暂停"/)
})

test('暂停区文字：已暂停多久、自动重测状态、最近验真、金额', () => {
  const now = Date.parse('2026-11-30T12:00:00Z')
  assert.equal(pausedForText('2026-11-30T11:25:00Z', now), '35 分钟')
  assert.equal(pausedForText('2026-11-30T08:00:00Z', now), '4 小时')
  assert.equal(pausedForText('2026-11-27T07:00:00Z', now), '3 天 5 小时')
  const base = {
    listing_id: 'lst_x', model_code: 'm', platform_name: 'p', group_name: 'g', pause_reason: 'unavailable', paused_by: 4,
    paused_at: '2026-11-30T08:00:00Z', pause_note: null, retest_attempts: 2, retest_next_at: null, retest_human_reason: null,
    last_verdict: 2, last_error: 'ttft_exceeded', last_finished_at: null, last_running: false,
  }
  const fmt = (s: string) => s.slice(11, 16)
  assert.equal(retestStateText(base, fmt), '已停止自动重测（已试 2 次），需手动重新验真')
  assert.equal(retestStateText({ ...base, retest_next_at: '2026-11-30T14:00:00Z' }, fmt), '自动重测第 3 次，14:00 进行')
  assert.equal(retestStateText({ ...base, retest_human_reason: '买家承担' }, fmt), '已转人工：买家承担')
  assert.equal(lastVerifyText(base), '未通过：首字超时')
  assert.equal(lastVerifyText({ ...base, last_verdict: null }), '暂停后还没有验真')
  assert.equal(yuanText(-700_000), '-¥0.70')
  assert.equal(yuanText(null), '—')
})

test('模型详情：只有买家承担挂牌且未允许时，价格卡直接给「允许附加提示词的挂牌」按钮，确认后重读面板', () => {
  const s = read('src/views/public/ModelDetail.vue')
  assert.match(s, /panelRange\.value\?\.cause === 'overhead'/)
  assert.match(s, /putRouting\(\{ allow_overhead: true \}/)
  assert.match(s, /:key="panelKey"/)
  assert.match(s, />允许附加提示词的挂牌</)
})
