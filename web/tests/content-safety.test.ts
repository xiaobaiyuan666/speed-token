// 内容安全的展示工具与告知文案同步。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import {
  CONTENT_BLOCKED_HINT,
  CONTENT_BLOCKED_LABEL,
  HIT_ACTION,
  HIT_STATUS,
  IMPORT_MAX_LINES,
  PLAYGROUND_BLOCKED_TEXT,
  PLAYGROUND_INPUT_BLOCKED_TEXT,
  WORD_CATEGORY,
  bjDate,
  playgroundBlockedText,
  bodyStatusText,
  guardModeHint,
  guardModeText,
  hitLabelText,
  hitLabelsText,
  importLineCount,
  importTextError,
  isContentBlocked,
  percentError,
  providerText,
  reviewFormError,
  viewStateText,
  yuanText,
} from '../src/utils/content-safety.ts'
import { AGREEMENT_SUMMARY, BODY_RETENTION_NOTE, CONTENT_SAFETY_CLAUSE, RELAY_PRIVACY_NOTICE_VERSION, RELAY_PRIVACY_TEXT } from '../src/utils/legal.ts'
import { ERROR_MESSAGES } from '../src/api/errors.ts'

const read = (p: string) => readFileSync(new URL(p, import.meta.url), 'utf8')

test('买家与卖家明细：content_blocked 显示「内容安全拦截」，悬停说明计费口径与复核入口', () => {
  assert.equal(CONTENT_BLOCKED_LABEL, '内容安全拦截')
  assert.ok(isContentBlocked('content_blocked'))
  assert.ok(!isContentBlocked('content_check_unavailable'))
  assert.ok(!isContentBlocked(null))
  for (const s of ['输入被拦截不计费', '按实际用量计费', '请求 ID']) assert.ok(CONTENT_BLOCKED_HINT.includes(s), s)
  assert.ok(ERROR_MESSAGES.content_blocked.startsWith(CONTENT_BLOCKED_LABEL))
})

test('正式术语：复核状态、处置、来源', () => {
  assert.deepEqual(Object.values(HIT_STATUS).map((x) => x.label), ['待复核', '确认违规', '误判'])
  assert.deepEqual(Object.values(HIT_ACTION), ['拒绝转发', '中断输出', '拦截响应'])
  assert.equal(providerText('keyword'), '平台词库')
  assert.equal(providerText('aliyun'), '阿里云 AI 安全护栏')
  assert.equal(providerText('x'), 'x')
})

test('词库分类与后端 keyword.CategoryLabels 一致；标签代码映射中文，未知原样', () => {
  const go = read('../../server/internal/platform/moderation/keyword/matcher.go')
  const m = go.match(/CatPolitics: "([^"]+)", CatPorn: "([^"]+)", CatViolence: "([^"]+)", CatContraband: "([^"]+)", CatFraud: "([^"]+)", CatOther: "([^"]+)"/)
  assert.ok(m, '没找到 CategoryLabels')
  assert.deepEqual(Object.values(WORD_CATEGORY), m!.slice(1))
  assert.equal(hitLabelText('contraband'), '违禁违法')
  assert.equal(hitLabelText('unknown_x'), 'unknown_x')
  assert.equal(hitLabelsText(['contraband', 'contraband_content']), '违禁违法')
  assert.equal(hitLabelsText([]), '—')
})

test('正文状态：已加密（清除日期按北京时间）/ 法律保全 / 已清除', () => {
  assert.equal(bjDate('2027-05-20T16:30:00Z'), '2027-05-21')
  const base = { body_available: true, body_purge_at: '2027-05-20T16:30:00Z', legal_hold: false }
  assert.equal(bodyStatusText(base), '已加密（6 个月后清除：2027-05-21）')
  assert.equal(bodyStatusText({ ...base, legal_hold: true, legal_hold_until: '2028-01-01T00:00:00Z' }), '已加密，法律保全中（2028-01-01 前不清除）')
  assert.equal(bodyStatusText({ ...base, body_available: false, body_purged_at: '2027-05-21T01:00:00Z' }), '已清除（2027-05-21）')
})

test('查看申请状态：已批准后区分可查看、已查看、已过期', () => {
  const now = Date.parse('2026-11-21T10:00:00Z')
  assert.equal(viewStateText({ status: 'pending' }, now), '待审批')
  assert.equal(viewStateText({ status: 'rejected' }, now), '已驳回')
  assert.equal(viewStateText({ status: 'approved', expires_at: '2026-11-21T10:30:00Z' }, now), '已批准，可查看一次')
  assert.equal(viewStateText({ status: 'approved', expires_at: '2026-11-21T09:30:00Z' }, now), '已过期')
  assert.equal(viewStateText({ status: 'approved', expires_at: '2026-11-21T10:30:00Z', viewed_at: '2026-11-21T09:59:00Z' }, now), '已查看')
})

test('复核表单：结论必选、备注必填 ≤500 字、快捷处置只在确认违规', () => {
  assert.equal(reviewFormError({ status: '', note: 'x', ops: [] }), '请选择复核结论')
  assert.equal(reviewFormError({ status: 'confirmed', note: '  ', ops: [] }), '请填写备注')
  assert.equal(reviewFormError({ status: 'confirmed', note: '字'.repeat(501), ops: [] }), '备注最多 500 字')
  assert.equal(reviewFormError({ status: 'false_positive', note: '误判', ops: ['disable_key'] }), '只有确认违规时才能选快捷处置')
  assert.equal(reviewFormError({ status: 'confirmed', note: '违规', ops: ['disable_key', 'disable_user'] }), '')
})

