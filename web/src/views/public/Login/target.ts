/**
 * 注册成功后去哪（取代的「推荐模型详情 + ?buy=1」）：一律先进 /start「快速开始」，
 * 由快速开始页负责建 Key。带了来源页（?redirect=，站内路径）的放进 from，快速开始页顶部给「回到 xx ›」。
 * 注册时的两项勾选不放地址栏，由调用方存进内存 store（stores/freshKey.ts 的 setPending），见 。
 */
export function afterRegisterTarget(redirect: unknown): string {
  const q = new URLSearchParams({ new: '1' })
  if (typeof redirect === 'string' && redirect.startsWith('/') && !redirect.startsWith('//') && !redirect.startsWith('/start')) q.set('from', redirect)
  return `/start?${q.toString()}`
}
