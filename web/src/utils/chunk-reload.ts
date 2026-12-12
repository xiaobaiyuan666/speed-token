/**
 * 部署后旧页面代码文件失效：已打开的页面点没进过的菜单时，懒加载的页面代码（带哈希的旧文件名）已被新版本删掉，
 * 动态 import 失败、路由停在原地毫无反应。这里识别这类错误，整页重载到目标地址一次（拿到新版 index.html 与新文件名）；
 * 用 sessionStorage 记下上次重载的时间与地址，30 秒内同一地址不再自动重载，防止资源真的坏了时死循环——那时改为提示「系统已更新，点此刷新」。
 * 调用方：router/index.ts 的 router.onError，main.ts 的 vite:preloadError 事件。
 */

/** 浏览器与 Vite 对「动态 import 的模块下载失败」给出的报错（Chrome / Safari / Firefox / Vite 预加载） */
const CHUNK_ERROR_RE =
  /Failed to fetch dynamically imported module|Importing a module script failed|error loading dynamically imported module|Unable to preload CSS|Loading (CSS )?chunk [\w-]+ failed|ChunkLoadError/i

export function isChunkLoadError(err: unknown): boolean {
  if (!err) return false
  if (typeof err === 'string') return CHUNK_ERROR_RE.test(err)
  const e = err as { name?: unknown; message?: unknown }
  const text = `${typeof e.name === 'string' ? e.name : ''} ${typeof e.message === 'string' ? e.message : ''}`
  return CHUNK_ERROR_RE.test(text)
}

export const CHUNK_RELOAD_KEY = 'st:chunk-reload'
export const CHUNK_RELOAD_WINDOW_MS = 30_000

type Store = Pick<Storage, 'getItem' | 'setItem'>

/**
 * 是否该为 target 自动整页重载：30 秒内对同一地址已经重载过一次就不再重载（返回 false，由调用方改为提示）。
 * 允许重载时顺手记下这次的时间与地址。storage 不可用（隐私模式等）时按允许处理，写不进去也不报错。
 */
export function shouldAutoReload(target: string, now: number, storage: Store | null): boolean {
  let last: { at?: unknown; to?: unknown } | null = null
  try {
    const raw = storage?.getItem(CHUNK_RELOAD_KEY)
    last = raw ? (JSON.parse(raw) as { at?: unknown; to?: unknown }) : null
  } catch {
    last = null
  }
  if (last && last.to === target && typeof last.at === 'number' && now - last.at >= 0 && now - last.at < CHUNK_RELOAD_WINDOW_MS) return false
  try {
    storage?.setItem(CHUNK_RELOAD_KEY, JSON.stringify({ at: now, to: target }))
  } catch {
    /* 写不进也照样重载一次 */
  }
  return true
}

/** 取 sessionStorage；访问本身可能抛错（禁用站点数据时） */
export function sessionStore(): Store | null {
  try {
    return typeof window !== 'undefined' ? window.sessionStorage : null
  } catch {
    return null
  }
}
