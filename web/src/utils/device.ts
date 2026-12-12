/**
 * 设备 ID：浏览器本地生成一次、持久保存的随机串，登录与注册时随请求头 X-ST-Device-Id 上报，
 * 服务端只存它的 HMAC，用来识别同一台设备注册的多个小号。不是硬件指纹，清除浏览器数据后会换一个新的。
 * 读写 localStorage 失败（隐私模式、禁用存储）时退回本次页面内的临时值，不影响使用。
 */
export const DEVICE_HEADER = 'X-ST-Device-Id'
const KEY = 'st_device_id'
let memo: string | undefined

function randomId(): string {
  const c: Crypto | undefined = typeof crypto !== 'undefined' ? crypto : undefined
  if (c && typeof c.randomUUID === 'function') return c.randomUUID()
  const a = new Uint8Array(16)
  if (c && typeof c.getRandomValues === 'function') c.getRandomValues(a)
  else for (let i = 0; i < a.length; i++) a[i] = Math.floor(Math.random() * 256)
  return Array.from(a, (b) => b.toString(16).padStart(2, '0')).join('')
}

export function deviceId(): string {
  if (memo) return memo
  try {
    const v = localStorage.getItem(KEY)
    if (v && /^[A-Za-z0-9_-]{8,128}$/.test(v)) {
      memo = v
      return v
    }
  } catch {
    /* 存储不可用 */
  }
  memo = randomId()
  try {
    localStorage.setItem(KEY, memo)
  } catch {
    /* 存储不可用：只在本次页面内有效 */
  }
  return memo
}
