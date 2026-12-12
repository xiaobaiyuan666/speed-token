/**
 * 统一社会信用代码校验（GB 32100-2015：18 位、字符集不含 I、O、Z、S、V、末位校验码），与后端 server/internal/kyc/validate.go
 * ValidUSCC 同一算法、同一提示文案。实名表单（views/user/Account/validators.ts）与系统设置 › 基本信息共用。
 */
const USCC_CHARS = '0123456789ABCDEFGHJKLMNPQRTUWXY'
const USCC_W = [1, 3, 9, 27, 19, 26, 16, 17, 20, 29, 25, 13, 8, 24, 10, 30, 28]

export function usccProblem(raw: string): string | null {
  const code = raw.trim().toUpperCase()
  if (code.length !== 18) return '统一社会信用代码应为 18 位'
  for (const ch of code) if (!USCC_CHARS.includes(ch)) return '统一社会信用代码含非法字符'
  let s = 0
  for (let i = 0; i < 17; i++) s += USCC_CHARS.indexOf(code[i]) * USCC_W[i]
  const c = 31 - (s % 31)
  if (USCC_CHARS[c === 31 ? 0 : c] !== code[17]) return '统一社会信用代码校验位不对'
  return null
}
