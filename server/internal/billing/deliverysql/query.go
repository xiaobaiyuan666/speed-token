// Package deliverysql 复用网关交付结果和最终尝试的统计口径，不依赖业务模块。
package deliverysql

// CompleteResponseSQL 供明细与报表共用，调用方按各自统计范围限定计费状态。
// 流式响应写出 200 后仍可能中断。历史记录未记 HTTP 状态时沿用原判定。
const CompleteResponseSQL = `(NOT u.client_disconnected AND COALESCE(u.status_code, 200) BETWEEN 200 AND 299
	AND COALESCE(u.error_code, '') = '')`

// DeliveryOutcomeSQL 是市场交付和卖家对单共用的互斥分类。先处理未交付的特殊情况，
// 不能用是否计费判断一次流式调用是否完整。平台拦截只在运营汇总中单列。
const DeliveryOutcomeSQL = `CASE
 WHEN u.billing_state = 3 OR lower(u.error_code) IN ('content_blocked','content_check_unavailable') THEN 'blocked'
 WHEN u.client_disconnected OR u.status_code = 499 OR lower(u.error_code) = 'client_disconnected' THEN 'disconnected'
 WHEN u.status_code = 429 OR lower(u.error_code) = 'rate_limit_exceeded' THEN 'limited'
 WHEN u.billing_state IN (1,4) AND ` + CompleteResponseSQL + ` THEN 'delivered'
 WHEN u.is_stream AND u.status_code = 200 AND COALESCE(u.error_code,'') <> '' THEN 'stream_errors'
 WHEN u.status_code >= 500 OR u.status_code = 408 OR lower(u.error_code) = 'upstream_error'
   OR lower(u.error_code) LIKE '%timeout%' THEN 'service_errors'
 ELSE 'other'
 END`

// PreferredAttemptSQL 与运营汇总的排序一致。网关通常复用开始时间，补录或分批
// 到达的尝试也可能有独立时间。用平台请求号关联，不能用开始时间判断两笔是否相同。
// 保留两条可走索引的分支，兼容只记 litellm_call_id 的旧记录。
const PreferredAttemptSQL = `peer.user_id=u.user_id AND peer.billing_state IN (1,2,3)
 AND (peer.base_request_id=COALESCE(NULLIF(u.base_request_id,''),u.litellm_call_id)
   OR (NULLIF(peer.base_request_id,'') IS NULL AND peer.litellm_call_id=COALESCE(NULLIF(u.base_request_id,''),u.litellm_call_id)))
 AND (peer.billing_state=1, COALESCE(peer.ended_at,peer.request_time), peer.id)
     > (u.billing_state=1, COALESCE(u.ended_at,u.request_time), u.id)`

// FinalDeliverySQL 按挂牌查询时跨模型、跨店排除中间尝试。$1 和 $2 为请求时间的
// 左闭右开区间。优先保留计费记录，再取最晚的结果，先去重再排除被拦截的最终记录。
const FinalDeliverySQL = `u.user_id>0 AND u.billing_state IN (1,2,3)
 AND NOT EXISTS (
   SELECT 1 FROM usage_records peer
    WHERE peer.request_time >= $1 AND peer.request_time < $2 AND ` + PreferredAttemptSQL + `
 )`
