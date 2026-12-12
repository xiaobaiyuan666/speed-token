/** 实名审核的文案对照（只给 Kyc 页面用） */

/** 转人工原因（kyc/core.go Manual*） */
export const MANUAL_REASON_LABEL: Record<string, string> = {
  enterprise: '企业实名一律人工审核（历史）',
  provider_not_called: '未接入核验渠道',
  provider_failed: '自动核验未通过',
  related_hit: '关联检查命中（历史）',
  auto_pass_off: '个人自动通过已关闭（历史）',
  provider_unavailable: '核验服务不可用',
  operator_not_legal: '经办人不是法定代表人（看授权书）',
  duplicate_subject: '支付宝刷脸通过，但同一主体已在其他账号实名',
}

/** 抽查原因 */
export const AUDIT_REASON_LABEL: Record<string, string> = {
  auto: '系统自动通过',
  operator_not_legal: '经办人非法定代表人、人工通过',
}

export const PROVIDER_RESULT_LABEL: Record<string, string> = {
  not_called: '未调用',
  passed: '通过',
  failed: '未通过',
}

/** 关联检查比对项（kyc/related.go） */
export const KYC_HIT_LABEL: Record<string, string> = {
  identity: '实名主体',
  legal_person: '法定代表人',
  payout_account: '收款账户',
  pay_account: '付款账户',
}

export const SIGNAL_LABEL: Record<string, string> = {
  device: '设备',
  login_ip: '登录 IP',
  pay_account: '付款账户',
  upstream_host: '上游主机名',
  call_ip: '调用 IP',
}

export const KYC_ACTION_LABEL: Record<string, string> = {
  submit: '用户提交',
  supplement: '用户补交资料',
  approve: '审核通过',
  reject: '审核驳回',
  request_info: '要求补充资料',
  provider_result: '自动核验结果',
  expire: '实名失效',
}

/** 失效原因（含抽查撤销） */
export const EXPIRE_REASON_LABEL: Record<string, string> = {
  changed: '实名信息变更',
  id_expired: '证件过期',
  audit_revoked: '抽查发现问题，已撤销',
}
