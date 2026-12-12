/**
 * 复制文本到剪贴板。先用 Clipboard API；它不可用或被拒绝（非安全上下文、页面未获焦点、
 * 内嵌浏览器或权限策略禁止）时退回到隐藏 textarea + execCommand('copy')。
 * 返回是否复制成功，调用方据此提示「已复制」或「复制失败，请手动选择复制」。
 */
export async function copyToClipboard(text: string): Promise<boolean> {
  if (navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text)
      return true
    } catch {
      // 落到下面的兜底
    }
  }
  try {
    const ta = document.createElement('textarea')
    ta.value = text
    ta.setAttribute('readonly', '')
    ta.style.position = 'fixed'
    ta.style.top = '0'
    ta.style.left = '0'
    ta.style.opacity = '0'
    document.body.appendChild(ta)
    ta.select()
    const ok = document.execCommand('copy')
    document.body.removeChild(ta)
    return ok
  } catch {
    return false
  }
}
