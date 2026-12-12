/**
 * 模型目录「官方参考价」输入的辅助。参考价按折算汇率折成人民币后存，输入框前缀固定「¥」；
 * 选了外币标价时，在每项下面按汇率折回原币价提示（只用于对照厂商公布价，不参与提交）。
 */

/** 人民币参考价（元 / 百万 tokens 的输入串）按汇率折回原币价，如「≈ USD 3.0000」；人民币、未填或填错时返回空串 */
export function refOrigHint(yuan: string, currency: string, fxRate: string): string {
  const cur = currency.trim().toUpperCase()
  if (!cur || cur === 'CNY') return ''
  const v = yuan.trim()
  const fx = fxRate.trim()
  if (!/^\d+(\.\d+)?$/.test(v) || !/^\d+(\.\d+)?$/.test(fx)) return ''
  const rate = Number(fx)
  if (!(rate > 0)) return ''
  return `≈ ${cur} ${(Number(v) / rate).toFixed(4)}`
}
