/**
 * 网站备案信息：ICP 备案号与公安联网备案号的显示文案和官方查询链接。
 * 按《互联网信息服务管理办法》与工信部备案要求，ICP 备案号放在首页底部并链接到工信部备案管理系统；
 * 公安联网备案号（网站开通 30 天内办理）也放在页脚，链接到全国互联网安全管理服务平台，查询参数 code 是备案号里的数字。
 * 号码由构建时环境变量注入（web/src/config.ts：VITE_ICP_NO、VITE_PSB_NO；部署层对应 .env 的 ST_ICP_NO、ST_PSB_NO）。
 * 纯函数，不依赖 import.meta，便于 node --test。
 */

/** 工信部 ICP/IP 地址/域名信息备案管理系统 */
export const MIIT_BEIAN_URL = 'https://beian.miit.gov.cn/'
/** 全国互联网安全管理服务平台的公安备案查询页 */
export const MPS_BEIAN_BASE = 'https://beian.mps.gov.cn/#/query/webSearch'

export interface BeianLink {
  text: string
  href: string
}

/** ICP 备案号链接；未填返回 null（页面不显示，或由调用方显示占位） */
export function icpLink(no: string | undefined | null): BeianLink | null {
  const t = (no ?? '').trim()
  return t ? { text: t, href: MIIT_BEIAN_URL } : null
}

/** 公安备案号里的数字编码（如「浙公网安备33010602011771号」→ 33010602011771）；没有数字返回空串 */
export function psbCode(no: string | undefined | null): string {
  return ((no ?? '').match(/\d+/g) ?? []).join('')
}

/** 公安备案号链接：https://beian.mps.gov.cn/#/query/webSearch?code=<数字>；未填或没有数字时 href 退回查询首页 */
export function psbLink(no: string | undefined | null): BeianLink | null {
  const t = (no ?? '').trim()
  if (!t) return null
  const code = psbCode(t)
  return { text: t, href: code ? `${MPS_BEIAN_BASE}?code=${code}` : MPS_BEIAN_BASE }
}

/** 页脚要显示的备案链接（按 ICP、公安顺序；未填的不出现） */
export function beianLinks(icp: string | undefined | null, psb: string | undefined | null): BeianLink[] {
  return [icpLink(icp), psbLink(psb)].filter((x): x is BeianLink => x !== null)
}

/** 页脚的一段经营者信息：有 href 的显示为链接 */
export interface FooterItem {
  key: 'operator' | 'license' | 'vats' | 'complaint' | 'rules'
  text: string
  href?: string
}

export interface OperatorFooterInput {
  operatorName?: string | null
  licenseUrl?: string | null
  vatsNo?: string | null
  complaint?: string | null
  rulesUrl?: string | null
}

const trim = (s: string | null | undefined) => (s ?? '').trim()

/** 只允许 http(s) 绝对地址或站内路径，其他写法（javascript: 等）当作没填 */
export function safeHref(u: string | null | undefined): string {
  const t = trim(u)
  return /^https?:\/\//i.test(t) || (t.startsWith('/') && !t.startsWith('//')) ? t : ''
}

/** 投诉联系方式：像邮箱的链到 mailto:，像电话的链到 tel:，其他原样显示 */
export function complaintItem(c: string | null | undefined): FooterItem | null {
  const t = trim(c)
  if (!t) return null
  if (/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(t)) return { key: 'complaint', text: `投诉：${t}`, href: `mailto:${t}` }
  if (/^[\d\s+()-]{5,20}$/.test(t)) return { key: 'complaint', text: `投诉电话：${t}`, href: `tel:${t.replace(/[\s()-]/g, '')}` }
  return { key: 'complaint', text: `投诉：${t}` }
}

/**
 * 页脚投诉联系方式：系统设置 operator_entity 的电话（投诉电话）优先，其次邮箱，都没填才用构建参数 COMPLAINT_CONTACT。
 * 与协议正文渲染的运营主体联系方式同源。
 */
export function complaintContact(phone: string | null | undefined, email: string | null | undefined, fallback: string | null | undefined): string {
  return trim(phone) || trim(email) || trim(fallback)
}

/**
 * 页脚经营者信息：经营者全称（有亮照链接时链过去）· 增值电信业务经营许可证号（未取得不显示）·
 * 投诉电话或邮箱 · 规则中心。未填的不出现；全称缺省为示例网络科技有限公司。
 */
export function operatorFooter(i: OperatorFooterInput): FooterItem[] {
  const out: FooterItem[] = []
  const name = trim(i.operatorName) || '示例网络科技有限公司'
  const lic = safeHref(i.licenseUrl)
  out.push({ key: 'operator', text: `经营者：${name}` })
  if (lic) out.push({ key: 'license', text: '营业执照', href: lic })
  const vats = trim(i.vatsNo)
  if (vats) out.push({ key: 'vats', text: `增值电信业务经营许可证：${vats}` })
  const c = complaintItem(i.complaint)
  if (c) out.push(c)
  const rules = safeHref(i.rulesUrl)
  if (rules) out.push({ key: 'rules', text: '规则中心', href: rules })
  return out
}

/** 站点信息（后台「系统设置 › 渠道与站点 › 站点信息」，GET /api/agreements/operator 的 site） */
export interface SiteInfo {
  icp_no: string
  psb_no: string
  vats_no: string
  license_url: string
  complaint_contact: string
  rules_url: string
}

/** 页脚用的站点信息：后台填了的优先，没填的回落到构建参数（VITE_*），两边都没有为空串 */
export function mergeSite(api: Partial<SiteInfo> | null | undefined, fallback: Partial<SiteInfo>): SiteInfo {
  const pick = (k: keyof SiteInfo) => trim(api?.[k]) || trim(fallback[k])
  return {
    icp_no: pick('icp_no'),
    psb_no: pick('psb_no'),
    vats_no: pick('vats_no'),
    license_url: pick('license_url'),
    complaint_contact: pick('complaint_contact'),
    rules_url: pick('rules_url'),
  }
}
