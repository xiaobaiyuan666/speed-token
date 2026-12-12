/** 公共原因弹窗的纯逻辑：校验、快捷原因追加、类别拼接。单独成文件便于 node --test。 */

/** 按字符计数（中文、表情各算一个） */
export const charLen = (s: string) => [...s].length

export function reasonError(text: string, o: { label: string; required: boolean; minLength: number; maxLength: number }): string {
  const t = text.trim()
  if (!t) return o.required ? `请填写${o.label}` : ''
  const n = charLen(t)
  if (n < o.minLength) return `${o.label}至少 ${o.minLength} 个字`
  if (n > o.maxLength) return `${o.label}不超过 ${o.maxLength} 字`
  return ''
}

/** 快捷原因：输入框空时直接填，已有内容时用「；」追加；已经包含的不重复加 */
export function appendQuick(text: string, q: string): string {
  const t = text.trim()
  if (!t) return q
  if (t.split('；').includes(q)) return t
  return `${t}；${q}`
}

/** 有原因类别时拼成「类别：说明」，说明为空只交类别 */
export function composeReason(option: string, text: string, hasOptions: boolean): string {
  const t = text.trim()
  if (!hasOptions) return t
  return t ? `${option}：${t}` : option
}

/** 输入框占位：传了 placeholder 用它；审核类操作提示「将写入审计日志」 */
export function reasonPlaceholder(label: string, placeholder?: string, audit = false): string {
  if (placeholder) return placeholder
  return audit ? `请填写${label}，将写入审计日志` : `请填写${label}`
}
