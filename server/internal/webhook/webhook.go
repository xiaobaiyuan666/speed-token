// Package webhook 是买家 Webhook。
//
// 本包负责：
//
//	接口（「我的买入 › API Key › Webhook 通知」）：
//	  GET    /api/console/buy/webhooks                       列表（含可订阅事件、上限 3 个）
//	  POST   /api/console/buy/webhooks                       新建：url、events、remark；签名密钥只在响应里给一次
//	  PATCH  /api/console/buy/webhooks/{id}                  改 url、events、enabled、remark
//	  POST   /api/console/buy/webhooks/{id}/rotate-secret    重置签名密钥（旧密钥立即失效，新密钥只给一次）
//	  DELETE /api/console/buy/webhooks/{id}                  删除（软删，投递记录保留）
//	  POST   /api/console/buy/webhooks/{id}/test             发一条测试事件 webhook.test（经 outbox，几秒内到达）
//	  GET    /api/console/buy/webhooks/{id}/deliveries       投递记录（分页）
//	  POST   /api/console/buy/webhooks/deliveries/{id}/redeliver  失败的投递重新投递一次
//	表：buyer_webhooks、webhook_deliveries（migrations/archive/20261123000202_buyer_webhooks.sql）
//	outbox：webhook.deliver（object_id = whd_xxx），worker 投递
//
// 事件来源：notify.Send 的消息带 Event 时，经 notify.EventHook（本包 init 时设置）在同一事务里入队，
// 所以 Webhook 与站内信同去重（同一阈值每周期只推一次、同一价格版本只推一次）、同提交同回滚。
//
// 安全：
//   - 地址只接受 https；开发 / 测试环境（config.IsDev）另放行 http 与本机回环地址（本地假服务端）。
//   - SSRF：校验时拒绝字面量私网 / 保留地址与 localhost；投递时在建连那一刻（Dialer.Control）再按 netguard 禁止网段检查实际连接的 IP，
//     防 DNS 重绑定；不跟随重定向（3xx 记为失败）、不读环境代理；超时 5 秒；只读响应前 4 KB。
//   - 签名：X-ST-Signature: t=<unix 秒>,v1=<hex(HMAC-SHA256(密钥, "<t>.<原始请求体>"))>；接收方应校验并拒绝 5 分钟以外的 t。
//   - 密钥不落库：whsec_ + HMAC(ST_HASH_PEPPER, 'buyer_webhook', hex(盐))，投递时现算。payload 不含任何密钥、Key 明文、上游原文。
//
// 重试：2xx 成功；408、429、5xx、网络错误按 outbox 指数退避重试，最多 MaxAttempts 次；其他 4xx、3xx 直接失败。
package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
)

// 对外 ID 前缀（由本模块定义）。
const (
	KindWebhook  ids.Kind = "whk"
	KindDelivery ids.Kind = "whd"
)

// TaskDeliver 是 outbox 任务种类。
const TaskDeliver = "webhook.deliver"

// 业务常量。
const (
	MaxPerUser    = 3 // 每个账号最多 3 个 Webhook 地址
	MaxAttempts   = 6 // 每次投递最多尝试 6 次（outbox 指数退避：1s、2s、4s、8s、16s 起，带抖动）
	MaxURLLen     = 500
	MaxRemarkLen  = 100
	SecretPrefix  = "whsec_"
	hmacKind      = "buyer_webhook"
	saltBytes     = 32
	SignatureHdr  = "X-ST-Signature"
	EventHdr      = "X-ST-Event"
	DeliveryHdr   = "X-ST-Delivery"
	deliveryLimit = 4 << 10
)

// 事件码。
const (
	EventKeyQuotaThreshold = "key.quota_threshold" // Key 周期额度或总额度用到预警阈值（默认 80%）
	EventKeyQuotaExhausted = "key.quota_exhausted" // Key 周期额度或总额度用满（100%，网关随后拒绝）
	EventBalanceLow        = "balance.low"         // 充值余额低于预警线
	EventListingPriceRaise = "listing.price_raise" // 近 7 天调用过的挂牌排了涨价（72 小时后生效）
	EventListingDelisted   = "listing.delisted"    // 近 7 天调用过的挂牌已下架
	EventTest              = "webhook.test"        // 「发送测试」
	// 项目周期预算用到预警阈值（含 100% 用满，payload.threshold_ppm = 1000000、exhausted = true）
	EventProjectBudgetThreshold = "project.budget_threshold"
)

// EventInfo 是可订阅事件（页面勾选用）。
type EventInfo struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

