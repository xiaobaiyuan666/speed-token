'use strict'
;(() => {
  const flow = ProcurementFlow
  const { yuan, roles, batches, prices } = flow
  const $ = id => document.getElementById(id)
  const escape = value => String(value).replaceAll('&', '&amp;').replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;').replaceAll('"', '&quot;').replaceAll("'", '&#39;')
  const stages = ['提交采购', '双人审批', '签署协议', '付款履约', '终止退款']
  let s = flow.start()
  let role = 'ops'
  let panel = ''

  const button = (action, title, style = 'primary') =>
    `<button class="${style}" data-action="${action}">${title}</button>`
  const switchTo = (target, title = '', style = 'primary') =>
    `<button class="${style}" data-switch="${target}">切换至${roles[target]}${title}</button>`
  const actions = (...buttons) => `<div class="actions">${buttons.join('')}</div>`
  const description = (title, text) => `<h2 tabindex="-1" id="task-title">${title}</h2><p>${text}</p>`
  const decimal = (label, name, value) =>
    `<label>${label}<input autocomplete="off" name="${name}" inputmode="decimal" maxlength="7" value="${(value / 100).toFixed(2)}"></label>`
  const note = (label, text) => `<label class="wide">${label}<input autocomplete="off" name="note" maxlength="80" value="${text}"></label>`
  const fields = (...items) => `<div class="fields">${items.join('')}</div>`
  const terms = (...rows) => `<div class="terms">${rows.map(([k, v]) => `<div><span>${k}</span><span>${v}</span></div>`).join('')}</div>`
  const quote = price => [
    decimal('输入单价（元 / 百万）', 'input', price.input),
    decimal('输出单价（元 / 百万）', 'output', price.output)
  ]

  function progress() {
    const payment = ['verify', 'register'].includes(s.stage)
    const refund = s.pending?.kind === 'refund'
    const [current, label] = payment ? [refund ? 4 : 3, '待' + (s.stage === 'verify' ? '复核' : '登记') + (refund ? '退款' : '付款')] : {
      draft: [0, s.log.length ? '已退回' : '草稿'],
      finance: [1, '待财务复核'], final: [1, '待超管审批'],
      sign: [2, '待供应商签署'], active: [3, '履约中'],
      topup: [3, '待审批追加'], price: [3, '待审批售价'], closed: [5, '已关闭']
    }[s.stage]
    $('status').textContent = label
    $('steps').innerHTML = stages.map((name, i) => {
      const mark = i < current ? 'class="done"' : i === current ? 'class="current" aria-current="step"' : ''
      return `<li ${mark}><i>${i < current ? '✓' : i + 1}</i>${name}</li>`
    }).join('')
    const todo = flow.next(s)
    $('roles').innerHTML = Object.entries(roles).map(([id, name]) => {
      const badge = id === todo ? '<b>' + (s.stage === 'active' ? '建议' : '下一步') + '</b>' : ''
      return `<button data-role="${id}" aria-pressed="${id === role}">${name}${badge}</button>`
    }).join('')
  }

  function account() {
    const refund = s.pending?.kind === 'refund'
    const hint = s.stage === 'closed' ? '退款已入账，合同余款已结清。'
      : refund ? '待退 ' + yuan(s.pending.amount) + '，复核通过后再扣减余额。'
      : s.pending?.amount ? batches[s.pending.kind] + ' ' + yuan(s.pending.amount) + ' 尚未计入实付。'
      : '余额 = 累计实付 − 用量成本 − 已退金额'
    $('result').textContent = flow.settled(s) ? '✓ 账目相符' : '账目异常'
    $('ledger').innerHTML = `<div class="balance">预付余额<strong id="balance">${yuan(s.balance)}</strong></div>
      <dl><div><dt>累计实付</dt><dd>${yuan(s.paid)}</dd></div>
      <div><dt>用量成本</dt><dd>${yuan(s.used)}</dd></div>
      <div><dt>已退金额</dt><dd>${yuan(s.refunded)}</dd></div></dl><p>${hint}</p>`
    $('count').textContent = s.log.length + ' 条'
    $('history').innerHTML = s.log.slice().reverse().map((item, i) => {
      const delta = item.delta ? (item.delta > 0 ? '+' : '−') + yuan(Math.abs(item.delta)) : ''
      return `<li><span class="number">${String(s.log.length - i).padStart(2, '0')}</span>
        <span>${roles[item.role]}</span><strong class="${item.rejected ? 'reject' : ''}">${item.title}</strong>
        <span class="detail">${escape(item.detail)}</span><span class="delta">${delta}</span></li>`
    }).join('') || '<li class="empty">提交采购单后，这里会按时间倒序展示经办人、审批意见和余额变化。</li>'
  }

  function task() {
    const p = s.pending
    const prev = s.log.at(-1)
    const returned = prev?.rejected ? `<div class="callout">${roles[prev.role]} · ${prev.title} — ${escape(prev.detail)}</div>` : ''
    const summary = terms(['采购单价 / 百万', prices(s.cost)], ['预付计划', '首期 ¥500.00 · 二期 ¥500.00'])
    const refund = p?.kind === 'refund'
    const what = refund ? '退款' : '付款'
    const cancel = button('cancel', '取消', '')
    const target = flow.next(s)
    if (role === 'seller' && s.stage !== 'sign') {
      if (s.stage === 'closed') {
        return description('采购结束', '退款已确认，协议已结束。') + actions(switchTo('ops'))
      }
      const signed = !['draft', 'finance', 'final'].includes(s.stage)
      return description(signed ? '协议已签署' : '暂无待签协议', signed
        ? '平台内部操作记录和资金明细仅供管理端演示角色核对。'
        : '超管审批通过后，供应商才会收到协议。') + actions(switchTo(target))
    }
    if (s.stage === 'closed') {
      return description('采购结束，余款已结清', '付款和退款均已由两位财务分别登记、复核。下方可逐笔核对操作记录。') +
        terms(['累计实付', yuan(s.paid)], ['减去用量成本', yuan(s.used)], ['退回余款', yuan(s.refunded)]) +
        actions('<button class="primary" data-reset>再演示一次</button>')
    }
    if (!Object.values(flow.permitted(s)).some(ids => ids.includes(role))) {
      let hint = '当前为' + roles[role] + '视角，请切换到' + roles[target] + '继续。'
      if (s.stage === 'verify' && role === p.registrar) {
        hint = '你是该笔' + what + '的登记人，须回避。请另一位财务核对流水后入账。'
      } else if (role === 'ops' && ['finance', 'topup', 'price'].includes(s.stage)) {
        hint = '提交人不能审批自己的申请。请切换到' + roles[target] + '查看待办。'
      }
      const title = s.stage === 'active' ? '预付已入账' : $('status').textContent
      const details = p?.amount ? terms([[batches[p.kind], yuan(p.amount)]])
        : s.stage === 'active' ? terms([['预付余额', yuan(s.balance)]]) : ''
      return description(title, hint) + returned + details +
        actions(switchTo(target), s.stage === 'active' ? switchTo(target === 'ops' ? 'admin' : 'ops', '', '') : '')
    }
    if (panel === 'reject') {
      return description('驳回申请', '本次驳回将写入记录，预付余额保持不变。') +
        fields(note('驳回原因', s.stage === 'verify' ? '请更正流水后重新登记' : '请补充合同材料')) +
        actions(button('reject', '确认驳回', 'reject'), cancel)
    }
    const review = title => actions(button('approve', title), button('open-reject', '驳回', 'reject'))

    switch (s.stage) {
      case 'draft':
        return description(s.log.length ? '修改并重新提交' : '发起采购', '预付 ¥1,000.00，分两期各付 ¥500.00。确认每百万 tokens 的采购单价后，提交财务复核。') +
          returned + fields(...quote(s.cost)) + actions(button('submit', s.log.length ? '重新提交' : '提交采购单'))
      case 'finance':
        return description('财务复核采购单', '请核对采购单价与预付计划。驳回后，运营可修改并重新提交。') +
          summary + review('复核通过')
      case 'final':
        return description('超管审批采购单', roles[prev.role] + '已复核。预付计划超过本例的 ¥500 审批线，需超管终审。') +
          summary + review('批准采购')
      case 'sign':
        return description('供应商确认协议', '签署后生成首期付款。第二期暂不触发，终止时取消未支付计划。') +
          summary + actions(button('sign', '确认并签署'))
      case 'register':
        return description('登记' + what, '系统将生成模拟流水号。另一位财务复核通过后才会改变余额。') +
          returned + terms([[batches[p.kind], yuan(p.amount)], ['经办人', roles[role]]]) + actions(button('register', '登记' + what))
      case 'verify':
        return description('复核' + what, '确认金额及经办人。驳回后可重新登记，原流水号保留在操作记录中。') +
          terms([[batches[p.kind], yuan(p.amount)], ['经办人', roles[p.registrar]], ['模拟流水', p.ref]]) +
          review('确认' + what + '入账')
      case 'topup':
        return description('审批追加预付', '累计预付超过本例的 ¥500 审批线，批准后仍需财务登记和复核。') +
          terms([['追加申请', escape(prev.detail)], ['批准后待付', yuan(p.amount)]]) + review('批准追加')
      case 'price':
        return description('审批售价豁免', '售价影响对外报价，采购成本和当前余额保持不变。') +
          terms([['采购单价 / 百万', prices(s.cost)], ['申请明细', escape(prev.detail)]]) + review('批准售价')
      case 'active':
        if (role === 'admin') {
          return description('终止采购并退回余款', '未触发的第二期付款将取消，按当前余额生成退款待办。') +
            returned + terms([['待退余额', yuan(s.balance)]]) + fields(note('终止原因', '双方协商提前结束采购')) +
            actions(button('terminate', '终止并生成退款'), switchTo('ops', '', ''))
        }
        if (panel === 'price') {
          return description('申请售价豁免', '可申请豁免挂牌底价，输入和输出售价仍不能低于对应采购价。') +
            terms([['采购单价 / 百万', prices(s.cost)]]) +
            fields(...quote(s.sale || { input: Math.max(s.cost.input, 220), output: Math.max(s.cost.output, 880) }), note('申请原因', '合同约定报价')) +
            actions(button('price', '提交售价申请'), cancel)
        }
        if (panel === 'consume') {
          return description('模拟一次用量结算', '按采购单价扣减预付，后续仅退剩余金额。本例可模拟一次。') +
            terms([['采购单价 / 百万', prices(s.cost)], ['用量', '输入 4000 万 · 输出 1000 万 tokens'], ['用量成本', yuan(flow.usageCost(s))]]) +
            actions(button('consume', '确认结算'), cancel)
        }
        return description('履约管理', '可追加预付、申请售价豁免或模拟消耗。切换至超管即可终止采购并发起退款。') +
          returned + (s.sale ? terms([['售价 / 百万', prices(s.sale)]]) : '') +
          fields(decimal('追加金额（元）', 'amount', 20000), note('申请原因', '扩容追加预算')) +
          actions(button('topup', '申请追加预付'), button('open-price', '申请售价', ''),
            s.used ? '' : button('open-consume', '模拟用量', ''), switchTo('admin', '', ''))
    }
  }

  function render(focus = true) {
    progress()
    const seller = role === 'seller'
    document.querySelector('.workspace').classList.toggle('seller', seller)
    document.querySelector('.order').hidden = seller && ['draft', 'finance', 'final'].includes(s.stage)
    document.querySelector('.ledger').hidden = seller
    document.querySelector('.trail').hidden = seller
    if (!seller) account()
    $('error').textContent = ''
    $('task').innerHTML = task()
    if (focus) {
      const heading = $('task-title')
      heading.focus({ preventScroll: true })
      if (heading.getBoundingClientRect().top < 0) heading.scrollIntoView({ block: 'center' })
    }
  }

  document.addEventListener('click', event => {
    const btn = event.target.closest('button')
    if (!btn) return
    const dataset = btn.dataset
    if ('reset' in dataset) return $('confirm').showModal()
    if ('cancel' in dataset) return $('confirm').close()
    if ('restart' in dataset) {
      $('confirm').close()
      s = flow.start()
      role = 'ops'
      window.scrollTo(0, 0)
    } else if (dataset.role || dataset.switch) {
      if (role === dataset.role) return
      role = dataset.role || dataset.switch
    } else if (dataset.action?.startsWith('open-')) {
      panel = dataset.action.slice(5)
      return render()
    } else if (dataset.action !== 'cancel') {
      const data = Object.fromEntries([...$('task').querySelectorAll('input')].map(el => [el.name, el.value.trim()]))
      try {
        s = flow.act(s, role, dataset.action, data)
      } catch (error) {
        $('error').textContent = error.message
        return
      }
    }
    panel = ''
    render()
  })
  render(false)
})()
