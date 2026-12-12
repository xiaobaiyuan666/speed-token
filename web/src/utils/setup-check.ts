/**
 * 上线准备（/admin/setup）的判定：12 项，每项「已完成 / 未完成 / 可选」+ 不做会怎样 +「去填写」直达地址。
 * 以后端统一接口为准（GET /api/admin/setup-status，server/internal/admin/setup_status.go，系统设置三项与服务器自检共用 SQL）；
 * 本文件的 setupItems 是同口径的前端版本，只在该接口失败（如旧版服务器）时由 stores/admin-setup 用现有接口的数据兜底，改口径时两边一起改。
 * 纯函数，不依赖 import.meta 与其他模块，便于 node --test。输入里某项为 null 表示该数据没读到（接口失败或没有权限），该项按未完成处理并注明。
 *
 * 判定口径：
 * - 运营主体：全称、统一社会信用代码、住所都已填写，且联系电话、电子邮箱至少填一项（投诉渠道公示）。
 * - 对公收款账户：户名、开户行、账号齐全（户名为空时读取处回落到运营主体全称，也算已填）。
 * - 平台开票信息：名称、纳税人识别号、地址电话、开户行及账号齐全。
 * - 备案与许可：ICP 备案号、增值电信业务经营许可证号已填写（公安联网备案在开通后 30 日内办理，不在此项必填）。
 * - 短信：渠道可用（后台配置已打开且无错误，或沿用服务器环境变量）。必做。
 * - 告警机器人：渠道可用即完成。多人管理时必做；单管理员模式下短信、邮件都已可用时为可选（可以以后再接，
 *   待办超期、核对不平、风控告警仍在后台铃铛与待办中提醒）。
 * - 在线支付（微信支付或支付宝任一可用）、邮件、AI 安全护栏：可选（可以先不开；护栏默认关闭）。
 * - 模型目录与服务费：至少 1 个启用的模型，且平台默认服务费规则已生效。
 * - 在售挂牌：至少 1 个在售挂牌。已完成时「查看」进上架审核 › 在售，未完成时进待审核。
 * - 后台账号安全：所有启用的后台账号都已绑定两步验证、且不再使用初始密码。
 */

export type SetupStatus = 'done' | 'todo' | 'optional'

export interface SetupChannel {
  code: string
  enabled: boolean
  source: 'db' | 'env' | 'none'
  error: string
  has_enabled: boolean
  values?: Record<string, string>
}

export interface SetupStaff {
  status?: 'active' | 'disabled'
  totp_bound?: boolean
  must_change_password?: boolean
}

export interface SetupInput {
  /** 系统设置：键 → 值；null = 没读到 */
  settings: Record<string, unknown> | null
  channels: SetupChannel[] | null
  /** 启用的模型数 */
  enabledModels: number | null
  /** 平台默认服务费规则是否已生效 */
  platformFeeInEffect: boolean | null
  /** 在售挂牌数 */
  listedListings: number | null
  staff: SetupStaff[] | null
  /** 单管理员模式（stores/admin-session singleAdmin）；不传按多人管理 */
  singleAdmin?: boolean
}

export interface SetupItem {
  key: string
  title: string
  status: SetupStatus
  /** 未完成（或可选未开通）时的后果；已完成时为现状说明 */
  note: string
  /** 「去填写」直达 */
  to: string
}

const filled = (v: unknown) => typeof v === 'string' && v.trim() !== ''
const obj = (v: unknown): Record<string, unknown> => (v && typeof v === 'object' && !Array.isArray(v) ? (v as Record<string, unknown>) : {})

/** 渠道是否可用：后台打开且无错误，或没打开但沿用服务器环境变量；不带开关的渠道（站点信息）恒为可用 */
export function channelReady(ch: SetupChannel | undefined | null): boolean {
  if (!ch) return false
  if (!ch.has_enabled) return true
  if (ch.enabled) return ch.source === 'db' && !ch.error
  return ch.source === 'env'
}

const NO_DATA = '数据未能读取，请刷新后重试。'

/** 告警机器人是否可选：单管理员模式，且短信、邮件都已可用（与 setup_status.go setupRobotOptional 同口径） */
export function robotOptional(singleAdmin: boolean, smsReady: boolean, emailReady: boolean): boolean {
  return singleAdmin && smsReady && emailReady
}

