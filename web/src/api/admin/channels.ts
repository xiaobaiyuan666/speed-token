/**
 * 渠道与站点（「渠道与告警在后台配置」）：短信、在线支付（微信、支付宝）、告警与员工通知机器人、站点信息（页脚公示）、
 * 阿里云 AI 安全护栏、邮件推送。仅超管。字段以后端为准：server/internal/admin/channels.go、server/internal/platform/chancfg/spec.go。
 *
 * 密钥只写不读：GET 只返回每个密钥字段「已设置 / 未设置」与修改时间；PUT 时 secrets 里给的才替换，clear_secrets 里的才清除，
 * 不传的保持原样。页面不缓存、不回显任何密钥（输入框提交后立即清空）。
 */
import { http, p, type RequestOptions } from '../http'
import type { ISOTime } from '../types'

export type ChannelCode = 'sms' | 'wechat_pay' | 'alipay' | 'robots' | 'guard' | 'email' | 'site'

export interface ChannelField {
  name: string
  label: string
  hint?: string
  /** 密钥：加密保存，只写不读 */
  secret: boolean
  /** 多行（私钥、证书） */
  pem?: boolean
  /** 打开渠道时必填 */
  required?: boolean
  /** 只能取这几个值（空串 = 不填） */
  options?: string[]
  /** 生效条件，如 "mode=smtp" / "mode!=smtp"，多个用 & 连接；不生效时隐藏、不算必填 */
  when?: string
  /** 从访问凭证库选择（值为服务商，如 aliyun）；字段值是凭证 ID，空 = 在本渠道单独填写 */
  credential?: string
}

export interface ChannelSecretState {
  set: boolean
  updated_at: ISOTime | null
}

export interface Channel {
  code: ChannelCode
  title: string
  group: string
  settings_key: string
  hint: string
  has_enabled: boolean
  /** 选择访问凭证的字段名（支持凭证库的渠道才有） */
  credential_field?: string
  testable: boolean
  fields: ChannelField[]
  enabled: boolean
  values: Record<string, string>
  secrets: Record<string, ChannelSecretState>
  /** 本进程现在用的配置来源：db 后台配置、env 环境变量、none 未接入 */
  source: 'db' | 'env' | 'none'
  /** 「当前生效来源」的正式名称：后台配置 / 环境变量 / 未配置 */
  source_label?: string
  /** 本进程另有按环境变量构造的客户端：后台关闭或配置不可用时会回落到它 */
  env_configured?: boolean
  /** 后台打开了却用不了的原因 */
  error: string
  updated_at: ISOTime | null
  updated_by: string | null
}

export interface ChannelSave {
  enabled?: boolean
  values?: Record<string, string>
  secrets?: Record<string, string>
  clear_secrets?: string[]
  reason?: string
}

export interface ChannelTestReq {
  phone?: string
  to?: string
  target?: 'alert' | 'finance' | 'staff'
}

export const getChannels = (opts?: RequestOptions) => http.get<{ items: Channel[] }>('/admin/channels', opts)
export const putChannel = (code: ChannelCode, body: ChannelSave, opts?: RequestOptions) => http.put<Channel>(p`/admin/channels/${code}`, body, opts)
export const testChannel = (code: ChannelCode, body: ChannelTestReq, opts?: RequestOptions) =>
  http.post<{ ok: boolean; message: string }>(p`/admin/channels/${code}/test`, body, opts)
/** 查看一个已保存的密钥：每次都要当场输入两步验证码（超管；审计只记字段名） */
export const revealChannelSecret = (code: ChannelCode, body: { field: string; otp: string }, opts?: RequestOptions) =>
  http.post<{ field: string; value: string }>(p`/admin/channels/${code}/reveal`, body, opts)

/** 访问凭证库（阿里云 AccessKey，备注区分用途）。Secret 只在查看接口里返回 */
export interface Credential {
  id: string
  provider: 'aliyun'
  name: string
  access_key_id: string
  secret_set: boolean
  /** 选用它的渠道代码 */
  used_by: ChannelCode[]
  updated_at: ISOTime
  updated_by: string | null
}

export interface CredentialSave {
  provider?: 'aliyun'
  name: string
  access_key_id: string
  /** 新建必填；修改时空串 = 不改 */
  access_key_secret: string
}

export const getCredentials = (opts?: RequestOptions) => http.get<{ items: Credential[] }>('/admin/credentials', opts)
export const createCredential = (body: CredentialSave, opts?: RequestOptions) => http.post<{ items: Credential[] }>('/admin/credentials', body, opts)
export const updateCredential = (id: string, body: CredentialSave, opts?: RequestOptions) =>
  http.put<{ items: Credential[] }>(p`/admin/credentials/${id}`, body, opts)
export const deleteCredential = (id: string, opts?: RequestOptions) => http.del<{ items: Credential[] }>(p`/admin/credentials/${id}`, opts)
export const revealCredential = (id: string, body: { otp: string }, opts?: RequestOptions) =>
  http.post<{ id: string; access_key_id: string; access_key_secret: string }>(p`/admin/credentials/${id}/reveal`, body, opts)
