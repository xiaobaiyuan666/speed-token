// 工作台与上线准备：审核卡片按类型列件数、上架审核同一口径、待办区去重、
// 系统状态只列有问题的行、告警机器人在单管理员模式下可选、在售挂牌「查看」进在售页签。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { isSystemConfirming, partsText, summarizeTodos, todoCount, withoutListedApprovals } from '../src/utils/todo-view.ts'
import { hasProblem, statusRows, type ChannelState } from '../src/views/admin/Workbench/status.ts'
import { robotOptional, setupItems, setupProgress, type SetupInput } from '../src/utils/setup-check.ts'

const repo = join(dirname(fileURLToPath(import.meta.url)), '..', '..')
const read = (p: string) => readFileSync(join(repo, p), 'utf8')

/* ---------------- 审核卡片：按类型列件数 ---------------- */
test('审核卡片底部按类型列出件数，件数多的在前', () => {
  const s = summarizeTodos([
    { type: 'listing_reviews', label: '上架审核', count: 1, target: '/admin/reviews?tab=pending' },
    { type: 'catalog_gaps', label: '待收录模型', count: 3, target: '/admin/models?tab=gaps' },
    { type: 'kyc_reviews', label: '实名审核', count: 0, target: '/admin/kyc' },
    { type: 'disputes', label: '争议', count: 2, target: '/admin/disputes' },
  ])
  const review = s.find((c) => c.key === 'review')!
  assert.equal(review.count, 4)
  assert.equal(partsText(review.parts), '待收录模型 3 · 上架审核 1')
  assert.deepEqual(s.find((c) => c.key === 'funds')!.parts, [])
  // 没带中文名时回落到类型键，不会显示空白
  assert.equal(partsText(summarizeTodos([{ type: 'x_new', count: 2, target: '/' }])[0].parts), 'x_new 2')
})

/* ---------------- 上架审核与工作台同一口径 ---------------- */
test('系统确认中：转人工原因只有首个上架基线拟合中；角标读待办里的件数', () => {
  assert.equal(isSystemConfirming(['first_listing_fit_pending']), true)
  assert.equal(isSystemConfirming(['first_listing_fit_pending', 'risk_tag']), false)
  assert.equal(isSystemConfirming([]), false)
  assert.equal(isSystemConfirming(undefined), false)
  const items = [{ type: 'listing_reviews', count: 1 }, { type: 'catalog_gaps', count: 3 }]
  assert.equal(todoCount(items, 'listing_reviews'), 1)
  assert.equal(todoCount(items, 'kyc_reviews'), 0)
  // 后端待办同样排除只有这一个原因的单
  assert.match(read('server/internal/report/admin.go'), /'\["first_listing_fit_pending"\]'::jsonb/)
  // 待收录模型只计卖家申请的和近 7 天新出现的
  assert.match(read('server/internal/report/todos_seller_b3.go'), /g\.requested OR g\.first_seen_at >= \$1/)
  assert.match(read('server/internal/report/workbench.go'), /catalogGapTodoWindow = 7 \* 24 \* time\.Hour/)
})

/* ---------------- 待办区去重 ---------------- */
test('待审批表格已列全的类型不在上方分组重复；没列全的保留', () => {
  const todos = [
    { type: 'adjustment_reviews', count: 2 },
    { type: 'offline_recharge_review', count: 5 },
    { type: 'listing_reviews', count: 1 },
  ]
  const approvals = [{ type: 'adjustment_reviews' }, { type: 'adjustment_reviews' }, { type: 'offline_recharge_review' }]
  assert.deepEqual(withoutListedApprovals(todos, approvals).map((t) => t.type), ['offline_recharge_review', 'listing_reviews'])
  assert.equal(withoutListedApprovals(todos, []).length, 3)
})

