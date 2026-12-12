/**
 * 法律合规文案与小工具。纯函数，不依赖 import.meta，便于 node --test。
 *
 * 文案里属于协议条款、需要持证律师 / 税务师签字的部分不写死在这里：协议正文由运营在管理端登记，
 * 补充条款在系统设置 agreement_clauses（待复核）。这里只放页面上的提示、摘要与单独同意弹窗的内容，
 * 都是平台现行规则的如实说明；改动时同时改版本号（签署记录、同意记录会存版本）。
 */

// ---------------- 协议摘要（签署时展示的重点条款提示；合同编通则解释第 10 条：只有勾选不足以证明尽到提示义务）

/** 协议摘要版本：签署记录 agreement_signatures.summary_version 存它。改了下面任何一条都要换版本号 */
export const AGREEMENT_SUMMARY_VERSION = 'sum-20261130'

export type SummaryKind = 'register' | 'seller' | 'procurement'

/** 各签署场景的重点条款提示（待律师复核：以协议正文为准，这里只摘平台现行规则） */
export const AGREEMENT_SUMMARY: Record<SummaryKind, string[]> = {
  register: [
    '按量计费，以调用时标价为准；涨价提前 72 小时公示，不接受可申请退回未用完的充值。',
    '赠送余额（体验额度、兑换码、邀请奖励）只能用于平台自营模型，不可退、提现或转让。',
    '对外传播或据此提供服务的，须自行标注「AI 生成」并依法备案或登记。',
    '请求中不要放敏感个人信息和重要数据；请求会交给所选卖家及其上游处理。',
    '未通过内容安全检查的请求会被拦截；平台不存正文，仅被拦截的那次加密保存 6 个月。',
  ],
  seller: [
    '平台会依法向税务机关报送你的身份信息和收入信息（《互联网平台企业涉税信息报送规定》）。',
    '卖出收入按月出对账单结算；质量违约按平台公示的认定程序处理，处理结果会公示。',
    '不得超出你声明的范围留存、使用或向他人提供买家的请求内容。',
  ],
  procurement: [
    '采购价、付款方式、质量考核与扣款以本采购单和《平台采购协议》为准。',
    '平台会依法向税务机关报送你的身份信息和收入信息（《互联网平台企业涉税信息报送规定》）。',
  ],
}

// ---------------- 正文留存与内容安全

/**
 * 正文留存的统一说法（隐私提示条兜底、抽屉、Playground 与创建 Key 的确认、说明共用）。
 * 改动时同时改 RELAY_PRIVACY_NOTICE_VERSION、devseed 的 relay_privacy 文案与 deploy/prod/init-import.example.json 的披露文案。
 */
export const BODY_RETENTION_NOTE = '平台不保存请求和响应正文；内容未通过内容安全检查时，加密保存该次内容 6 个月，用于依法处置。'

/** 隐私提示条兜底文案（/api/market/notices 读不到时用） */
export const RELAY_PRIVACY_TEXT =
  '请求内容会经过所选卖家的接口及其上游。平台不保存请求和响应正文（内容未通过内容安全检查时，加密保存该次内容 6 个月，用于依法处置），但无法保证卖家及其上游不留存。处理敏感数据时可只用官方直连挂牌。'

/** 披露文案版本（disclosure_versions.version；开发种子 relay_privacy 同号）。提示条收起状态按版本记，新版本会重新显示 */
export const RELAY_PRIVACY_NOTICE_VERSION = 'cs-20261121'

/** 争议证据范围：命中留存的正文不作争议证据 */
export const DISPUTE_EVIDENCE_NOTE = '平台不保存正文（内容安全命中加密留存的内容只用于依法处置，不作争议证据）'

/**
 * 隐私政策「内容安全」补充条款文案（与迁移 20261128000601 定稿后的 agreement_clauses.content_safety 一致；去掉了草稿标记）。
 * 隐私政策正文用 {{clause.content_safety}} 引用；这里留一份给测试核对要点：受托方、目的、保存期、HMAC 标识。
 */
export const CONTENT_SAFETY_CLAUSE =
  '【内容安全】为履行生成式人工智能服务提供者的内容管理义务，{{operator.name}}对你发送的请求内容和模型生成的内容进行内容安全检查：先由平台自有敏感词库在本地检查，必要时委托内容安全服务商（阿里云计算有限公司，阿里云 AI 安全护栏）检查。委托检查时只传送待检查的文本和你的账号标识的不可逆摘要（HMAC），不传送手机号、姓名等身份信息；服务商只为本次检查处理该内容。平台不保存请求和响应正文；内容未通过检查时，该次请求内容和截至中断时已生成的内容加密保存 6 个月，仅用于复核与依法处置，查看须经两名工作人员审批并留痕，期满删除（依法保全的除外），不用于争议裁决、模型训练或其他目的。'

