/**
 * 文档「错误码」表。一处数据、三方对齐（web/tests/docs.test.ts 核对）：
 *   - 中文含义取 web/src/api/errors.ts 的 ERROR_MESSAGES（渲染时传入，不在这里重复写）；
 *   - HTTP 状态与 server/internal/platform/httpx/errors.go 的 defaultStatus 一致；
 *   - 推理接口「处理方法」与 server/internal/platform/httpx/help.go 的 fix 文案逐字一致（错误体 help 字段指向的页面同 help.go 的 path）。
 * 新增错误码：先改后端 httpx 与 errors.ts，再在这里补一行；单测会提示漏了哪一个。
 */

export interface ErrorDoc {
  code: string
  status: number
  /** 常见触发场景（按网关实际文案归纳） */
  when: string
  /** 处理方法；推理接口的码与 help.go 的 fix 一致 */
  fix: string
  /** 错误体 help 字段给的控制台页面（同 help.go 的 path；没有页面的为空） */
  help?: string
}

/** 推理接口（/v1/*）会返回的错误码，按 HTTP 状态排序 */
export const V1_ERRORS: ErrorDoc[] = [
  {
    code: 'invalid_request',
    status: 400,
    when: '请求体不是合法 JSON、缺少 model、max_tokens 不是正整数或超过模型输出上限、/v1/messages 缺少 max_tokens、对话模型调了向量接口（或反过来）、向量 / 重排开了 stream、/v1/responses 带了按次收费的内置工具、查询接口日期格式不对',
    fix: '请求参数有误（如缺少 model、max_tokens 超过模型上限），请按错误提示修改',
  },
  {
    code: 'content_blocked',
    status: 400,
    when: '请求内容（system、各轮消息、工具调用与定义）或模型正在生成的内容未通过内容安全检查：输入命中时不转发、不计费；流式输出命中时收到错误分片后流结束，非流式直接返回 400，按上游实际用量计费；错误里只有固定提示和请求 ID',
    fix: '内容未通过内容安全检查，请修改后重试；如有异议，可凭请求 ID 申请人工复核',
    help: '/buy/usage',
  },
  {
    code: 'invalid_api_key',
    status: 401,
    when: '没带 Key、Key 写错、已停用、已过期、被平台拦截、所在项目已归档，或账号已停用',
    fix: '请检查 API Key 是否正确（以 sk-st- 开头、复制完整、前后无空格；重置后旧值立即失效）、是否已停用或过期，可在「API Key」页启用或新建',
    help: '/buy/keys',
  },
  {
    code: 'insufficient_balance',
    status: 402,
    when: '余额不足、账户欠款、余额不足以支付本次预估输入费用，或有退款申请正在处理',
    fix: '余额不足或账户欠款，请充值后重试；退款结算完成后自动恢复',
    help: '/wallet?action=recharge',
  },
  {
    code: 'gift_not_applicable',
    status: 402,
    when: '充值余额不够、只剩赠送余额，而该模型没有自营挂牌或指定的是第三方挂牌',
    fix: '赠送余额只能用于平台自营挂牌，充值后可使用全部挂牌',
    help: '/wallet?action=recharge',
  },
  {
    code: 'key_quota_exceeded',
    status: 403,
    when: '这把 Key 的总额度或周期额度（每天 / 每周 / 每月）用完，或 Key 所属项目的周期预算用完；周期类的提示里写明下次重置时间（北京时间）',
    fix: '该 API Key 额度已用尽，请在「API Key」页调整额度或更换 API Key',
    help: '/buy/keys',
  },
  {
    code: 'model_not_allowed',
    status: 403,
    when: 'Key 限定了可用模型，或 Key 所属项目限定了允许的模型，本次请求的模型不在范围内',
    fix: '该 API Key 未包含此模型，请在「API Key」页调整可用模型',
    help: '/buy/keys',
  },
  {
    code: 'self_listing_not_allowed',
    status: 403,
    when: '用「模型名@短码」指定了你自己的挂牌',
    fix: '不能调用自己的挂牌，请更换挂牌或去掉「@短码」使用智能路由',
    help: '/hall',
  },
  {
    code: 'route_preference_conflict',
    status: 403,
    when: '开了「只用官方直连」却指定了中转挂牌，或开了「只用自营挂牌」却指定了第三方卖家的挂牌',
    fix: '指定的挂牌与路由配置冲突，请调整路由配置或更换挂牌',
    help: '/buy/routing?adv=1',
  },
  {
    code: 'ip_not_allowed',
    status: 403,
    when: '调用方 IP 不在这把 Key 的 IP 白名单里',
    fix: '调用方 IP 不在该 API Key 的白名单内，请在「API Key」页添加',
    help: '/buy/keys',
  },
  {
    code: 'model_not_found',
    status: 404,
    when: '模型名不在模型目录里，或「@短码」不存在、挂牌未上架、短码不属于这个模型',
    fix: '模型名不正确或挂牌已下架，请在模型列表中复制正确的模型名',
    help: '/hall',
  },
  {
    code: 'not_found',
    status: 404,
    when: '请求的 /v1 路径不在开放清单里（网关只放行文档列出的接口，其余一律 404、不转发）；/v1/generation 查不到本 Key 的这次请求',
    fix: '接口地址或请求 ID 不正确，请在「快速开始」核对接入地址与接口路径；仅可查询该 API Key 发起的请求',
    help: '/start',
  },
  {
    code: 'quote_changed',
    status: 409,
    when: '指定挂牌的生效价与 X-ST-Expected-Price 不符，本次未转发、未扣费',
    fix: '刷新报价，确认价格后再使用新的价格版本',
  },
  {
    code: 'request_too_large',
    status: 413,
    when: '请求体超过平台上限（默认 4 MB）',
    fix: '请求体过大，请缩短输入或分批请求',
  },
  {
    code: 'rate_limit_exceeded',
    status: 429,
    when: '超过 Key 限速（平台默认与 Key 自定义 RPM 取更严）、Key 自定义 TPM、单 IP 限速、Key 并发上限、余额偏低时的并发限制，或查询接口每分钟 60 次；响应带 Retry-After',
    fix: '请求频率或并发超出限制，请降低频率；余额较低时并发会受限，充值后恢复',
    help: '/buy/keys',
  },
  {
    code: 'upstream_error',
    status: 502,
    when: '卖家上游返回错误，网关切换挂牌后仍失败（上游原文不透传）',
    fix: '上游服务暂时异常，未扣费，请稍后重试或更换挂牌',
    help: '/buy/usage?status=failed',
  },
  {
    code: 'no_official_listing',
    status: 503,
    when: '开了「只用官方直连」（账号、Key 或请求头 X-ST-Route: official-only），该模型当前没有可用的官方直连挂牌；不会改走中转',
    fix: '已开启「只用官方直连」，该模型暂无官方直连挂牌，请在设置处（API Key 的来源偏好、项目或路由配置）改为不限来源，或稍后重试',
    help: '/buy/routing?adv=1',
  },
  {
    code: 'no_native_listing',
    status: 503,
    when: '/v1/messages 没有 Anthropic 原生挂牌且平台关闭了协议转换；或 /v1/responses 的请求用到转不了的字段（previous_response_id 等），又没有原生支持 Responses 的挂牌',
    fix: '该模型暂无 Anthropic 原生协议挂牌，请改用 /v1/chat/completions',
    help: '/hall',
  },
  {
    code: 'no_clean_listing',
    status: 503,
    when: '该模型只剩附加提示词计入的挂牌而你没打开允许；或打开了，但输入加上附加提示词超出上下文长度',
    fix: '该模型仅有附加提示词由买家承担的挂牌，请在「路由配置」的高级设置中允许此类挂牌，或指定挂牌',
    help: '/buy/routing?adv=1',
  },
  {
    code: 'no_available_channel',
    status: 503,
    when: '该模型没有在售挂牌、只有你自己的挂牌、挂牌都不可用、被路由配置或能力筛空（提示写明是哪一项）、Key 自定义路由设为不回落且挂牌都不可用、API Key 尚未生效（创建后约 1 分钟）',
    fix: '该模型暂无可用挂牌，请稍后重试或更换模型',
    help: '/hall',
  },
  {
    code: 'content_check_unavailable',
    status: 503,
    when: '内容安全检查服务暂时不可用，请求未转发、未计费',
    fix: '内容安全检查服务暂时不可用，请求未转发、未扣费，请稍后重试',
  },
]

