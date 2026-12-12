/** 表单校验（与 server/internal/kyc/validate.go 一致：身份证 18 位校验位、统一社会信用代码校验位、姓名、邮箱） */

type Cb = (error?: string) => void

const ID_W = [7, 9, 10, 5, 8, 4, 2, 1, 6, 3, 7, 9, 10, 5, 8, 4, 2]
const ID_C = '10X98765432'

export function residentIdProblem(raw: string): string | null {
  const id = raw.trim().toUpperCase()
  if (id.length !== 18) return '身份证号应为 18 位'
  if (!/^\d{17}[\dX]$/.test(id)) return '身份证号格式不对'
  const y = +id.slice(6, 10)
  const m = +id.slice(10, 12)
  const d = +id.slice(12, 14)
  const birth = new Date(y, m - 1, d)
  if (birth.getFullYear() !== y || birth.getMonth() !== m - 1 || birth.getDate() !== d || birth > new Date() || y < 1900) {
    return '身份证号中的出生日期不对'
  }
  let s = 0
  for (let i = 0; i < 17; i++) s += +id[i] * ID_W[i]
  if (ID_C[s % 11] !== id[17]) return '身份证号校验位不对'
  return null
}

export { usccProblem } from '@/utils/uscc'

export function personNameProblem(raw: string, label = '姓名'): string | null {
  const s = raw.trim()
  const n = [...s].length
  if (n < 2 || n > 30) return `${label} 2–30 字`
  if (!/^[\p{Script=Han}A-Za-z·•.\s]+$/u.test(s)) return `${label}只能包含汉字、字母和间隔号`
  return null
}

export function orgNameProblem(raw: string): string | null {
  const n = [...raw.trim()].length
  if (n < 2 || n > 100) return '企业名称 2–100 字'
  return null
}

export const EMAIL_RE = /^[^\s@]+@[^\s@]+\.[^\s@]{2,}$/

/** 展示名：2–12 字，不含联系方式（后端 account.ValidNickname 的正则更严，最终以后端为准） */
export function nicknameProblem(raw: string): string | null {
  const s = raw.trim()
  const n = [...s].length
  if (n < 2 || n > 12) return '展示名 2–12 字'
  if (/\d[\d\s-]{4,}\d|@|https?:|www\.|微信|电话|手机|qq|vx|wx|tg/i.test(s)) return '展示名不能包含联系方式'
  return null
}

export const rule = (fn: (v: string) => string | null, requiredMsg: string) => ({
  validator: (v: string | undefined, cb: Cb) => (!v || !v.trim() ? cb(requiredMsg) : cb(fn(v) ?? undefined)),
})
