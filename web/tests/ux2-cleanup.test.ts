import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { selfProfitFoot, selfProfitTip, selfProfitValue } from '../src/views/admin/Overview/self-profit.ts'

const root = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p: string) => readFileSync(join(root, p), 'utf8')

test('风控事件：地址栏 user 只认 usr_ 开头，非法值不改变落点页签', () => {
  const r = read('src/views/admin/Risk.vue')
  assert.match(r, /const explicitFilter = qUser !== '' \|\| \['status', 'human', 'rule_code'\]/)
  assert.match(read('src/components/UserPicker.vue'), /if \(q\.startsWith\('usr_'\)\) emit\('update:modelValue', q\)/)
})

test('市场视图与手机卡片的按钮统一为「接入」', () => {
  const h = read('src/views/public/Hall.vue')
  assert.ok(!/>买入</.test(h) && !h.includes("'买入'"), 'Hall.vue 不应再有「买入」按钮')
})

test('钱包：未绑邮箱提示在充值余额为 0、欠费或设有预警线时也显示', () => {
  const w = read('src/views/user/Wallet.vue')
  assert.match(w, /<a-alert v-if="emailTipShown"/)
  assert.match(w, /w\.cash_micros !== 0 \|\| w\.debt_micros > 0 \|\| w\.alert_threshold_micros !== null/)
})

test('顶栏：帮助下拉可点击打开；卖家中心欠费时显示红色「已欠费」', () => {
  const t = read('src/layouts/ConsoleTopbar.vue')
  assert.match(t, /<a-dropdown :trigger="\['hover', 'click'\]" position="bl" @select="onHelp">/)
  assert.match(t, /v-if="money\.kind === 'income' && session\.inArrears" class="st-balance is-debt"/)
})

test('路由偏好：单独路由的 Key 数按页取全量', () => {
  const r = read('src/views/user/Routing.vue')
  assert.match(r, /listKeys\(\{ page, page_size: 100 \}/)
  assert.match(r, /seen >= r\.total/)
})

test('成本与同步页签的「定价方式」与「挂牌与价格」同一判定', () => {
  const p = read('src/views/user/AssetDetail/UpstreamCostPanel.vue')
  assert.match(p, /pricingMode\(\{/)
  assert.match(p, /\{\{ modeOf\(l\)\.label \}\}/)
  assert.match(read('src/views/user/AssetDetail.vue'), /<UpstreamCostPanel [^>]*:rules="rules" :sync-mode="syncMode"/)
})

test('定价方式弹窗：跟随开着时按真实状态选中，改手动关闭跟随前确认', () => {
  const m = read('src/views/user/AssetDetail/PricingModeModal.vue')
  assert.match(m, /form\.mode = !r\?\.enabled && isPlatform\.value && props\.follow \? 'upstream' : current\.value\.key/)
  assert.match(m, /if \(willTurnOffFollow\.value && !\(await confirmTurnOffFollow\(\)\)\) return false/)
})

test('用量页模型选项：失败可重试', () => {
  const u = read('src/views/user/Usage.vue')
  assert.match(u, /case 'model':\s*\n\s*\/\/[^\n]*\n\s*try \{/)
})

test('Arco 注册注释指向实际测试文件', () => {
  assert.match(read('src/plugins/arco-registry.ts'), /tests\/perf-ux2\.test\.ts/)
  assert.ok(!read('src/plugins/arco-registry.ts').includes('arco-registry.test.ts'))
})

test('简洁视图「对比」不用 visibility:hidden，触屏始终显示', () => {
  const h = read('src/views/public/Hall.vue')
  assert.ok(!/\.hall__cmp--hover \{[^}]*visibility: hidden/.test(h))
  assert.match(h, /@media \(hover: none\) \{ \.hall__cmp--hover \{ opacity: 1; \} \}/)
})

test('服务状态手机卡片指标名写全「首字延迟」', () => {
  const s = read('src/views/public/Status.vue')
  assert.ok(!/data-label="(24 小时|7 天)首字"/.test(s))
  assert.match(s, /data-label="24 小时首字延迟"/)
  assert.match(s, /data-label="7 天首字延迟"/)
})

test('手机卡片「只看自选」为空时提示到模型详情页加星标', () => {
  const h = read('src/views/public/Hall.vue')
  assert.match(h, /:description="f\.watch \? watchEmptyTextMobile : '请调整筛选条件'"/)
  assert.match(h, /在模型详情页标题旁点击星标添加/)
})

test('管理端 robots.txt 带静态页安全头', () => {
  const tpl = read('../deploy/prod/nginx/templates/speedtoken.conf.template')
  assert.match(tpl, /location = \/robots\.txt \{\s*\n\s*include \/etc\/nginx\/snippets\/headers-static\.conf;/)
})

test('自营毛利：区分未知成本与按采购单核算的成本；没有平台默认服务费率另提示', () => {
  const yuan = (v: number) => `¥${(v / 1e6).toFixed(2)}`
  const c = {
    third_party_gross_micros: 0, self_gross_micros: 1_000_000, self_costed_gross_micros: 0, self_cost_micros: 0,
    self_profit_micros: 0, self_margin_ppm: null, self_cost_unknown_gross_micros: 1_000_000,
    self_cost_unknown_by_reason: { not_upstream: 600_000, po_item: 400_000 },
  }
  assert.equal(selfProfitValue(c), null)
  assert.equal(selfProfitFoot(c), '部分成本未知，采购另计')
  const tip = selfProfitTip(c, yuan)
  assert.match(tip, /自营成交额 ¥0\.60 的挂牌成本未知（挂牌不属于上游平台 ¥0\.60）/)
  assert.match(tip, /平台采购成交额 ¥0\.40，采购成本按实际调用入账/)
  assert.doesNotMatch(tip, /成本都未知/)
  assert.doesNotMatch(tip, /服务费率/)
  assert.match(selfProfitTip({ ...c, self_no_fee_rule: true }, yuan), /没有生效的平台默认服务费率/)
  // 没有分列时列出全部可能原因
  assert.match(selfProfitTip({ ...c, self_cost_unknown_by_reason: null }, yuan), /挂牌不属于上游平台、平台采购挂牌、模型没有成本基准价/)
  // 成本已知时照旧显示金额
  assert.equal(selfProfitValue({ ...c, self_costed_gross_micros: 500_000, self_profit_micros: 100_000 }), 100_000)
  assert.match(read('src/views/admin/Overview/StatCards.vue'), /value: selfProfitValue\(c\)/)
})

test('自营挂牌的可信报告不显示「对报告申诉」；上游平台概况亏损暂停单独一张卡', () => {
  assert.match(read('src/views/public/TrustReport.vue'), /v-if="rep\?\.mine && !rep\.self_operated" @click="goAppeal"/)
  const u = read('src/views/admin/UpstreamPlatforms.vue')
  assert.match(u, /:class="\{ 'up-bad': data\.status\.low_balance \}"/)
  assert.match(u, /st-stat-card__label">亏损暂停</)
})
