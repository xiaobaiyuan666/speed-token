/** 只在服务端明确要求验证时弹窗。验证码仅保留在当前请求中。 */
export const VERIFICATION_HEADER = 'X-ST-Verification-Code'
export type VerificationPurpose = 'verify_key' | 'verify_email'

const keyPaths = new Set(['/api/console/buy/keys', '/api/console/hall/quick-buy/key', '/api/console/playground/key'])

export function verificationPurpose(method: string, url: string, next?: string): VerificationPurpose | undefined {
  const path = url.split('?')[0]
  if (method === 'POST' && next === 'verify_key' && keyPaths.has(path)) return next
  if (method === 'PATCH' && next === 'verify_email' && path === '/api/console/account') return next
}

export interface VerificationDialog {
  purpose: VerificationPurpose
  submit: (code: string) => Promise<string>
  cancel: () => void
}

let render: ((dialog: VerificationDialog | null) => void) | null = null
let active: VerificationDialog | null = null

export function setVerificationDialog(fn: typeof render) {
  active?.cancel()
  render = fn
}

/** 保持原表单等待。仅验证码有误时留在弹窗内重试，业务错误交回原页面。 */
export function verifyDevice<T>(purpose: VerificationPurpose, retry: (code: string) => Promise<T>, signal?: AbortSignal): Promise<T | undefined> {
  if (!render || active || signal?.aborted) return Promise.resolve(undefined)
  const show = render
  return new Promise((resolve, reject) => {
    let busy = false
    const close = () => {
      signal?.removeEventListener('abort', dialog.cancel)
      active = null
      show(null)
    }
    const dialog: VerificationDialog = {
      purpose,
      cancel() {
        if (busy || active !== dialog) return
        close()
        resolve(undefined)
      },
      async submit(code) {
        if (busy || active !== dialog) return ''
        busy = true
        try {
          const result = await retry(code)
          close()
          resolve(result)
        } catch (e) {
          const err = e as { body?: { next?: string }; message?: string }
          if (err?.body?.next === purpose && !signal?.aborted) return err.message || '验证码错误或已失效'
          close()
          reject(e)
        } finally {
          busy = false
        }
        return ''
      },
    }
    active = dialog
    signal?.addEventListener('abort', dialog.cancel, { once: true })
    show(dialog)
  })
}
