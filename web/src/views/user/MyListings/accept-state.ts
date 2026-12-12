/**
 * 我的挂牌「接单状态」：一条挂牌原来同时显示挂牌状态、暂停原因、上架生效中、变更验真中、验真状态（其中也有「已暂停」）、
 * 近 1 小时档位共 4～5 种状态。这里合并成一个「能否接单」主状态，其余信息放进悬停详情（details）。
 *   接单中 / 流量降低 / 上架生效中 / 暂停（原因）/ 验真中 / 待人工审核 / 未上架（草稿、待补充、已驳回、已下架）
 * 纯函数，不引组件库，便于 node --test（tests/seller-ux2.test.ts）。
 */
import type { TagColor } from '@/utils/status'

export type AcceptKey = 'accepting' | 'reduced' | 'activating' | 'paused' | 'verifying' | 'pending_review' | 'not_listed'

export interface AcceptState {
  key: AcceptKey
  /** 标签文字 */
  label: string
  color: TagColor
  /** 跟在标签后面的一句原因（暂停原因、未上架的原因、流量降低的档位）；没有为空串 */
  reason: string
  /** 悬停里的其余信息（验真、变更验真、档位与成功率等），按重要程度排 */
  details: string[]
}

/** 用到的挂牌字段（SellerListing 的子集） */
export interface AcceptInput {
  status: string
  pause_reason?: string | null
  sub_status?: string | null
  verify_status?: string | null
  last_verified_at?: string | null
  quality_tier?: string | null
  route_tier?: string | null
  pending_change?: unknown
  active_review?: { type: string } | null
}

const VERIFY_DETAIL: Record<string, string> = {
  verified: '最近验真：通过',
  rechecking: '复验中',
  // 验真状态里原来也叫「已暂停」，与挂牌暂停不是一回事：这里写成验真层面的说法
  suspended: '「已验真」标记暂时撤下，重测通过后恢复',
}
const TIER_REASON: Record<string, string> = { degraded: '降权', fallback: '备用' }

/** 暂停原因的短句：「系统暂停：连通失败」→「连通失败」；卖家自己暂停 →「卖家暂停」。text 是 utils/status 的 PAUSE_REASON 文案 */
export function pauseShort(text: string): string {
  return text.replace(/^系统暂停：/, '')
}

export interface AcceptOptions {
  /** 暂停原因 → 文案（传 sell-utils 的 pauseText，即 PAUSE_REASON；这里不直接引，便于 node --test） */
  pauseText: (reason: string | null | undefined) => string
  /** 最近验真时间的说法（如「3 小时前」） */
  verifiedText?: string
}

export function acceptState(l: AcceptInput, opts: AcceptOptions): AcceptState {
  const details: string[] = []
  if (l.pending_change || l.active_review?.type === 'config_change') details.push('接入配置变更验真中，通过前旧配置照常服务')
  let v = l.verify_status ? VERIFY_DETAIL[l.verify_status] ?? '' : ''
  if (l.verify_status === 'rechecking' && l.status === 'listed') v += '（照常接单）'
  if (v && (l.verify_status !== 'verified' || l.last_verified_at)) details.push(l.verify_status === 'verified' && opts.verifiedText ? `${v} · ${opts.verifiedText}` : v)

  switch (l.status) {
    case 'listed': {
      if (l.sub_status === 'activating') return { key: 'activating', label: '上架生效中', color: 'blue', reason: '', details: ['审核已通过，下一分钟起接单', ...details] }
      const tier = l.quality_tier ?? (l.route_tier === 'fallback' ? 'fallback' : 'normal')
      if (TIER_REASON[tier]) {
        return {
          key: 'reduced',
          label: '流量降低',
          color: 'orange',
          reason: TIER_REASON[tier],
          details: [tier === 'fallback' ? '近 1 小时成功率偏低，只在其他挂牌都不可用时接收请求' : '近 1 小时成功率偏低，分到的请求减少', ...details],
        }
      }
      return { key: 'accepting', label: '接单中', color: 'green', reason: '', details }
    }
    case 'paused': {
      // 卖家自己暂停、平台采购联动的暂停（采购单结束自动恢复）用灰色；系统、运营暂停用红色
      const calm = l.pause_reason === 'seller' || (l.pause_reason ?? '').startsWith('po_')
      return { key: 'paused', label: '暂停', color: calm ? 'gray' : 'red', reason: pauseShort(opts.pauseText(l.pause_reason)) || '已暂停', details }
    }
    case 'verifying':
      return { key: 'verifying', label: '验真中', color: 'orange', reason: '', details: ['验真通过后自动上架', ...details] }
    case 'pending_review':
      return { key: 'pending_review', label: '待人工审核', color: 'orange', reason: '', details: ['平台人工确认，约 1 个工作日', ...details] }
    case 'rejected':
      return { key: 'not_listed', label: '未上架', color: 'red', reason: '已驳回', details }
    case 'delisted':
      return { key: 'not_listed', label: '未上架', color: 'gray', reason: '已下架', details }
    default:
      return { key: 'not_listed', label: '未上架', color: l.sub_status === 'need_more' ? 'orange' : 'gray', reason: l.sub_status === 'need_more' ? '待补充材料' : '草稿', details }
  }
}
