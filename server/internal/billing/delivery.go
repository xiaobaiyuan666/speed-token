package billing

import (
	"net/url"

	"speedtoken/server/internal/billing/deliverysql"
	"speedtoken/server/internal/platform/httpx"
)

const DeliveryOutcomeSQL = deliverysql.DeliveryOutcomeSQL
const CompleteResponseSQL = deliverysql.CompleteResponseSQL

// RetriedSQL 只跟踪有首轮异常和后续尝试证据的请求。一次请求无论换了几条线路只算一次。
// 一条带路由快照的正常调用也有 attempts，不能仅凭该字段存在判断发生了重试。
const RetriedSQL = `(jsonb_typeof(u.attempts->1)='object' AND (
    u.attempts->0->>'status_code' ~ '^[45][0-9]{2}$' OR
    COALESCE(u.attempts->0->>'error_code','') <> ''))`

const PreferredAttemptSQL = deliverysql.PreferredAttemptSQL
const FinalDeliverySQL = deliverysql.FinalDeliverySQL

func (f *logFilter) sellerDeliveryFilter(q url.Values) error {
	if !q.Has("delivery_outcome") {
		return nil
	}
	if len(q["delivery_outcome"]) != 1 || f.listingID == nil || f.status != "" || q.Get("light") == "1" || q.Get("light") == "true" {
		return httpx.BadRequest("交付明细须选择一份挂牌，不能与普通状态筛选或简报合用")
	}
	switch v := q.Get("delivery_outcome"); v {
	case "all", "delivered", "limited", "service_errors", "stream_errors", "disconnected", "other":
		f.outcome = v
		return nil
	default:
		return httpx.BadRequest("交付分类无效")
	}
}
