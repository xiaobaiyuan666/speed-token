import type { GradeDisputeCase, GradeDisputes } from '@/api/admin/trust'
import type { GradeCriterion } from '@/api/trust'

type Metric = Pick<GradeCriterion, 'key' | 'sample_n' | 'value' | 'excluded' | 'watch_hit' | 'insufficient'>

/** 笔数与比例分别判定。列表含被剔除的整案，且会翻页，不能用当前页重算。 */
export function disputeImpact(criteria: Metric[], page?: Pick<GradeDisputes, 'total'>) {
  const count = criteria.find(c => c.key === 'dispute_upheld')
  const rate = criteria.find(c => c.key === 'dispute_upheld_rate')
  if (!count || !rate || count.excluded || rate.excluded || count.value == null) return null
  return {
    counted: count.sample_n,
    upheld: count.value,
    excluded: page ? page.total - count.sample_n : null,
    rate: rate.insufficient ? null : rate.value,
    hits: [count.watch_hit && '成立笔数', !rate.insufficient && rate.watch_hit && '成立比例'].filter(Boolean).join('、'),
  }
}

export function caseImpact(item: Pick<GradeDisputeCase, 'excluded_by' | 'status'>) {
  if (item.excluded_by === 'listing') return '申诉剔除 · 涉及挂牌'
  if (item.excluded_by === 'period') return '申诉剔除 · 调用时段'
  return item.status === 'rejected' ? '仅计入结案' : '计入结案与成立'
}
