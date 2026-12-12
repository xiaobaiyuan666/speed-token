/** 关联账户的中文标签。 */
export const CAT_LABEL: Record<string, string> = {
  identity: '实名证件号',
  uscc: '统一社会信用代码',
  account: '付款 / 收款账户',
  device: '设备 ID',
  phone: '手机号',
  user: '员工本人账号',
  manual: '人工确认',
  ip: '同一 IP',
  ip_prefix: '同一网段',
  user_agent: '浏览器标识相同',
  invite: '邀请关系',
  // 两项时间接近加分
  ip_window: '同一网络 24 小时内注册',
  reg_close: '注册时间接近',
}

export const ACTION_LABEL: Record<string, string> = {
  formed: '成组',
  joined: '并入',
  left: '移出',
  dissolved: '解散',
  suspect_confirmed: '疑似关联经人工确认，并组',
  suspect_revoked: '撤销了人工确认',
  signal_excluded: '关联依据已排除',
}

export const ROLE_LABEL: Record<string, string> = { ops: '运营', finance: '财务', super: '超管' }

export const SUSPECT_STATUS: Record<string, string> = { pending: '待确认', confirmed: '已确认', dismissed: '已驳回', expired: '已失效' }

export const catText = (cats: readonly string[] | null | undefined) => (cats && cats.length ? cats.map((c) => CAT_LABEL[c] || c).join('、') : '—')

export const catName = (c: string) => CAT_LABEL[c] || c