// ---------------- 敏感个人信息单独同意（个人信息保护法第 28、29 条；网络交易监督管理办法第 13 条）

export type ConsentScene = 'kyc' | 'payout'

export interface ConsentContent {
  /** 同意文本版本：sensitive_pi_consents.version 存它，改文案要换版本号，并同步改服务端 signing.ConsentVersions（服务端只放行当前版本的同意） */
  version: string
  title: string
  /** 逐项列出（网络交易监督管理办法第 13 条：逐项列示） */
  rows: { label: string; value: string }[]
  /** 不同意的后果 */
  refuse: string
}

/**
 * 服务端缺少有效单独同意时的错误码（403，next = sensitive_consent；server/internal/platform/signing/consent.go）。
 * 服务端只认当前版本、30 分钟内、未撤回的同意：页面停留太久或同意记录没写成，提交会被拒，页面据此重新弹出同意弹窗。
 */
export const CONSENT_REQUIRED_CODE = 'sensitive_consent_required'

/** 提交接口的错误是否为「缺少单独同意」（传 ApiError 或任意值） */
export function needsSensitiveConsent(e: unknown): boolean {
  return typeof e === 'object' && e !== null && (e as { code?: unknown }).code === CONSENT_REQUIRED_CODE
}

export const SENSITIVE_CONSENT: Record<ConsentScene, ConsentContent> = {
  kyc: {
    version: 'spi-kyc-20261128',
    title: '敏感个人信息处理单独同意（实名认证）',
    rows: [
      { label: '处理者', value: '{operator}（本站运营者）' },
      { label: '收集的敏感个人信息', value: '身份证件号码、证件有效期、证件影像（企业实名另含法定代表人姓名与身份证号、营业执照、经办人授权书）' },
      { label: '目的', value: '核验你的真实身份，用于开通卖出、超额充值、结算与开票，以及依法履行平台的身份核验与报送义务' },
      // 个人实名改为支付宝身份验证（刷脸）。人脸由支付宝在其 App 内采集与比对，本平台只收到「是否本人」的结果
      {
        label: '向第三方提供',
        value: '个人实名时，向支付宝（中国）网络技术有限公司提供你的姓名与身份证号，由你在支付宝 App 内刷脸确认本人；人脸信息由支付宝采集与比对，本平台不接收、不保存人脸图像，只获得核验是否通过的结果',
      },
      { label: '委托处理的服务商类别', value: '身份核验服务商（核对姓名与证件号是否一致）、云存储服务商（加密保存证件影像）' },
      { label: '保存期限', value: '卖家：退出平台后满 3 年；只为超额充值实名的买家：注销后 30 天或交易记录保存期满，取较晚者。到期删除' },
      { label: '处理方式', value: '证件号加密存储、页面脱敏显示，只有审核人员按需查看' },
    ],
    refuse: '不同意无法完成实名认证，也就不能开通卖出、超额充值和结算；浏览、购买与调用等其他功能不受影响。',
  },
  payout: {
    version: 'spi-payout-20261118',
    title: '敏感个人信息处理单独同意（收款账户）',
    rows: [
      { label: '处理者', value: '{operator}（本站运营者）' },
      { label: '收集的敏感个人信息', value: '银行账号、开户名、开户行' },
      { label: '目的', value: '核验收款账户与实名主体一致，向该账户支付结算款' },
      { label: '委托处理的服务商类别', value: '银行账户核验服务商（核对户名与账号）、付款银行（代发结算款）' },
      { label: '保存期限', value: '退出平台后满 3 年（交易记录法定保存期），到期删除' },
      { label: '处理方式', value: '账号加密存储，页面只显示后四位' },
    ],
    refuse: '不同意无法添加收款账户，也就不能申请结算；卖出收入仍可转入余额在本站消费，其他功能不受影响。',
  },
}

// ---------------- AI 生成内容标识（人工智能生成合成内容标识办法第 4、8、9 条，2025-09-01 施行）

/** 平台网页端（Playground、试调）展示模型输出时加的显式标识 */
export const AI_LABEL = '内容由 AI 生成'

// ---------------- 赠送余额（规范促销行为暂行规定第 5、13 条；财税 2019 年第 74 号公告第三条）

/** 赠送余额（体验额度、兑换码、邀请奖励）的使用限制：兑换码页、邀请页、注册页、钱包说明共用 */
export const GIFT_TERMS = '只能用于平台自营模型，不可退、不可提现、不可转让'

// ---------------- 价格展示（明码标价和禁止价格欺诈规定第 16、17、19 条；互联网平台价格行为规则第 12 条）

