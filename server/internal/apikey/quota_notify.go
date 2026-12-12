package apikey

import (
	"context"
	"strconv"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// notifyQuotaExhausted：入账把 Key 的已用额度从「未满」推到「≥ 额度」时发「Key 额度已用尽」站内信（与邮件，按用户开关）。
// 网关此后对该 Key 返回 key_quota_exceeded；去重键按 Key + 额度值，调高额度后再次用尽会再发一次。
// 同时推买家 Webhook key.quota_exhausted；预算预警任务（budget_alert.go）用同一个去重键，两边只发一条。
func notifyQuotaExhausted(ctx context.Context, q db.Querier, keyID, uid int64, name string, limit *int64, before, used int64) error {
	if limit == nil || *limit <= 0 || before >= *limit || used < *limit {
		return nil
	}
	m := quotaOutMessage(keyID, uid, name, *limit)
	m.EventData = map[string]any{"key_id": ids.Format(ids.APIKey, keyID), "key_name": name, "currency": "CNY",
		"scope": "lifetime", "threshold_ppm": fullPPM, "used_micros": used, "limit_micros": *limit}
	_, err := notify.Send(ctx, q, m)
	return err
}

// quotaOutMessage 是「Key 额度已用尽」站内信（总额度 quota_limit）。
func quotaOutMessage(keyID, uid int64, name string, limit int64) notify.Message {
	return notify.Message{UserID: uid, Kind: notify.KindKeyQuotaOut, Title: "API Key 额度已用尽：" + name,
		Body: "API Key「" + name + "」已用满设定的额度 ¥" + money.FormatYuan(money.Micros(limit), 2) +
			"，后续请求将被拒绝。如需继续使用，请调整该 Key 的额度或更换 Key。",
		Target: "/buy/keys", DedupeKey: "quota_out:" + ids.Format(ids.APIKey, keyID) + ":" + strconv.FormatInt(limit, 10),
		Event: "key.quota_exhausted"}
}
