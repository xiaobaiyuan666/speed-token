/**
 * 下载服务端生成的文件（对账单逐笔明细 CSV 等）。
 * 直接用 <a href download> 时，服务端报错（未登录、无权限、对账单不存在）会把 JSON 错误体存成 .csv。
 * 这里改成 fetch：同源带 Cookie（与 api/http.ts 一致），先看 res.ok；出错按统一错误体弹提示（401 走跳登录），
 * 成功才转 Blob 存盘，文件名取 Content-Disposition（支持 RFC 5987 filename*），没有时用调用方给的名字。
 * GET 下载不需要 CSRF 头（http.ts 只给写请求带）。
 */
import { ApiError, parseErrorBody } from '@/api/errors'
import { showApiError } from '@/api/error-toast'
import { notifyUnauthorized } from '@/api/http'
import { filenameFromDisposition } from './content-disposition'

/** 下载 url 指向的文件；成功返回 true，出错已弹提示并返回 false。 */
export async function downloadFile(url: string, fallbackName: string): Promise<boolean> {
  const admin = url.startsWith('/api/admin')
  let res: Response
  try {
    res = await fetch(url, { method: 'GET', credentials: 'same-origin', headers: { Accept: 'text/csv, application/octet-stream, application/json;q=0.9, */*;q=0.8' } })
  } catch {
    showApiError(new ApiError({ status: 0, code: 'network_error' }), { admin, method: 'GET' })
    return false
  }
  if (!res.ok) {
    let json: unknown
    try {
      json = JSON.parse(await res.text())
    } catch {
      json = undefined
    }
    const err = parseErrorBody(json)
    const apiErr = new ApiError({
      status: res.status,
      code: err?.code ?? (res.status >= 500 ? 'internal_error' : 'bad_response'),
      serverMessage: err?.message,
      requestId: err?.request_id ?? res.headers.get('X-ST-Request-Id') ?? undefined,
      body: err,
    })
    if (res.status === 401) notifyUnauthorized(admin ? 'admin' : 'user')
    else showApiError(apiErr, { admin, method: 'GET' })
    return false
  }
  const blob = await res.blob()
  const name = filenameFromDisposition(res.headers.get('Content-Disposition'), fallbackName)
  const href = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = href
  a.download = name
  document.body.appendChild(a)
  a.click()
  a.remove()
  setTimeout(() => URL.revokeObjectURL(href), 1000)
  return true
}