/** 「每次约 ¥x」的计算方式说明 */
export const PER_REQUEST_NOTE = '按平台实测的附加量估算，实际按用量计费'

export interface RefPriceLike {
  ref_price_in_micros_per_m?: number | string | null
  ref_price_out_micros_per_m?: number | string | null
  ref_currency?: string | null
  ref_fx_rate?: string | null
  ref_source?: string | null
  ref_date?: string | null
}

/** 去掉汇率尾部多余的 0：「7.200000」→「7.2」 */
export function fxText(fx: string | null | undefined): string {
  const t = (fx ?? '').trim()
  if (!t || !/^\d+(\.\d+)?$/.test(t)) return ''
  return t.includes('.') ? t.replace(/0+$/, '').replace(/\.$/, '') : t
}

/**
 * 划线「官方参考价」的出处说明：「来源 厂商官网公开价 · 采集于 2026-11-01 · 按 1 USD = 7.2 CNY 折算」。
 * 取不到官方价（输入、输出参考价都是 0）、没有来源或采集日期、外币标价没有汇率的，返回 null —— 这时页面不显示划线价。
 */
export function refPriceBasis(m: RefPriceLike | null | undefined): string | null {
  if (!m) return null
  const pin = Number(m.ref_price_in_micros_per_m ?? 0)
  const pout = Number(m.ref_price_out_micros_per_m ?? 0)
  if (!(pin > 0 || pout > 0)) return null
  const src = (m.ref_source ?? '').trim()
  const date = (m.ref_date ?? '').trim()
  if (!src || !date) return null
  const cur = (m.ref_currency ?? 'CNY').trim().toUpperCase() || 'CNY'
  let fx = '人民币标价，未折算'
  if (cur !== 'CNY') {
    const r = fxText(m.ref_fx_rate)
    if (!r) return null
    fx = `按 1 ${cur} = ${r} CNY 折算`
  }
  return `来源 ${src} · 采集于 ${date} · ${fx}`
}

/**
 * 参考价对外来源（短标签）的校验，与后端 catalog.CheckRefLabel 同口径：
 * 最长 40 字，不含网址与「核对」「再改」「待」等待办字样。合格返回 null，否则返回提示。
 */
export function refLabelProblem(s: string | null | undefined): string | null {
  const t = (s ?? '').trim()
  if (!t) return null
  if ([...t].length > 40) return '对外来源最长 40 字，只写短标签（例如「DeepSeek 官网」）；取价页地址、取价方式写进内部备注'
  if (/(https?:\/\/|www\.|[a-z0-9-]+\.(com|cn|ai|io|net|org|dev)\b)/i.test(t)) return '对外来源不能含网址，网址请写进内部备注'
  for (const w of ['核对', '再改', '待', 'TODO', 'todo', 'FIXME', 'TBD']) {
    if (t.includes(w)) return `对外来源不能含「${w}」等待办字样，待核对事项请写进内部备注`
  }
  return null
}

// ---------------- 模型备案号 / 上线编号（网信办 2026-01-09 公告：公示所用模型的名称和备案号或上线编号）

/** 备案号展示：有就原样，没有返回 null（页面标「未公示备案号」） */
export function filingText(no: string | null | undefined): string | null {
  const t = (no ?? '').trim()
  return t || null
}

export const NO_FILING_LABEL = '未公示备案号'
export const NO_FILING_HELP = '平台尚未取得该模型的生成式 AI 服务备案号或上线编号，暂不能公示；取得后在这里展示。'

/** 列表里的短写法：「厂商官网 · 2026-11-01 采集 · 按 7.2 折算」（取不到时 null，与 refPriceBasis 同口径） */
export function refPriceBasisShort(m: RefPriceLike | null | undefined): string | null {
  if (!refPriceBasis(m) || !m) return null
  const cur = (m.ref_currency ?? 'CNY').trim().toUpperCase() || 'CNY'
  const fx = cur === 'CNY' ? '人民币标价' : `按 ${fxText(m.ref_fx_rate)} 折算`
  return `${(m.ref_source ?? '').trim()} · ${(m.ref_date ?? '').trim()} 采集 · ${fx}`
}

/**
 * 价格下方的短标签「官方参考价 · 2026-11-01」。
 * 来源全文、汇率口径（refPriceBasis）只放悬停提示，不在价格下方平铺；取不到依据时 null（与 refPriceBasis 同口径，不显示划线价）。
 */
export function refPriceLabel(m: RefPriceLike | null | undefined): string | null {
  if (!refPriceBasis(m) || !m) return null
  return `官方参考价 · ${(m.ref_date ?? '').trim()}`
}