test('工作台：问候行只保留今日自动处理；去掉系统自动处理记录页签与自动化开关按钮，旧地址跳到运行监控 › 处理记录；单页签不显示页签栏', () => {
  const src = read('web/src/views/admin/Workbench.vue')
  assert.match(src, /今日自动处理 <a-link class="wb__num" @click="open\('\/admin\/system-status\?tab=log'\)">/)
  assert.doesNotMatch(src, /待人工处理/)
  assert.doesNotMatch(src, /key="auto"/)
  assert.doesNotMatch(src, /系统自动处理记录">/)
  assert.doesNotMatch(src, /自动化开关/)
  assert.doesNotMatch(src, /tab=automation/)
  assert.match(src, /const AUTO_LOG = \{ path: '\/admin\/system-status', query: \{ tab: 'log' \} \}/)
  assert.match(src, /const leavingToLog = route\.query\.tab === 'auto'\s+if \(leavingToLog\) void router\.replace\(AUTO_LOG\)/)
  assert.match(src, /onBeforeRouteUpdate\(\(to\) => \(to\.query\.tab === 'auto' \? AUTO_LOG : true\)\)/, '工作台已打开时跟旧链接也要跳转')
  assert.match(src, /onMounted\(\(\) => \{\s+if \(leavingToLog\) return/, '要跳走时不发数据请求')
  assert.match(src, /v-if="statusLoading"[\s\S]*?读取中[\s\S]*?v-else-if="statusOK"/, '系统状态读取中不显示「各项运行正常」')
  assert.match(src, /const TABS = \['mine', 'waiting', 'approvals'\] as const/)
  assert.match(src, /'wb__tabs--bare': single/)
  assert.match(src, /withoutListedApprovals\(items\.value, approvals\.value\)/)
  assert.match(src, /partsText\(c\.parts\)/)
  // 运行监控确有这两个页签键
  assert.match(read('web/src/utils/admin-nav.ts'), /SYSTEM_STATUS_TABS = \['engine', 'overview', 'reviews', 'log'\]/)
})

/* ---------------- 系统状态只列有问题的行 ---------------- */
const chan = (code: string, title: string, text: string, tone: ChannelState['tone'], error = ''): ChannelState => ({ code, title, text, tone, error })

test('系统状态：全部正常只显示一行；异常写成「异常」，原说明进悬停提示；机器人未接入列「未启用」排最后', () => {
  const ok = statusRows({
    channels: [chan('sms', '短信', '后台配置生效中', 'green'), chan('email', '邮件', '未接入', 'gray'), chan('robots', '告警机器人', '后台配置生效中', 'green')],
    engineHealthy: true,
    reconcileBad: false,
  })
  assert.deepEqual(ok, [])
  assert.equal(hasProblem(ok), false)

  const rows = statusRows({
    channels: [chan('robots', '告警机器人', '未接入', 'gray'), chan('wechat_pay', '微信支付', '已打开但不可用', 'red', '证书不对'), chan('guard', 'AI 安全护栏', '未接入', 'gray')],
    engineHealthy: false,
    reconcileBad: true,
  })
  assert.deepEqual(rows.map((r) => [r.label, r.text]), [['微信支付', '异常'], ['调用服务', '异常'], ['对账', '异常'], ['告警机器人', '未启用']])
  assert.equal(rows[0].tip, '已打开但不可用：证书不对')
  assert.equal(rows[3].tone, 'gray')
  assert.equal(hasProblem(rows), true)

  const onlyRobot = statusRows({ channels: [chan('robots', '告警机器人', '未接入', 'gray')], engineHealthy: true, reconcileBad: false })
  assert.equal(onlyRobot.length, 1)
  assert.equal(hasProblem(onlyRobot), false, '机器人未启用是长期提示，不算问题')
  assert.deepEqual(statusRows({ channels: [], engineHealthy: undefined, reconcileBad: false }), [], '读取中不列')
  assert.equal(statusRows({ channels: [], engineHealthy: null, reconcileBad: false })[0].text, '未能读取')
  // 界面不出现开发用语
  for (const r of rows) assert.doesNotMatch(`${r.label}${r.text}${r.tip}`, /引擎|实例|环境变量|后台配置生效中/)
})

test('系统状态：渠道读取失败列「渠道 / 未能读取」并算作问题；机器人提示与标签同用「未启用」', () => {
  const failed = statusRows({ channels: [], channelsFailed: true, engineHealthy: true, reconcileBad: false })
  assert.deepEqual(failed.map((r) => [r.label, r.text]), [['渠道', '未能读取']])
  assert.equal(hasProblem(failed), true, '渠道没读到不能显示「各项运行正常」')
  assert.equal(hasProblem(statusRows({ channels: [], channelsFailed: false, engineHealthy: true, reconcileBad: false })), false)
  const robot = statusRows({ channels: [chan('robots', '告警机器人', '未接入', 'gray')], engineHealthy: true, reconcileBad: false })[0]
  assert.equal(robot.text, '未启用')
  assert.match(robot.tip, /^未启用时/)
})

/* ---------------- 上线准备 ---------------- */
const ch = (code: string, o: Partial<{ enabled: boolean; source: 'db' | 'env' | 'none'; error: string; has_enabled: boolean; values: Record<string, string> }> = {}) => ({
  code, enabled: false, source: 'none' as const, error: '', has_enabled: true, ...o,
})
const BASE: SetupInput = {
  settings: {
    operator_entity: { name: '江苏某某科技有限公司', uscc: '91320100MA1XXXXXXX', address: '南京市', phone: '025-1', email: '' },
    offline_payee: { name: '', bank: '工行', account: '123' },
    platform_invoice_info: { name: '江苏某某科技有限公司', tax_no: '91320100MA1XXXXXXX', address_phone: '南京 025', bank_account: '工行 123' },
  },
  channels: [
    ch('site', { has_enabled: false, values: { icp_no: '苏ICP备1号', vats_no: '苏B2-1' } }),
    ch('robots'),
    ch('sms', { source: 'env' }),
    ch('email', { enabled: true, source: 'db' }),
    ch('wechat_pay'), ch('alipay'), ch('guard'),
  ],
  enabledModels: 3,
  platformFeeInEffect: true,
  listedListings: 14,
  staff: [{ status: 'active', totp_bound: true, must_change_password: false }],
}

test('告警机器人：单管理员且短信、邮件都可用时为可选，上线准备可全部完成；多人管理或缺短信邮件时仍必做', () => {
  assert.equal(robotOptional(true, true, true), true)
  assert.equal(robotOptional(true, true, false), false)
  assert.equal(robotOptional(false, true, true), false)
  const single = setupItems({ ...BASE, singleAdmin: true })
  const robot = single.find((i) => i.key === 'robots')!
  assert.equal(robot.status, 'optional')
  assert.match(robot.note, /只进后台铃铛，并在邮件推送已开通时发送到告警接收邮箱，不推送到值班群；待办超期、核对不平、风控告警仍在后台铃铛与待办中提醒/)
  assert.equal(robot.to, '/admin/settings?tab=channels&channel=robots')
  assert.equal(setupProgress(single).complete, true)
  assert.equal(setupItems(BASE).find((i) => i.key === 'robots')!.status, 'todo', '不传按多人管理')
  const noEmail = setupItems({ ...BASE, singleAdmin: true, channels: BASE.channels!.map((c) => (c.code === 'email' ? ch('email') : c)) })
  assert.equal(noEmail.find((i) => i.key === 'robots')!.status, 'todo')
  // 前后端同口径
  const go = read('server/internal/admin/setup_status.go')
  assert.ok(go.includes(`"${robot.note}"`))
  assert.match(go, /setupRobotOptional\(approval\.SingleAdmin\(ctx, q\), ready\(chancfg\.SMS\), ready\(chancfg\.Email\)\)/)
  assert.match(read('web/src/stores/admin-setup.ts'), /singleAdmin: useAdminSessionStore\(\)\.singleAdmin/)
})

test('在售挂牌：已完成时「查看」进在售页签，未完成时进待审核', () => {
  assert.equal(setupItems(BASE).find((i) => i.key === 'listings')!.to, '/admin/reviews?tab=listed')
  assert.equal(setupItems({ ...BASE, listedListings: 0 }).find((i) => i.key === 'listings')!.to, '/admin/reviews?tab=pending')
  const go = read('server/internal/admin/setup_status.go')
  assert.ok(go.includes('"/admin/reviews?tab=listed"') && go.includes('"/admin/reviews?tab=pending"'))
})

test('工作台「待审批」表格抽成一个组件两处共用；单管理员下不显示「发起人」列', () => {
  const src = read('web/src/views/admin/Workbench.vue')
  assert.doesNotMatch(src, /<a-table /, '工作台里不再直接写审批表格')
  const uses = src.match(/<ApprovalsTable /g) ?? []
  assert.equal(uses.length, 2)
  assert.match(src, /<ApprovalsTable [^>]*:show-initiator="false"/, '单管理员那一处不显示发起人')
  const t = read('web/src/views/admin/Workbench/ApprovalsTable.vue')
  assert.match(t, /<a-table-column v-if="showInitiator" title="发起人"/)
  assert.match(t, /r\.initiator \|\| '系统'/)
})
