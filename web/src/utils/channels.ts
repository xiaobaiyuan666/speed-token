/**
 * 渠道与站点页面的纯函数：状态文案、保存请求的组装、必填检查。不依赖 import.meta，便于 node --test。
 * 密钥输入框里填了才替换，标了「清除」的才清除，没动的保持原样（页面不知道、也不显示原值）。
 */
import type { Channel, ChannelField, ChannelSave } from '../api/admin/channels'

/** 字段在当前表单值下是否生效（When 条件，与后端 chancfg.Field.Active 一致） */
export function fieldActive(f: Pick<ChannelField, 'when'>, values: Record<string, string>): boolean {
  if (!f.when) return true
  return f.when.split('&').every((cond) => {
    const neq = cond.split('!=')
    if (neq.length === 2) return (values[neq[0]] ?? '') !== neq[1]
    const [k, v] = cond.split('=')
    return (values[k] ?? '') === (v ?? '')
  })
}

/** 状态标签：后台配置生效中 / 后台已打开但不可用 / 使用服务器环境变量 / 未接入 */
export function channelStatus(ch: Pick<Channel, 'code' | 'enabled' | 'source' | 'error' | 'has_enabled'>): { text: string; tone: 'green' | 'red' | 'blue' | 'gray' } {
  if (!ch.has_enabled) return { text: '已保存即生效', tone: 'green' }
  if (ch.enabled && ch.source === 'db') return { text: '后台配置生效中', tone: 'green' }
  if (ch.enabled) return { text: '已打开但不可用', tone: 'red' }
  if (ch.source === 'env') return { text: '使用服务器环境变量', tone: 'blue' }
  return { text: '未接入', tone: 'gray' }
}

const SOURCE_LABELS: Record<Channel['source'], string> = { db: '后台配置', env: '环境变量', none: '未配置' }

/**
 * 「当前生效来源」：label 是正式名称（后端 source_label，旧接口没有时按 source 推出）；
 * note 是说明小字：后台生效但服务器另有环境变量配置时提示「关闭后台配置会回落」，回落到环境变量时说明原因。
 */
export function channelSource(ch: Pick<Channel, 'source' | 'source_label' | 'env_configured' | 'enabled' | 'has_enabled'>): { label: string; note: string } {
  const label = ch.source_label || SOURCE_LABELS[ch.source] || '未配置'
  let note = ''
  if (ch.source === 'db' && ch.env_configured && ch.has_enabled) note = '服务器上另有环境变量配置：关闭后台配置或配置不可用时会改用它'
  else if (ch.source === 'env') note = ch.enabled ? '后台配置不可用，当前改用服务器环境变量' : '后台未启用，当前使用服务器环境变量'
  return { label, note }
}

export interface ChannelForm {
  enabled: boolean
  values: Record<string, string>
  /** 新填的密钥（空串 = 不改） */
  secrets: Record<string, string>
  /** 要清除的密钥字段 */
  clear: Record<string, boolean>
}

/** 由接口数据得到编辑表单的初值（密钥输入框一律为空） */
export function initialForm(ch: Channel): ChannelForm {
  const values: Record<string, string> = {}
  const secrets: Record<string, string> = {}
  const clear: Record<string, boolean> = {}
  for (const f of ch.fields) {
    if (f.secret) {
      secrets[f.name] = ''
      clear[f.name] = false
    } else values[f.name] = ch.values[f.name] ?? ''
  }
  return { enabled: ch.has_enabled ? ch.enabled : true, values, secrets, clear }
}

/** 组装 PUT 请求：只带填了的密钥；清除与替换互斥（填了新值就不清除） */
export function buildSave(ch: Channel, form: ChannelForm, reason = ''): ChannelSave {
  const out: ChannelSave = { values: {}, secrets: {}, clear_secrets: [] }
  if (ch.has_enabled) out.enabled = form.enabled
  for (const f of ch.fields) {
    if (!f.secret) {
      out.values![f.name] = (form.values[f.name] ?? '').trim()
      continue
    }
    if (!fieldActive(f, form.values)) continue // 切换发送方式后隐藏的密钥不提交（已保存的保持原样）
    const v = form.secrets[f.name] ?? ''
    if (v.trim()) out.secrets![f.name] = f.pem ? v : v.trim()
    else if (form.clear[f.name] && ch.secrets[f.name]?.set) out.clear_secrets!.push(f.name)
  }
  if (reason.trim()) out.reason = reason.trim()
  return out
}

/** 打开渠道时还缺的必填项（中文名）；关着时不检查 */
export function missingRequired(ch: Channel, form: ChannelForm): string[] {
  if (ch.has_enabled && !form.enabled) return []
  const miss: string[] = []
  for (const f of ch.fields) {
    if (!f.required || !fieldActive(f, form.values)) continue
    if (f.secret) {
      const willHave = (form.secrets[f.name] ?? '').trim() !== '' || (ch.secrets[f.name]?.set && !form.clear[f.name])
      if (!willHave) miss.push(f.label)
    } else if (!(form.values[f.name] ?? '').trim()) miss.push(f.label)
  }
  return miss
}

/** 机器人种类的中文名 */
export const ROBOT_KIND_TEXT: Record<string, string> = { '': '不填', wecom: '企业微信', dingtalk: '钉钉', feishu: '飞书' }

/** 选项的中文名：按字段名区分（同一个空串在不同字段含义不同） */
const FIELD_OPTION_TEXT: Record<string, Record<string, string>> = {
  mode: { '': 'API 接口（AccessKey）', smtp: 'SMTP（465 端口，SSL 加密）' },
  smtp_host: { '': 'smtpdm.aliyun.com（默认）' },
}
export function optionText(field: string, v: string): string {
  return FIELD_OPTION_TEXT[field]?.[v] ?? ROBOT_KIND_TEXT[v] ?? v
}
