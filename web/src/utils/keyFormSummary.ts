/**
 * 创建 / 编辑 Key 弹窗默认只显示「名称」，其余字段收进「高级设置」，收起时显示一行摘要，
 * 例如「不限额度 · 全部模型 · 永不过期」；另有非默认设置的逐项追加（周期额度、来源、IP 白名单、并发、速率、预警、备注）。
 */
// 不引 keyBudget（node --test 直接跑本文件）：周期名与 keyBudget.PERIOD_OPTIONS 一致
const PERIOD_LABEL: Record<string, string> = { day: '每天', week: '每周', month: '每月' }

export interface KeyFormSummaryInput {
  quotaMode: 'unlimited' | 'custom'
  quotaYuan: string
  period: string
  periodYuan: string
  modelMode: 'all' | 'some'
  models: string[]
  expiryMode: 'never' | '30' | '90' | 'custom'
  expiryDate: string
  officialOnly: boolean
  ipMode: 'any' | 'some'
  ipCount: number
  concMode: 'none' | 'custom'
  concValue?: number
  rpm?: number
  tpm?: number
  thresholds: number[]
  remark: string
}

const DEFAULT_THRESHOLDS = [80, 100]

export function keyFormSummary(f: KeyFormSummaryInput): string {
  const parts: string[] = []
  parts.push(f.quotaMode === 'custom' && f.quotaYuan.trim() ? `总额度 ¥${f.quotaYuan.trim()}` : '不限额度')
  parts.push(f.modelMode === 'some' ? `${f.models.length} 个模型` : '全部模型')
  if (f.expiryMode === 'never') parts.push('永不过期')
  else if (f.expiryMode === 'custom') parts.push(f.expiryDate ? `${f.expiryDate} 过期` : '自定义过期日期')
  else parts.push(`${f.expiryMode} 天后过期`)
  if (f.period !== 'none') parts.push(`${PERIOD_LABEL[f.period] ?? f.period}${f.periodYuan.trim() ? ` ¥${f.periodYuan.trim()}` : ''}`)
  if (f.officialOnly) parts.push('只用官方直连')
  if (f.ipMode === 'some') parts.push(`IP 白名单 ${f.ipCount} 条`)
  if (f.concMode === 'custom' && f.concValue != null) parts.push(`并发 ${f.concValue}`)
  if (f.rpm != null || f.tpm != null) parts.push('已设速率上限')
  const th = [...f.thresholds].sort((a, b) => a - b)
  if (th.length === 0) parts.push('不预警')
  else if (th.join(',') !== DEFAULT_THRESHOLDS.join(',')) parts.push(`预警 ${th.map((x) => `${x}%`).join('、')}`)
  if (f.remark.trim()) parts.push('有备注')
  return parts.join(' · ')
}

/** 这些校验错误出在「高级设置」里的字段：有任何一个时自动展开 */
export const ADVANCED_ERROR_KEYS = ['quota', 'periodLimit', 'models', 'expiry', 'ip', 'conc', 'rpm', 'tpm', 'thresholds', 'remark'] as const
