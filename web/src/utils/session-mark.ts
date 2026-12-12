/**
 * 登录标记：游客打开公开页时不再用 GET /api/console/me 探测登录态（每页一次 401，控制台报错）。
 *
 * 不另加标记 Cookie：后端登录时本来就写一对 Cookie——HttpOnly 的会话令牌 `st_sid` 和 JS 可读的 CSRF Cookie `st_csrf`，
 * 两者路径、过期时间相同，退出时一起清（server/internal/platform/auth/session.go setCookies / clearCookies）。
 * 所以没有 `st_csrf` 就一定没登录，直接按游客处理；有才去读 /me。
 * 会话在服务端已失效（空闲超时、被踢下线）而 Cookie 还在时，/me 返回 401，这时由前端删掉 `st_csrf`，以后不再探测。
 */
/** 与 api/http.ts 的 CSRF_COOKIE、后端 DefaultRealms 一致（这里不 import http.ts，保持纯函数可在 node 里测） */
export const CSRF_COOKIE = 'st_csrf'

/** cookie 串里有没有非空的 st_csrf（纯函数，便于测试） */
export function hasSessionMarkIn(cookie: string): boolean {
  return cookie.split(/;\s*/).some((p) => p.startsWith(`${CSRF_COOKIE}=`) && p.length > CSRF_COOKIE.length + 1)
}

/** 本浏览器是否可能已登录；读不到 cookie（非浏览器环境等）时按「可能已登录」，退回原来的探测 */
export function hasSessionMark(): boolean {
  try {
    if (typeof document === 'undefined') return true
    return hasSessionMarkIn(document.cookie)
  } catch {
    return true
  }
}

/** 删除 cookie 的写法：与后端 clearCookies 同名同路径；https 下带 Secure，否则覆盖不了 Secure 的同名 Cookie */
export function clearMarkCookie(secure: boolean): string {
  return `${CSRF_COOKIE}=; Path=/; Max-Age=0; SameSite=Lax${secure ? '; Secure' : ''}`
}

/** 会话已失效时删掉登录标记 */
export function dropSessionMark(): void {
  try {
    if (typeof document === 'undefined') return
    document.cookie = clearMarkCookie(typeof location !== 'undefined' && location.protocol === 'https:')
  } catch {
    /* 忽略：下次进页再探测一次 */
  }
}