/** 控制台与管理端接口（网页里用，不是推理接口）也会遇到的错误码 */
export const CONSOLE_ERRORS: ErrorDoc[] = [
  { code: 'unauthorized', status: 401, when: '控制台登录已失效', fix: '重新登录' },
  { code: 'forbidden', status: 403, when: '已登录但没有权限', fix: '换有权限的账号，或联系管理员' },
  { code: 'csrf_failed', status: 403, when: '页面停留太久，防跨站令牌失效', fix: '刷新页面后重试' },
  { code: 'kyc_required', status: 403, when: '需要实名的操作（如开通卖出）', fix: '到「账号 › 实名认证」完成认证' },
  { code: 'seller_agreement_required', status: 403, when: '卖出相关操作前没签《卖家服务协议》', fix: '到卖家中心「卖家资料」签署协议' },
  { code: 'sensitive_consent_required', status: 403, when: '提交实名认证或收款账户前没有单独同意敏感个人信息的处理（或同意已超过 30 分钟、文本已更新）', fix: '在弹窗里阅读并点「同意并继续」后再提交' },
  { code: 'individual_settlement_disabled', status: 403, when: '个人卖家发起结算申请', fix: '把卖出收入转入余额使用' },
  { code: 'method_not_allowed', status: 405, when: '请求方式不对', fix: '核对接口的请求方式' },
  { code: 'conflict', status: 409, when: '状态已变化（如单子已被处理）或业务规则冲突', fix: '刷新后重试；提示里有具体原因的按提示改' },
  { code: 'idempotency_conflict', status: 409, when: '同一个 Idempotency-Key 提交了不同内容', fix: '刷新查看上一次提交的结果' },
  { code: 'overhead_not_measured', status: 409, when: '附加提示词尚未完成检测时，将挂牌改为「附加提示词由买家承担」', fix: '待检测完成后再修改' },
  { code: 'too_many_requests', status: 429, when: '控制台接口限频（如验证码发送过于频繁）', fix: '稍后再试' },
  { code: 'internal_error', status: 500, when: '服务内部错误', fix: '稍后重试；持续出现请带上请求 ID 联系平台' },
  { code: 'not_implemented', status: 501, when: '功能尚未开放', fix: '稍后重试' },
  { code: 'service_unavailable', status: 503, when: '依赖服务暂时不可用', fix: '稍后重试' },
  { code: 'sms_unavailable', status: 503, when: '短信服务暂不可用，无法发送验证码（注册、验证码登录、找回密码）', fix: '已设置密码的账号请使用账号登录，或联系客服' },
]

/** 前端自己生成的码（没拿到后端错误体），不在文档表里 */
export const CLIENT_ONLY_CODES = ['network_error', 'bad_response', 'timeout', 'aborted']

/** 只有管理端会遇到的码：不写进对外的开发者文档（提示仍由 errors.ts 显示） */
export const ADMIN_ONLY_CODES = ['password_change_required']

export interface ErrorRow extends ErrorDoc {
  meaning: string
}

/** 表格行：含义取 errors.ts 的中文提示（单一来源），没有登记的退回触发场景 */
export function errorRows(list: ErrorDoc[], messages: Record<string, string>): ErrorRow[] {
  return list.map((e) => ({ ...e, meaning: messages[e.code] ?? e.when }))
}
