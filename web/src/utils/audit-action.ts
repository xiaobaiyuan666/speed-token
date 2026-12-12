/**
 * 审计日志的动作码（如 setting.update、recharge.repair.credit）给人看的写法：「业务模块 · 操作」。
 * 模块按动作码第一段、操作按最后一段翻译；不认识的操作写「其他操作」，原始动作码放悬停。
 */

/** 业务模块（动作码第一段） */
export const ACTION_MODULE_LABEL: Record<string, string> = {
  account: '账号', account_group: '关联账号组', account_suspect: '疑似关联', accounting: '会计', agreement: '协议', announcement: '公告',
  api_key: 'API Key', asset: '卖家资产', audit: '审计日志', auto_review: '自动处理复核', automation: '自动处理', bank_export: '网银代发',
  bank_import: '网银流水', buyer_bill: '买家账单', case: '违约认定', catalog: '模型目录', catalog_gap: '待收录模型', concentration: '集中度检查',
  contact_request: '用户留言', content_hit: '内容安全命中', content_safety: '内容安全', coupon: '营销活动', disclosure: '中转披露', dispute: '争议',
  engine: '网关同步', fee_rebate: '服务费返还', fee_rule: '服务费率', file: '文件', grade_override: '等级调整', income_auto_transfer: '收入自动转入',
  income_transfer: '收入转余额', init_import: '数据导入', key: '密钥', kms: '密钥管理', kyc: '实名认证', listing: '挂牌', payout_account: '收款账户',
  po_deduction: '采购扣款', po_hold_review: '采购暂挂复核', po_payment: '采购付款', po_sale_price: '自营售价', po_statement: '采购对账单',
  po_supplier_invoice: '采购专票', purchase_order: '采购单', recharge: '充值', recharge_order: '充值订单', recharge_refund: '充值退款',
  recharge_return: '原路退回', reconcile: '对账', referral: '邀请奖励', review: '审核', risk_event: '风控事件', seller: '卖家', seller_grade: '卖家等级',
  seller_profile: '卖家资料', seller_settle_prefs: '卖家结算设置', setting: '系统设置', settings: '系统设置', settlement_entry: '结算明细',
  settlement_request: '结算申请', staff: '后台账号', staff_identity: '后台账号', statement: '对账单', status_incident: '服务状态公告',
  supplier_application: '供应商入驻', trust_appeal: '卖家申诉', usage_log: '用量记录', user: '用户', verification: '验真', wallet: '钱包',
  wallet_transaction: '钱包流水', webhook: '通知推送', model: '模型', official_endpoint: '官方端点', adjustment: '调账', approval: '审批',
  supplier_platform: '上游平台', upstream_cost: '上游成本',
}

/** 常见操作（动作码最后一段） */
export const ACTION_VERB_LABEL: Record<string, string> = {
  create: '新增', update: '修改', delete: '删除', request: '提交申请', submit: '提交', approve: '通过', reject: '驳回', review: '复核',
  export: '导出', export_done: '导出完成', download: '下载', auto_approve: '自动通过', auto_reject: '自动驳回', withdraw: '撤回', resolve: '处理',
  rebuild: '重新同步', done: '完成', cancel: '取消', view: '查看', generate: '生成', decide: '裁决', apply: '执行', accept: '接受', confirm: '确认',
  close: '关闭', lock: '锁定', pause: '暂停', resume: '恢复', unpause: '恢复', delist: '下架', listed: '上架', hold: '暂挂', release: '解除暂挂',
  pay: '付款', paid: '已付款', credit: '入账', return: '退回', verify: '核验', escalate: '升级', forward: '转交', appeal: '申诉', conclude: '出具结论',
  issue: '签发', revoke: '撤销', retry: '重试', sync_retry: '重试同步', password_change: '修改密码', password_reset: '重置密码', password_issue: '签发密码',
  totp_bind: '绑定两步验证', disable: '停用', enable: '启用', edit: '编辑', save: '保存', upload: '上传', register: '登记', propose: '提议', start: '开始',
  end: '结束', expire: '过期关闭', effective: '生效', void: '作废', adjust: '调整', sample_check: '抽查', chain_verify: '防篡改校验', channel_update: '修改渠道',
  channel_test: '测试渠道', guard_mode: '切换护栏模式', baseline_create: '登记验真基线', baseline_refit: '重新校准', baseline_copy: '沿用同族基线', baseline_first_listing: '首个上架采集基线', baseline_first_listing_activate: '启用首个上架采集的基线', model_create: '新增模型',
  model_update: '修改模型', endpoint_request: '提交端点变更', endpoint_review: '复核端点', auto_close: '自动关闭', auto_refund: '自动退款',
  auto_disable: '自动停用', batch_create: '批量新增', batch_disable: '批量停用', recompute: '重新计算', regenerate: '重新生成', rollback: '回滚',
  force_pause: '强制暂停', force_delist: '强制下架', system_pause: '系统暂停', system_resume: '系统恢复', offline_reject: '驳回对公入账',
  offline_expire: '对公订单超期关闭', reverify: '重新验真', manual: '人工处理', handoff: '移交', reward: '发放奖励', redeem: '兑换',
}

