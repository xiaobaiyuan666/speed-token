/**
 * 共用的小工具（只给 auth 页面组用）：手机号、密码校验，验证码倒计时，表单错误文案。
 */
import { onBeforeUnmount, ref } from 'vue'
import { getSmsStatus, sendCode, type CodePurpose } from '@/api/auth'
import { ERROR_MESSAGES, isApiError } from '@/api/errors'

/** 后端没接短信时的错误码与提示 */
export const SMS_UNAVAILABLE_CODE = 'sms_unavailable'
export const SMS_UNAVAILABLE_TEXT = ERROR_MESSAGES[SMS_UNAVAILABLE_CODE]

export const PHONE_RE = /^1[3-9]\d{9}$/

/** 去空格、去 +86 前缀（与后端 auth.NormalizePhone 一致） */
export function normPhone(s: string): string {
  return s.replace(/\s+/g, '').replace(/^\+?86(?=1\d{10}$)/, '')
}

/** 密码规则与后端 account.ValidPassword 一致：8–64 位，字母、数字、符号至少两类，不含空格 */
export function passwordProblem(pw: string): string | null {
  const n = [...pw].length
  if (n < 8 || n > 64) return '密码长度为 8–64 位'
  if (/\s/.test(pw)) return '密码不能包含空格'
  let kinds = 0
  if (/\p{L}/u.test(pw)) kinds++
  if (/\d/.test(pw)) kinds++
  if (/[^\p{L}\d\s]/u.test(pw)) kinds++
  if (kinds < 2) return '密码至少包含字母、数字、符号中的两类'
  return null
}

export const PASSWORD_HINT = '8–64 位，字母、数字、符号至少两类'

type Validator = (value: string | undefined, cb: (error?: string) => void) => void

export const phoneRule = { validator: ((v, cb) => (!v ? cb('请输入手机号') : PHONE_RE.test(normPhone(v)) ? cb() : cb('手机号格式不正确'))) as Validator }
export const passwordRule = { validator: ((v, cb) => (!v ? cb('请设置密码') : cb(passwordProblem(v) ?? undefined))) as Validator }
/** 选填密码（注册页）：不填通过，填了按同样规则校验 */
export const optionalPasswordRule = { validator: ((v, cb) => (!v ? cb() : cb(passwordProblem(v) ?? undefined))) as Validator }
export const codeRule = { validator: ((v, cb) => (!v ? cb('请输入验证码') : /^\d{4,8}$/.test(v.trim()) ? cb() : cb('验证码应为 4–8 位数字'))) as Validator }

const CJK = /[一-鿿]/

/**
 * 表单错误文案：后端 4xx 的 message 已是给用户看的中文（不放上游原文、内部地址），
 * 比 errors.ts 的通用映射（如 invalid_request「请求参数有误」）更具体，优先用它；5xx、网络错误用通用映射。
 */
export function errMsg(e: unknown, fallback = '操作失败，请稍后再试'): string {
  if (isApiError(e)) {
    if (e.status >= 400 && e.status < 500 && e.serverMessage && CJK.test(e.serverMessage)) return e.serverMessage
    return e.message || fallback
  }
  return fallback
}

/** 错误体里的 next（register / login / kyc / seller_agreement） */
export function errNext(e: unknown): string | undefined {
  return isApiError(e) ? (e.body?.next as string | undefined) : undefined
}

/**
 * 获取验证码 + 60 秒倒计时。
 * 创建时查一次 GET /api/auth/sms-status；短信没开通时 available = false（页面据此提示、禁用「获取验证码」），
 * 发码遇到 503 sms_unavailable 也置为 false。查询失败按可用处理（以发码结果为准）。
 */
export function useSmsCode(purpose: CodePurpose) {
  const left = ref(0)
  const sending = ref(false)
  const available = ref(true)
  void getSmsStatus()
    .then((r) => {
      if (r && r.available === false) available.value = false
    })
    .catch(() => {})
  let timer: ReturnType<typeof setInterval> | null = null

  function start(sec: number) {
    left.value = sec
    if (timer) clearInterval(timer)
    timer = setInterval(() => {
      left.value -= 1
      if (left.value <= 0 && timer) {
        clearInterval(timer)
        timer = null
      }
    }, 1000)
  }

  /** 成功返回 true；失败抛出（调用方显示错误） */
  async function send(phone: string): Promise<boolean> {
    if (left.value > 0 || sending.value) return false
    sending.value = true
    try {
      const r = await sendCode({ phone: normPhone(phone), purpose }, { silent: true })
      start(r?.resend_after || 60)
      return true
    } catch (e) {
      if (isApiError(e) && e.code === SMS_UNAVAILABLE_CODE) available.value = false
      throw e
    } finally {
      sending.value = false
    }
  }

  onBeforeUnmount(() => timer && clearInterval(timer))
  return { left, sending, send, available }
}

export { afterRegisterTarget } from './target'