test('护栏模式：文案、未配置提示、抽检比例、估算费用', () => {
  assert.equal(guardModeText('off', 10), '关闭')
  assert.equal(guardModeText('sample', 15), '抽检 15%')
  assert.equal(guardModeText('always', 10), '全量')
  assert.equal(guardModeHint('sample', false, 7), '阿里云 AI 安全护栏未配置，当前仅使用平台敏感词库检查。')
  assert.ok(guardModeHint('off', true, 7).includes('仅使用平台敏感词库'))
  assert.ok(guardModeHint('sample', true, 7).includes('近 7 天'))
  assert.ok(!guardModeHint('sample', true, 0).includes('近 0 天'))
  assert.equal(percentError(10), '')
  for (const v of [0, 101, 2.5, null]) assert.ok(percentError(v as number), String(v))
  assert.equal(yuanText(1.5), '¥1.50')
  assert.equal(yuanText(undefined), '¥0.00')
})

test('词库导入预检：跳过空行与 # 注释，单次上限 5000 行', () => {
  assert.equal(importLineCount('a\n\n# 注释\nb,porn\r\n  \nc\t违禁违法'), 3)
  assert.equal(importTextError('\n# x\n'), '请至少填写一个词')
  assert.equal(importTextError('a'), '')
  assert.ok(importTextError(Array(IMPORT_MAX_LINES + 1).fill('a').join('\n')).includes('5000'))
})

test('隐私告知：提示条、协议摘要、隐私政策条款写明例外与受托方', () => {
  for (const t of [BODY_RETENTION_NOTE, RELAY_PRIVACY_TEXT]) {
    assert.ok(t.includes('平台不保存请求和响应正文'))
    assert.ok(t.includes('加密保存该次内容 6 个月'))
  }
  assert.ok(AGREEMENT_SUMMARY.register.some((s) => s.includes('内容安全检查') && s.includes('6 个月')))
  for (const s of ['阿里云', '内容安全服务商', 'HMAC', '6 个月', '不用于争议裁决']) assert.ok(CONTENT_SAFETY_CLAUSE.includes(s), s)
  // 迁移写入 agreement_clauses.content_safety 的文案与前端一致
  // （20261128000401 写入草稿，20261128000601 定稿：去掉「（待律师复核）」标记）
  const sql = read('../../server/migrations/archive/20261128000401_content_safety_privacy_clause.sql')
  assert.ok(sql.includes(`'${CONTENT_SAFETY_CLAUSE.replaceAll("'", "''")}（待律师复核）'`), '迁移里的条款文案与 CONTENT_SAFETY_CLAUSE 不一致')
  const final = read('../../server/migrations/archive/20261128000601_agreement_clauses_final.sql')
  assert.ok(final.includes(`to_jsonb('${CONTENT_SAFETY_CLAUSE.replaceAll("'", "''")}'::text)`), '定稿迁移里的条款文案与 CONTENT_SAFETY_CLAUSE 不一致')
  assert.ok(!CONTENT_SAFETY_CLAUSE.includes('待律师'))
  // 隐私政策必须引用该条款
  assert.match(read('../../server/internal/account/legal.go'), /AgreementPrivacy\):\s+\{"tax_reporting", "content_safety"\}/)
  // 开发种子的 relay_privacy 新版本与前端版本号、文案一致
  const seed = read('../../server/internal/app/devseed/seed.go')
  assert.ok(seed.includes(`'relay_privacy', '${RELAY_PRIVACY_NOTICE_VERSION}'`))
  assert.ok(seed.includes(RELAY_PRIVACY_TEXT))
})

test('旧口径「平台不保存请求和响应正文，但无法保证」不再出现在页面里', () => {
  const files = [
    '../src/views/user/Playground.vue',
    '../src/views/user/ApiKeys/KeyFormModal.vue',
    '../src/views/public/ModelDetail/QuickBuyPanel.vue',
    '../src/views/public/Hall/shared.ts',
    '../src/views/user/Usage/LogDetailDrawer.vue',
  ]
  for (const f of files) assert.ok(!read(f).includes('平台不保存请求和响应正文，'), f)
})

test('Playground 拦截提示按有没有收到输出区分输入命中与输出中途命中', () => {
  assert.equal(playgroundBlockedText(false), PLAYGROUND_INPUT_BLOCKED_TEXT)
  assert.match(PLAYGROUND_INPUT_BLOCKED_TEXT, /不计费/)
  assert.equal(playgroundBlockedText(true), PLAYGROUND_BLOCKED_TEXT)
})

test('前端代码里不内置真实违禁词作示例（词表由运营导入）', () => {
  const words = readFileSync(new URL('../src/views/admin/ContentSafety/WordsTab.vue', import.meta.url), 'utf8')
  assert.doesNotMatch(words, /法.?轮/)
})

test('用量明细先判内容安全拦截再判成功（输出命中计费、success 为真）', () => {
  const usage = readFileSync(new URL('../src/views/user/Usage.vue', import.meta.url), 'utf8')
  assert.ok(usage.indexOf('v-if="isContentBlocked(record.error_code)"') > 0)
  assert.ok(usage.indexOf('v-if="isContentBlocked(record.error_code)"') < usage.indexOf('v-else-if="record.success"'))
  const drawer = readFileSync(new URL('../src/views/user/Usage/LogDetailDrawer.vue', import.meta.url), 'utf8')
  assert.doesNotMatch(drawer, /!d\.success && isContentBlocked/)
})
