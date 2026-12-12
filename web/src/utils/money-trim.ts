/**
 * 精确金额的显示规则：6 位小数的元字符串去掉末尾多余的 0，至少保留 2 位小数。
 * 「1.000000」→「1.00」，「1.234500」→「1.2345」，「0.000123」不变。纯函数，utils/format.ts 的 microToYuanTrim 用它。
 */
export function trimYuanDigits(s: string): string {
  return s.replace(/(\.\d{2}\d*?)0+$/, '$1')
}
