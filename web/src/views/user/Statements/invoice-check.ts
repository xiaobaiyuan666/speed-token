/**
 * 结算发票字段（InvoiceFields 的 v-model）与当场校验（与后端 settlement.checkInvoiceInput 同口径）：
 * 文件、号码、开票日期、价税合计、税额都必填；号码 8～20 位数字或字母；日期不能晚于今天（北京时间）；
 * 价税合计必须等于申请金额；税额不能为负、不能大于等于价税合计；金额精确到分。
 * 本文件不引用别的模块，tests/invoice-check.test.ts 直接测。
 */

export interface InvoiceValue {
  /** 第一个文件的 key（兼容旧字段；没有文件为空串） */
  fileKey: string
  fileName: string
  /** 全部发票文件（1–3 个） */
  files: { key: string; name: string }[]
  invoiceNo: string
  invoiceDate: string
  /** 价税合计（元，输入框原文）；默认填申请金额 */
  total: string
  /** 税额（元，输入框原文；免税填 0） */
  tax: string
}

/** 微元 → 「1234.50」（不带千分位，输入框用） */
function yuanText(m: number): string {
  return (m / 1_000_000).toFixed(2)
}

/**
 * 价税合计跟着申请金额自动带出（发起结算申请弹窗）：卖家没改过（还等于上次自动带出的值）才覆盖。
 * reset 在每次打开弹窗时调，按当前金额重新带出并记下自动值（弹窗一直挂着，不重置的话第二次打开就不再自动填，审查修正）。
 */
export function createTotalFollower() {
  let last = ''
  return {
    reset(amountMicros: number): InvoiceValue {
      const v = emptyInvoice(amountMicros)
      last = v.total
      return v
    },
    follow(cur: InvoiceValue, amountMicros: number): InvoiceValue {
      const v = amountMicros ? yuanText(amountMicros) : ''
      const out = cur.total === last ? { ...cur, total: v } : cur
      last = v
      return out
    },
  }
}

export const emptyInvoice = (amountMicros?: number): InvoiceValue => ({
  fileKey: '',
  fileName: '',
  files: [],
  invoiceNo: '',
  invoiceDate: '',
  total: amountMicros ? yuanText(amountMicros) : '',
  tax: '',
})

/** 元（最多两位小数）→ 微元；不合法返回 null */
export function fenMicros(v: string): number | null {
  const t = (v ?? '').trim().replace(/,/g, '')
  const m = /^(\d+)(?:\.(\d{1,2}))?$/.exec(t)
  if (!m) return null
  const n = Number(m[1]) * 1_000_000 + Number((m[2] ?? '').padEnd(2, '0')) * 10_000
  return Number.isSafeInteger(n) ? n : null
}

/** 北京时间今天 YYYY-MM-DD */
function todayBJ(now = Date.now()): string {
  return new Date(now + 8 * 3600_000).toISOString().slice(0, 10)
}

/** 返回逐条问题（空数组 = 可以提交）与要提交的数值 */
export function checkInvoice(v: InvoiceValue, amountMicros: number, now = Date.now()): { problems: string[]; totalMicros: number; taxMicros: number } {
  const problems: string[] = []
  if (!v.files?.length && !v.fileKey) problems.push('请上传发票文件')
  const no = v.invoiceNo.replace(/\s/g, '').toUpperCase()
  if (!no) problems.push('请填写发票号码')
  else if (!/^[0-9A-Z]{8,20}$/.test(no)) problems.push('发票号码为 8～20 位数字或字母（全电发票 20 位）')
  if (!v.invoiceDate) problems.push('请填写开票日期')
  else if (v.invoiceDate > todayBJ(now)) problems.push('开票日期不能晚于今天')
  const total = fenMicros(v.total)
  const tax = fenMicros(v.tax)
  if (total === null) problems.push('请填写价税合计（元，最多两位小数）')
  else if (total !== amountMicros) problems.push(`价税合计 ¥${yuanText(total)} 与申请金额 ¥${yuanText(amountMicros)} 不一致`)
  if (tax === null) problems.push('请填写税额（元，免税填 0）')
  else if (total !== null && tax >= total) problems.push('税额不能大于等于价税合计')
  return { problems, totalMicros: total ?? 0, taxMicros: tax ?? 0 }
}
