// 本页只模拟一张分批预付采购单。金额、单价均按分计算，登记与过账分开。
'use strict'
const ProcurementFlow = (() => {
  const roles = { ops: '运营', a: '财务甲', b: '财务乙', admin: '超管', seller: '供应商' }
  const batches = { first: '首期预付', extra: '追加预付', refund: '余款退还' }
  const finance = ['a', 'b']
  const first = 50000

  const yuan = cents => '¥' + (cents / 100).toFixed(2)
  const prices = p => '输入 ' + yuan(p.input) + ' · 输出 ' + yuan(p.output)
  const usageCost = s => s.cost.input * 40 + s.cost.output * 10
  function settled(s) {
    let paid = 0, used = 0, refunded = 0
    for (const entry of s.log) {
      if (entry.delta > 0) paid += entry.delta
      else if (entry.action === 'consume') used -= entry.delta
      else refunded -= entry.delta
    }
    return s.balance >= 0 && paid - used - refunded === s.balance &&
      paid === s.paid && used === s.used && refunded === s.refunded
  }

  function start() {
    return {
      stage: 'draft', cost: { input: 100, output: 400 }, sale: null,
      paid: 0, used: 0, refunded: 0, balance: 0, pending: null,
      attempt: 0, log: []
    }
  }

  function permitted(s) {
    switch (s.stage) {
      case 'draft': return { submit: ['ops'] }
      case 'finance': return { approve: finance, reject: finance }
      case 'final':
      case 'topup':
      case 'price': return { approve: ['admin'], reject: ['admin'] }
      case 'sign': return { sign: ['seller'] }
      case 'register': return { register: finance }
      case 'verify': {
        const other = finance.filter(role => role !== s.pending.registrar)
        return { approve: other, reject: other }
      }
      case 'active': return {
        topup: ['ops'], price: ['ops'], ...(s.used ? {} : { consume: ['ops'] }),
        terminate: ['admin']
      }
      case 'closed': return {}
      default: throw new Error('演示进度有误，请重新开始。')
    }
  }

  function next(s) {
    if (s.stage === 'active') return s.paid > first ? 'admin' : 'ops'
    return Object.values(permitted(s))[0]?.[0]
  }

  function money(value) {
    if (!/^\d{1,4}(?:\.\d{1,2})?$/.test(String(value))) {
      throw new Error('请填写 0.01 至 9999.99 元，最多保留两位小数。')
    }
    const [units, fraction = ''] = String(value).split('.')
    const amount = Number(units) * 100 + Number(fraction.padEnd(2, '0'))
    if (!amount) throw new Error('金额或单价须大于零。')
    return amount
  }
  const quote = data => ({ input: money(data.input), output: money(data.output) })
  function reason(data) {
    const note = String(data.note || '').trim()
    if (!note || note.length > 80) throw new Error('请填写原因，最多 80 个字。')
    return note
  }

  // 每次操作都从当前环节计算权限。即使跳过界面，登记人也无法复核自己的批次。
  function act(s, role, action, data = {}) {
    const allowed = permitted(s)
    if (!Object.hasOwn(allowed, action) || !allowed[action].includes(role)) {
      if (s.stage === 'verify' && role === s.pending.registrar) {
        throw new Error('登记人须回避，请切换到另一位财务复核。')
      }
      throw new Error('当前角色或进度无法执行此操作。')
    }
    const p = s.pending
    const record = (stage, title, detail, patch = {}, delta = 0) => {
      const entry = { role, action, title, detail, delta, rejected: action === 'reject' }
      const result = {
        ...s, stage, pending: null, ...patch,
        balance: s.balance + delta, log: [...s.log, entry]
      }
      if (!settled(result)) throw new Error('余额核对异常，请重新开始。')
      return result
    }

    switch (action) {
      case 'submit': {
        const cost = quote(data)
        return record('finance', s.log.length ? '重新提交采购单' : '提交采购单', prices(cost), { cost })
      }
      case 'sign':
        return record('register', '确认并签署协议', '首期预付 ' + yuan(first) + ' 待登记',
          { pending: { kind: 'first', amount: first } })
      case 'register': {
        const ref = 'DEMO-' + String(s.attempt + 1).padStart(3, '0')
        return record('verify', '登记' + batches[p.kind], ref + ' · ' + yuan(p.amount), {
          attempt: s.attempt + 1, pending: { ...p, registrar: role, ref }
        })
      }
      case 'price': {
        const sale = quote(data)
        if (sale.input < s.cost.input || sale.output < s.cost.output) {
          throw new Error('输入、输出售价均不得低于对应采购价。')
        }
        return record('price', '申请售价豁免', prices(sale) + ' · ' + reason(data), { pending: { sale } })
      }
      case 'topup': {
        const amount = money(data.amount)
        return record('topup', '申请追加预付', yuan(amount) + ' · ' + reason(data),
          { pending: { kind: 'extra', amount } })
      }
      case 'consume': {
        const amount = usageCost(s)
        if (amount >= s.balance) throw new Error('为演示退还余款，结算后须留有余额。请先追加预付。')
        return record('active', '模拟用量结算', '输入 4000 万 · 输出 1000 万 tokens', { used: amount }, -amount)
      }
      case 'terminate':
        return record('register', '终止采购单', reason(data) + ' · 应退 ' + yuan(s.balance),
          { pending: { kind: 'refund', amount: s.balance } })
      case 'reject': {
        const note = reason(data)
        if (s.stage === 'verify') {
          return record('register', '退回' + batches[p.kind] + '登记', p.ref + ' · ' + note,
            { pending: { kind: p.kind, amount: p.amount } })
        }
        if (s.stage === 'topup') return record('active', '驳回追加预付', note)
        if (s.stage === 'price') return record('active', '驳回售价豁免', note)
        return record('draft', '退回采购单', note)
      }
      case 'approve':
        switch (s.stage) {
          case 'finance': return record('final', '财务复核通过', '转交超管终审')
          case 'final': return record('sign', '采购审批通过', '等待供应商签署')
          case 'topup': return record('register', '批准追加预付', yuan(p.amount) + ' 待登记', { pending: p })
          case 'price': return record('active', '批准售价豁免', prices(p.sale), { sale: p.sale })
          case 'verify': {
            const refund = p.kind === 'refund'
            return record(refund ? 'closed' : 'active', batches[p.kind] + '复核通过',
              p.ref + ' · 经办人 ' + roles[p.registrar],
              refund ? { refunded: s.refunded + p.amount } : { paid: s.paid + p.amount },
              refund ? -p.amount : p.amount)
          }
        }
    }
  }

  return { start, act, next, permitted, roles, batches, settled, yuan, prices, usageCost }
})()

if (typeof module !== 'undefined') module.exports = ProcurementFlow
