/**
 * 在线支付的拉起方式。
 * - 微信支付只接了 Native 扫码：后端返回的 pay_url 是 code_url（weixin://wxpay/...），浏览器打不开，
 *   必须在弹窗里画成二维码让买家用手机微信扫，不再新开空白窗口。
 * - 支付宝电脑网站支付：pay_url 是收银台网页地址，照旧新窗口打开。
 * - 开发环境的模拟支付（mockpay）返回站内路径（/ 开头），两个渠道都按网页打开，打开即支付成功。
 * 本文件不引用 @/ 别名，便于 node --test 直接测试。
 */

export type PayMode = 'qr' | 'redirect' | 'none'

/** 按渠道与支付地址决定：画二维码、打开支付页，还是没有可用地址 */
export function payModeOf(channel: string | null | undefined, payUrl: string | null | undefined): PayMode {
  const url = (payUrl ?? '').trim()
  if (!url) return 'none'
  if (channel === 'wechat' && !url.startsWith('/')) return 'qr'
  return 'redirect'
}

/**
 * 下单时是否需要先同步开一个空白窗口（避免下单返回后 window.open 被拦截）。
 * 支付宝（网页收银台）总是需要；微信在生产是扫码，不开窗口。
 * 开发环境（dev=true，由调用方传入 Vite 的开发标记）微信走 mockpay 站内页面，也要先开窗口，
 * 否则 await 下单后再 window.open 会被当作弹窗拦截、「继续支付」也打不开；拿到的若是 code_url（开发环境接了真微信）再关掉。
 * 本文件不读取构建环境变量，便于 node --test 直接测试。
 */
export function needsPayWindow(channel: string | null | undefined, dev = false): boolean {
  if (channel === 'alipay') return true
  return channel === 'wechat' && dev
}