/** 整个动作码的专门写法（最后一段是通用词、按操作翻译会误导的） */
export const ACTION_FULL_LABEL: Record<string, string> = {
  'supplier_platform.change_base': '上游平台 · 修改地址或代理',
  'supplier_platform.groups_read': '上游平台 · 读取分组',
  'supplier_platform.keys_create': '上游平台 · 创建分组 Key',
  'supplier_platform.import_submit': '上游平台 · 提交导入',
  'upstream_cost.manual_set': '上游成本 · 手动设置倍率',
  'upstream_cost.reset': '上游成本 · 恢复同步值',
  'upstream_cost.anomaly_ack': '上游成本 · 确认降幅异常',
  'upstream_cost.change': '上游成本 · 成本变动',
  'upstream_cost.admin_view': '上游成本 · 超管查看',
  'listing.follow_upstream': '挂牌 · 设置跟随上游成本',
  'engine.auto_reconcile': '网关同步 · 定时核对自动对齐',
}

const ACTION_RE = /^[a-z_]+(\.[a-z_]+)*$/

/** 动作码的中文写法：「模块 · 操作」；不是动作码时原样返回。 */
export function actionLabel(action: string | null | undefined): string {
  if (!action) return '—'
  if (!ACTION_RE.test(action)) return action
  if (ACTION_FULL_LABEL[action]) return ACTION_FULL_LABEL[action]
  const segs = action.split('.')
  const mod = ACTION_MODULE_LABEL[segs[0]]
  const verb = segs.length > 1 ? ACTION_VERB_LABEL[segs[segs.length - 1]] : undefined
  if (!mod) return verb ?? action
  return `${mod} · ${verb ?? '其他操作'}`
}

/** 动作筛选的业务分类（值为动作码前缀，后端按「以 * 结尾按前缀」查询） */
export const ACTION_FILTER_OPTIONS: { value: string; label: string }[] = [
  { value: 'staff.*', label: '后台账号' },
  { value: 'settings.*', label: '系统设置' },
  { value: 'recharge*', label: '充值与退款' },
  { value: 'settlement*', label: '结算' },
  { value: 'statement.*', label: '对账单' },
  { value: 'listing.*', label: '挂牌' },
  { value: 'verification.*', label: '验真' },
  { value: 'catalog.*', label: '模型目录' },
  { value: 'fee_r*', label: '服务费率与返还' },
  { value: 'dispute.*', label: '争议' },
  { value: 'kyc.*', label: '实名认证' },
  { value: 'po_*', label: '平台采购' },
  { value: 'purchase_order.*', label: '采购单' },
  { value: 'content_*', label: '内容安全' },
  { value: 'wallet*', label: '钱包' },
  { value: 'api_key.*', label: 'API Key' },
  { value: 'trust_appeal.*', label: '卖家申诉' },
  { value: 'accounting.*', label: '会计' },
  { value: 'bank_*', label: '网银' },
  { value: 'init_import.*', label: '数据导入' },
]
