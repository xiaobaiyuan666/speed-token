package risk

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/riskcore"
)

// 只处理本轮仍有成功调用的 Key。证据和通知只写地址数量，绝不复制地址清单。
func (s *Service) keyIPSpread(ctx context.Context, now time.Time, spikes map[int64]bool) (int, error) {
	limit, err := s.Settings.Int64(ctx, "ip_count_max")
	if err != nil || limit <= 0 {
		return 0, err
	}
	pause, _ := s.Settings.Bool(ctx, "key_ip_spike_pause")
	rows, err := s.DB.Query(ctx, `SELECT api_key_id,count(DISTINCT client_ip) FROM usage_records
        WHERE api_key_id IS NOT NULL AND client_ip IS NOT NULL AND billing_state=1
        AND request_time >= $1 AND request_time < $2
        GROUP BY api_key_id HAVING max(request_time) >= $3 AND count(DISTINCT client_ip)>$4`,
		now.Add(-time.Hour), now, now.Add(-10*time.Minute), limit)
	if err != nil {
		return 0, err
	}
	type hit struct{ Key, N int64 }
	hits, err := pgx.CollectRows(rows, pgx.RowToStructByPos[hit])
	if err != nil {
		return 0, err
	}
	count := 0
	for _, h := range hits {
		spike := spikes[h.Key]
		err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
			var user int64
			var name string
			err := tx.QueryRow(ctx, `SELECT user_id,name FROM api_keys WHERE id=$1 AND status=$2 FOR UPDATE`, h.Key, enum.KeyEnabled).Scan(&user, &name)
			if db.IsNoRows(err) {
				return nil
			}
			if err != nil {
				return err
			}
			action := int16(enum.RiskAlert)
			if spike && pause {
				action = enum.RiskBlockKey
			}
			// 单纯来源提醒和后续双条件暂停分别去重，首次预警不会掩盖升级。
			id, created, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{
				RuleCode: riskcore.RuleKeyIPs, SubjectType: enum.SubjectKey, SubjectID: h.Key, Action: action,
				DedupeKey: fmt.Sprintf("%d:%s:%d", h.Key, now.UTC().Format("2006010215"), action),
				Evidence:  map[string]any{"ip_count": h.N, "ip_count_max": limit, "window_minutes": 60, "usage_spike": spike, "pause_enabled": pause},
			})
			if err != nil || !created {
				return err
			}
			title := "API Key 来源地址增多"
			body := fmt.Sprintf("您的 API Key「%s」过去一小时从 %d 个 IP 地址发起调用。", name, h.N)
			if action == enum.RiskBlockKey {
				_, _, _, _, _, err := apikey.AdminDisable(ctx, tx, h.Key, "来源地址增多且消费突增，已按策略暂停")
				if err != nil {
					return err
				}
				title = "API Key 已暂停"
				body += "同时检测到消费突增，已暂停该 Key。请核对用量，确认正常后可在控制台重新启用。"
			} else {
				body += "请检查用量明细。如有异常，请停用该 Key。"
			}
			if _, err := notify.Send(ctx, tx, notify.Message{UserID: user, Kind: notify.KindKeySpike, Title: title, Body: body, Target: "/buy/keys", DedupeKey: "risk:" + ids.Format(ids.RiskEvent, id)}); err != nil {
				return err
			}
			count++
			return nil
		})
		if err != nil {
			return count, err
		}
	}
	return count, nil
}
