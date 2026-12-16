import type { RecoveryFollowup, SellerListing } from '@/api/console/sell-listings'

const connect: Record<string, string> = {
  auth_failed: '鉴权失败，请检查 Key 及其调用权限',
  key_unavailable: '原 Key 已销毁，请先更换 Key',
  address: '地址检测未通过，请核对上游地址',
  tls_error: '证书无效，请检查上游证书',
  timeout: '连接超时，请排查网络或上游响应',
  unreachable: '无法连接，请核对地址及上游服务',
  proxy_failed: '出站代理连接失败，请检查代理配置',
  upstream_error: '上游服务异常，恢复后再检测',
  platform_error: '平台检测出错，请稍后重试',
  not_resumed: '连通已通过，挂牌仍暂停，请核对恢复条件',
}

const verify: Record<string, string> = {
  pass: '验真通过，尚未恢复，请核对暂停条件',
  gray: '验真结果存疑，请查看验真报告',
  fail: '验真未通过，请对照报告修复后再测',
  canceled: '验真已取消，请核对最新进度',
  budget: '当日探测预算已用完',
  platform_error: '平台验真未出结论，请稍后查看报告',
}

// 无论错误码来自何处，只使用本地定义的文案。
export function recoverySummary(l: Pick<SellerListing, 'status' | 'pause_reason' | 'recovery_result' | 'recovery_task' | 'auto_retest'>) {
  if (l.status !== 'paused' || l.recovery_task || !l.recovery_result) return
  const { kind, result } = l.recovery_result
  if (kind === 'resume') {
    return {
      text: Object.hasOwn(connect, result) ? connect[result] : '连通检测未通过，请核对上游状态',
      replaceGuide: true,
      replaceKey: result === 'auth_failed' || result === 'key_unavailable',
    }
  }
  const fingerprint = result === 'pass' && l.pause_reason === 'fingerprint' && !l.auto_retest?.review_needed
  return {
    text: fingerprint ? '已通过一次，需间隔至少 2 小时再次通过' :
      Object.hasOwn(verify, result) ? verify[result] : '请核对最近验真报告',
    replaceGuide: false, replaceKey: false,
  }
}

// 只有原挂牌在本轮暂停后转为在售才提示成功。筛选变化、下架和暂不可见都不算恢复。
export function newlyRestored(previous: SellerListing[], current: SellerListing[]) {
  return current.filter(row => row.status === 'listed' && previous.some(l =>
    !!l.recovery_task && l.status === 'paused' && l.id === row.id && l.asset_id === row.asset_id &&
    l.seller_id === row.seller_id && l.model_code === row.model_code &&
    l.paused_at && Date.parse(row.status_changed_at) >= Date.parse(l.paused_at),
  ))
}

// 仅描述已经发生的结果。一次交付成功不代表线路已经稳定，客户断开和限流单列。
export function followupSummary(row: RecoveryFollowup) {
  const causes = [
    ['断流', row.interrupted], ['服务异常', row.failed], ['限流', row.limited],
    ['客户端断开', row.disconnected], ['其他失败', row.other],
  ] as const
  const calls = causes.reduce((sum, [, n]) => sum + n, row.delivered)
  const details = causes.filter(([, n]) => n > 0).map(([name, n]) => name + ' ' + n).join(' · ')
  const label = row.paused_at ? '再次暂停' : !calls ? '待观察'
    : row.interrupted || row.failed || row.limited || row.other ? '有异常' : row.delivered ? '有交付' : '未交付'
  return {
    label, details,
    warning: !!row.paused_at || !!(row.interrupted || row.failed || row.limited || row.other),
    result: calls ? '完整交付 ' + row.delivered + ' / ' + calls + ' 次' : '暂无买家调用',
  }
}
