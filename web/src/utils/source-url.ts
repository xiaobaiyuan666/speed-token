/** 源码可托管在本站，也可以链接到公开的 HTTPS 仓库。 */
export function sourceUrl(value?: string): string {
  const raw = value?.trim() || ''
  if (!raw || /[\\\s]/.test(raw)) return ''
  if (raw.startsWith('/') && !raw.startsWith('//')) return raw
  if (!/^https:\/\//i.test(raw)) return ''
  try {
    const url = new URL(raw)
    return url.username || url.password ? '' : url.href
  } catch {
    return ''
  }
}