// Events 是全部可订阅事件（固定顺序）。webhook.test 不需订阅，「发送测试」总会投递。
var Events = []EventInfo{
	{EventKeyQuotaThreshold, "Key 额度达到预警阈值"},
	{EventKeyQuotaExhausted, "Key 额度已用尽"},
	{EventBalanceLow, "余额低于预警线"},
	{EventListingPriceRaise, "在用挂牌涨价预告"},
	{EventListingDelisted, "在用挂牌下架"},
	{EventProjectBudgetThreshold, "项目预算达到预警阈值（含用尽）"},
}

func knownEvent(code string) bool {
	for _, e := range Events {
		if e.Code == code {
			return true
		}
	}
	return false
}

func init() {
	notify.EventHook = Emit
}

// webhook_deliveries.status
const (
	DeliveryPending int16 = 1
	DeliverySent    int16 = 2
	DeliveryFailed  int16 = 3
	DeliverySkipped int16 = 4
)

// Emit 在调用方事务里给买家订阅了该事件的每个启用中的 Webhook 写一条投递并入队 outbox（notify.EventHook）。
// eventKey 是事件幂等键：同一地址同一事件只投一次。没有配置 Webhook 时什么都不做。
func Emit(ctx context.Context, q db.Querier, userID int64, event, eventKey string, data map[string]any) error {
	rows, err := q.Query(ctx, `SELECT id FROM buyer_webhooks
		WHERE user_id = $1 AND deleted_at IS NULL AND enabled AND (cardinality(events) = 0 OR $2 = ANY(events))`, userID, event)
	if err != nil {
		return err
	}
	var hooks []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		hooks = append(hooks, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, h := range hooks {
		if _, err := insertDelivery(ctx, q, h, userID, event, eventKey, data, false); err != nil {
			return err
		}
	}
	return nil
}

// Body 是投递的请求体。
type Body struct {
	ID        string         `json:"id"` // whd_xxx，接收方可用来去重
	Event     string         `json:"event"`
	CreatedAt time.Time      `json:"created_at"`
	Test      bool           `json:"test"`
	Data      map[string]any `json:"data"`
}

// insertDelivery 写一条投递并入队；(webhook_id, event_key) 已存在时返回 0（不重复投递）。
func insertDelivery(ctx context.Context, q db.Querier, hookID, userID int64, event, eventKey string, data map[string]any, test bool) (int64, error) {
	if data == nil {
		data = map[string]any{}
	}
	id := ids.New()
	payload, err := json.Marshal(Body{ID: ids.Format(KindDelivery, id), Event: event, CreatedAt: time.Now().UTC().Truncate(time.Second), Test: test, Data: data})
	if err != nil {
		return 0, err
	}
	if len(eventKey) > 300 {
		sum := sha256.Sum256([]byte(eventKey))
		eventKey = "h:" + hex.EncodeToString(sum[:])
	}
	tag, err := q.Exec(ctx, `INSERT INTO webhook_deliveries (id, webhook_id, user_id, event, event_key, payload, is_test)
		VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (webhook_id, event_key) DO NOTHING`,
		id, hookID, userID, event, eventKey, payload, test)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() == 0 {
		return 0, nil
	}
	if _, err := outbox.Enqueue(ctx, q, outbox.Task{Kind: TaskDeliver, ObjectID: ids.Format(KindDelivery, id), ObjectVersion: 1}); err != nil {
		return 0, err
	}
	return id, nil
}

// Sign 返回 X-ST-Signature 的值：t=<unix 秒>,v1=<hex(HMAC-SHA256(secret, "<t>.<body>"))>。
func Sign(secret string, ts time.Time, body []byte) string {
	t := strconv.FormatInt(ts.Unix(), 10)
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(t))
	m.Write([]byte{'.'})
	m.Write(body)
	return "t=" + t + ",v1=" + hex.EncodeToString(m.Sum(nil))
}

// Verify 校验签名（接收方示例、测试用）：签名匹配且时间戳在 tolerance 以内。
func Verify(secret, header string, body []byte, now time.Time, tolerance time.Duration) bool {
	var t, v1 string
	for _, part := range splitComma(header) {
		if len(part) > 2 && part[:2] == "t=" {
			t = part[2:]
		} else if len(part) > 3 && part[:3] == "v1=" {
			v1 = part[3:]
		}
	}
	sec, err := strconv.ParseInt(t, 10, 64)
	if err != nil || v1 == "" {
		return false
	}
	ts := time.Unix(sec, 0)
	if d := now.Sub(ts); d > tolerance || d < -tolerance {
		return false
	}
	want := Sign(secret, ts, body)
	return hmac.Equal([]byte(want), []byte("t="+t+",v1="+v1))
}

func splitComma(s string) []string {
	parts := strings.Split(s, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}
