// 微信使用 Native 扫码，pay_url 是 code_url，要在充值弹窗里画成二维码；支付宝照旧打开收银台。
// 覆盖范围说明：payMode.ts 的分支是行为测试；弹窗与钱包页只核对源码里的关键写法。
// 未覆盖（本项目前端测试没有 DOM 环境与组件挂载工具，未为此引入新依赖）：挂载 RechargeModal 后
// 「微信下单 → 出现二维码图片、不调用 window.open」「倒计时到期 → 订单已失效」的实际渲染，
// 这两项在上线清单第 4 项的真钱测试（就绪报告第 5 节步骤 6）里人工核对。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join } from 'node:path'
import { needsPayWindow, payModeOf } from '../src/views/user/Wallet/payMode.ts'

const repo = join(dirname(fileURLToPath(import.meta.url)), '..', '..')
const read = (p: string) => readFileSync(join(repo, p), 'utf8')

test('payModeOf：微信 code_url 画二维码，支付宝与站内模拟支付打开支付页，没有地址为 none', () => {
  assert.equal(payModeOf('wechat', 'weixin://wxpay/bizpayurl?pr=abc123'), 'qr')
  assert.equal(payModeOf('alipay', 'https://openapi.alipay.com/gateway.do?x=1'), 'redirect')
  assert.equal(payModeOf('wechat', '/mockpay/R2026'), 'redirect')
  assert.equal(payModeOf('alipay', '/mockpay/R2026'), 'redirect')
  assert.equal(payModeOf('wechat', ''), 'none')
  assert.equal(payModeOf('wechat', null), 'none')
  assert.equal(payModeOf('alipay', undefined), 'none')
})

test('needsPayWindow：生产只有支付宝在下单前预开窗口；开发环境微信走 mockpay 网页，也预开窗口', () => {
  assert.equal(needsPayWindow('alipay'), true)
  assert.equal(needsPayWindow('wechat'), false)
  assert.equal(needsPayWindow('offline'), false)
  assert.equal(needsPayWindow('alipay', false), true)
  assert.equal(needsPayWindow('wechat', false), false)
  assert.equal(needsPayWindow('wechat', true), true)
  assert.equal(needsPayWindow('offline', true), false)
  assert.equal(needsPayWindow(null, true), false)
  // payMode.ts 不引用 import.meta，开发标记由调用方传入
  assert.doesNotMatch(read('web/src/views/user/Wallet/payMode.ts'), /import\.meta/)
})

test('充值弹窗：微信走本地二维码（qrcode 库按需加载），有金额、扫码提示、倒计时，手机宽度提示换设备并可复制链接', () => {
  const src = read('web/src/views/user/Wallet/RechargeModal.vue')
  assert.match(src, /from '\.\/payMode'/)
  assert.match(src, /import\('qrcode'\)/)
  assert.match(src, /QRCode\.toDataURL\(/)
  assert.match(src, /v-if="payMode === 'qr'"/)
  assert.match(src, /请使用微信扫一扫完成支付/)
  assert.match(src, /alt="微信支付二维码"/)
  assert.match(src, /v-if="isMobile"/)
  assert.match(src, /<CopyText :text="order\.pay_url \?\? ''" \/>/)
  assert.match(src, /remainText/)
  assert.match(src, /重新下单/)
  assert.match(src, /if \(needsPayWindow\(channel\.value, import\.meta\.env\.DEV\)\) win = window\.open\('', '_blank'\)/)
  // 「已在新窗口打开」只给网页支付；没有支付地址的订单单独提示，微信写明二维码获取失败
  assert.match(src, /<template v-else-if="payMode === 'redirect'">/)
  assert.match(src, /支付二维码暂时获取失败，请稍后点「我已完成支付」或取消后重新下单/)
  // 二维码图片按边框内区 198px 显示，不裁掉留白
  assert.match(src, /\.rc__qr--code img \{[^}]*width: 198px; height: 198px;/)
  assert.doesNotMatch(src, /if \(channel\.value !== 'offline'\) win = window\.open/)
  // 二维码只在浏览器本地生成，不调外部二维码服务
  assert.doesNotMatch(src, /api\.qrserver|chart\.googleapis|qr\.\w+\.com/)
})

test('钱包页「继续支付」：只给支付宝预开窗口，微信在弹窗里扫码', () => {
  const src = read('web/src/views/user/Wallet.vue')
  assert.match(src, /needsPayWindow\(o\.channel, import\.meta\.env\.DEV\) \? window\.open\('', '_blank'\) : null/)
  assert.match(src, /payModeOf\(fresh\.channel, fresh\.pay_url\) === 'redirect'/)
})

test('qrcode 与 @types/qrcode 锁定精确版本', () => {
  const pkg = JSON.parse(read('web/package.json'))
  assert.match(pkg.dependencies.qrcode, /^\d+\.\d+\.\d+$/)
  assert.match(pkg.devDependencies['@types/qrcode'], /^\d+\.\d+\.\d+$/)
  const lock = read('web/pnpm-lock.yaml')
  assert.ok(lock.includes(`qrcode@${pkg.dependencies.qrcode}:`), 'pnpm-lock.yaml 应含 package.json 锁定的 qrcode 版本')
  assert.ok(lock.includes(`'@types/qrcode@${pkg.devDependencies['@types/qrcode']}':`), 'pnpm-lock.yaml 应含 @types/qrcode 锁定版本')
})