export function setupItems(input: SetupInput): SetupItem[] {
  const s = input.settings
  const ch = (code: string) => input.channels?.find((c) => c.code === code)
  const settingsKnown = s !== null
  const channelsKnown = input.channels !== null
  const out: SetupItem[] = []
  const push = (key: string, title: string, known: boolean, ok: boolean, optional: boolean, doneNote: string, todoNote: string, to: string) =>
    out.push({ key, title, status: ok ? 'done' : optional && known ? 'optional' : 'todo', note: !known ? NO_DATA : ok ? doneNote : todoNote, to })

  // 1 运营主体
  const op = obj(s?.operator_entity)
  push('operator', '运营主体', settingsKnown,
    filled(op.name) && filled(op.uscc) && filled(op.address) && (filled(op.phone) || filled(op.email)), false,
    '协议正文、页脚与发票按已填的主体信息显示。',
    '协议正文、页脚与发票缺少统一社会信用代码、住所或联系方式，不满足经营者信息公示要求。',
    '/admin/settings?tab=basic&section=operator')
  // 2 对公收款账户
  const payee = obj(s?.offline_payee)
  push('payee', '对公收款账户', settingsKnown,
    (filled(payee.name) || filled(op.name)) && filled(payee.bank) && filled(payee.account), false,
    '买家对公转账充值时显示平台收款账户。',
    '买家无法对公转账充值，充值页与计费细则只能提示联系平台财务。',
    '/admin/settings?tab=basic&section=payee')
  // 3 平台开票信息
  const inv = obj(s?.platform_invoice_info)
  push('invoice', '平台开票信息', settingsKnown,
    filled(inv.name) && filled(inv.tax_no) && filled(inv.address_phone) && filled(inv.bank_account), false,
    '卖家结算开票与采购发票查验按已填的购买方信息核对。',
    '卖家结算时无法按完整抬头开具发票，采购发票查验缺少购买方信息。',
    '/admin/settings?tab=basic&section=invoice')
  // 4 备案与许可
  const site = ch('site')?.values ?? {}
  push('filing', '备案与许可', channelsKnown,
    filled(site.icp_no) && filled(site.vats_no), false,
    '页脚公示 ICP 备案号与增值电信业务经营许可证号。',
    '页脚不显示 ICP 备案号或增值电信业务经营许可证号，不满足网站公示要求。',
    '/admin/settings?tab=basic&section=filing')
  // 5 告警机器人
  push('robots', '告警机器人', channelsKnown, channelReady(ch('robots')), robotOptional(input.singleAdmin === true, channelReady(ch('sms')), channelReady(ch('email'))),
    '系统异常、核对不平与待办超期会推送到值班群。',
    '未启用时，服务器运行告警（服务中断、磁盘、引擎异常）只进后台铃铛，并在邮件推送已开通时发送到告警接收邮箱，不推送到值班群；待办超期、核对不平、风控告警仍在后台铃铛与待办中提醒。',
    '/admin/settings?tab=channels&channel=robots')
  // 6 短信
  push('sms', '短信', channelsKnown, channelReady(ch('sms')), false,
    '注册、登录与找回密码可正常发送验证码。',
    '短信未开通时新用户无法注册，已有用户无法使用验证码登录或找回密码。',
    '/admin/settings?tab=channels&channel=sms')
  // 7 在线支付（可选）
  push('payment', '在线支付', channelsKnown, channelReady(ch('wechat_pay')) || channelReady(ch('alipay')), true,
    '买家可使用微信支付或支付宝在线充值。',
    '未开通时买家只能对公转账充值，到账需人工确认。',
    `/admin/settings?tab=channels&channel=${channelReady(ch('wechat_pay')) || !channelReady(ch('alipay')) ? 'wechat_pay' : 'alipay'}`)
  // 8 邮件（可选）
  push('email', '邮件', channelsKnown, channelReady(ch('email')), true,
    '余额预警、对账单等通知同时发送邮件。',
    '未开通时通知只发送站内消息，不发送邮件。',
    '/admin/settings?tab=channels&channel=email')
  // 9 AI 安全护栏（可选）
  push('guard', 'AI 安全护栏', channelsKnown, channelReady(ch('guard')), true,
    '内容安全第二层检查已接入，抽检或全量在「内容安全」中切换。',
    '未接入时内容安全仅使用本地词库检查。',
    '/admin/settings?tab=channels&channel=guard')
  // 10 模型目录与服务费
  const catalogKnown = input.enabledModels !== null && input.platformFeeInEffect !== null
  const hasModels = (input.enabledModels ?? 0) > 0
  push('catalog', '模型目录与服务费', catalogKnown, hasModels && input.platformFeeInEffect === true, false,
    '模型目录已有启用的模型，平台默认服务费率已生效。',
    !hasModels ? '模型目录中没有启用的模型，买家看不到可购模型，卖家无法挂牌。' : '平台默认服务费率未生效，成交无法按规则计收服务费。',
    hasModels && input.platformFeeInEffect === false ? '/admin/models?tab=fees' : '/admin/models')
  // 11 在售挂牌
  push('listings', '在售挂牌', input.listedListings !== null, (input.listedListings ?? 0) > 0, false,
    `当前有 ${input.listedListings ?? 0} 个在售挂牌。`,
    '没有在售挂牌时，买家调用无可用供给，请求会失败。',
    (input.listedListings ?? 0) > 0 ? '/admin/reviews?tab=listed' : '/admin/reviews?tab=pending')
  // 12 后台账号安全
  const active = (input.staff ?? []).filter((x) => x.status !== 'disabled')
  const weak = active.filter((x) => !x.totp_bound || x.must_change_password)
  push('staff', '后台账号安全', input.staff !== null, active.length > 0 && weak.length === 0, false,
    '所有启用的后台账号均已绑定两步验证并修改初始密码。',
    `有 ${weak.length} 个后台账号未绑定两步验证或仍使用初始密码，存在被盗用的风险。`,
    '/admin/staff')
  return out
}

export interface SetupProgress {
  /** 已完成或可选的项数 */
  ready: number
  total: number
  /** 未完成（必做）的项 */
  missing: SetupItem[]
  complete: boolean
}

export function setupProgress(items: SetupItem[]): SetupProgress {
  const missing = items.filter((i) => i.status === 'todo')
  return { ready: items.length - missing.length, total: items.length, missing, complete: missing.length === 0 }
}

/** 工作台进度条的一行文字：「上线准备 7/12 · 还差：对公收款账户、短信…」 */
export function progressText(p: SetupProgress, max = 3): string {
  if (p.complete) return `上线准备 ${p.ready}/${p.total} · 已全部完成`
  const names = p.missing.map((i) => i.title)
  return `上线准备 ${p.ready}/${p.total} · 还差：${names.slice(0, max).join('、')}${names.length > max ? '…' : ''}`
}

export const SETUP_STATUS_TEXT: Record<SetupStatus, string> = { done: '已完成', todo: '未完成', optional: '可选' }
