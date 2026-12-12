/**
 * 从 Content-Disposition 取下载文件名（服务端生成的 CSV 按服务端给的名字保存）。
 * - 优先 RFC 5987 / 6266 的 filename*=charset'lang'percent-encoded（UTF-8 或 ISO-8859-1）。
 * - 其次 filename="..."（处理反斜杠转义）或不带引号的 filename=...。
 * - 都没有、或解出来是空 / 带路径分隔符时用 fallback。
 */
export function filenameFromDisposition(header: string | null | undefined, fallback: string): string {
  if (!header) return fallback
  const star = /filename\*\s*=\s*([^;]+)/i.exec(header)
  if (star) {
    const v = star[1].trim().replace(/^"(.*)"$/, '$1')
    const m = /^([\w!#$%&+^`{}~-]*)'[^']*'(.*)$/.exec(v)
    if (m) {
      const decoded = decodeExt(m[1], m[2])
      if (decoded !== null) {
        const safe = sanitize(decoded)
        if (safe) return safe
      }
    }
  }
  const quoted = /(?:^|;)\s*filename\s*=\s*"((?:[^"\\]|\\.)*)"/i.exec(header)
  if (quoted) {
    const safe = sanitize(quoted[1].replace(/\\(.)/g, '$1'))
    if (safe) return safe
  }
  const plain = /(?:^|;)\s*filename\s*=\s*([^";\s][^;]*)/i.exec(header)
  if (plain) {
    const safe = sanitize(plain[1].trim())
    if (safe) return safe
  }
  return fallback
}

function decodeExt(charset: string, value: string): string | null {
  const cs = charset.toLowerCase()
  try {
    if (cs === 'utf-8' || cs === '') return decodeURIComponent(value)
    if (cs === 'iso-8859-1' || cs === 'latin1') return value.replace(/%([0-9a-f]{2})/gi, (_, h: string) => String.fromCharCode(parseInt(h, 16)))
  } catch {
    return null
  }
  return null
}

function sanitize(name: string): string {
  const base = name.split(/[\\/]/).pop() ?? ''
  return base.replace(/[\u0000-\u001f]/g, '').trim()
}
