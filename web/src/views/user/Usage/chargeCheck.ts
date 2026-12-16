import type { CallLog, CallLogDetail, ChargeCheck } from '../../../api/console/usage'
import type { DisputeReason } from '../../../api/console/disputes'

type Issue = ChargeCheck['issues'][number]
type ChargeRow = Pick<CallLog, 'status_code' | 'billing_state' | 'cost_micros'> &
  Partial<Pick<CallLog, 'client_disconnected' | 'error_code' | 'stream'>>

function disconnected(row: ChargeRow) {
  return row.client_disconnected || row.status_code === 499 || row.error_code?.toLowerCase() === 'client_disconnected'
}

function signal(row: ChargeRow): Issue | undefined {
  if (!row.billing_state.startsWith('charged') || !row.cost_micros) return
  const code = row.error_code?.toLowerCase()
  if (disconnected(row)) return 'client_disconnected'
  if (code === 'content_blocked') return 'output_blocked'
  if ((row.status_code ?? 0) >= 400) return 'status_error'
  if (code === 'content_check_unavailable') return 'output_blocked'
  if (row.stream && code) return 'stream_interrupted'
  if (code || (row.status_code != null && (row.status_code < 200 || row.status_code >= 300))) return 'response_error'
}

const labels: Record<Issue, string> = {
  status_error: '响应异常', response_error: '响应异常', client_disconnected: '中途断开',
  stream_interrupted: '流式中断', output_blocked: '输出检查中止',
  token_mismatch: '分词计数偏差', token_mismatch_estimate: '估算偏差',
}

export function responseIssue(row: ChargeRow) {
  const issue = signal(row)
  return issue ? labels[issue] : ''
}

function normalized(check: ChargeCheck) {
  return check.issues.map(code => code === 'status_error' && check.disconnected ? 'client_disconnected' : code)
}

export function checkLabels(check: ChargeCheck) {
  return normalized(check).map(code => labels[code] ?? '待核对')
}

function metering(code: Issue) {
  return code === 'token_mismatch' || code === 'token_mismatch_estimate'
}

// 复查账单时，即便 HTTP 仍为 200，也可能已经补录了中断或交付结果。
export function checkMatches(check: ChargeCheck, d: CallLogDetail) {
  return check.request_id === d.request_id && check.model_code === d.model_code &&
    Date.parse(check.request_time) === Date.parse(d.request_time) &&
    check.cost_micros === d.cost_micros && check.status_code === d.status_code &&
    normalized(check).find(code => !metering(code)) === signal(d) &&
    d.can_dispute && !d.latest_dispute && !d.refund?.amount_micros
}

export function disputeDraft(d: CallLogDetail, check?: ChargeCheck) {
  if (!d.can_dispute || d.latest_dispute || d.refund?.amount_micros) return
  if (check && !checkMatches(check, d)) return
  const issue = responseIssue(d)
  const status = d.status_code == null ? '' : `（HTTP ${d.status_code}）`
  const detail = check?.detail || (issue ? `本次调用${issue}${status}，账单显示已有扣费` : '')
  if (!detail) return
  const reason: DisputeReason = check?.issues.some(metering) ? 'overcharge' : 'abnormal'
  return { reason, statement: `${detail}。请核对这笔扣费的用量和金额。` }
}
