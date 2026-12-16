package asset

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/riskcore"
)

// 计费成功的 HTTP 200 仍可能中途断流。仅提示有明确上游错误的持续异常，
// 不按断流量自动暂停或改账。每个小时段单独检查样本量，排除客户端取消和内容策略。
func warnInterruptedStreams(ctx context.Context, d *app.Deps, now time.Time, p QualityParams) error {
	if p.LowSuccessPPM <= 0 || p.LowSuccessPPM > 1_000_000 {
		return nil
	}
	if p.MinSamples <= 0 {
		p.MinSamples = 50
	}
	end := now.UTC().Truncate(5 * time.Minute)
	split := end.Add(-time.Hour)
	start := split.Add(-time.Hour)
	rows, err := d.DB.Query(ctx, `
 WITH calls AS (
   SELECT l.id,l.status_changed_at,u.request_time >= $2 recent,
          coalesce(u.error_code,'')<>'' interrupted
   FROM usage_records u JOIN listings l ON l.id=u.listing_id AND l.seller_id=u.seller_id
   WHERE l.status=$4 AND u.request_time >= $1 AND u.request_time < $3 AND u.request_time >= l.status_changed_at
     AND u.is_stream AND u.status_code=200 AND u.billing_state=$5 AND u.buyer_cost>0 AND NOT u.client_disconnected
     AND (coalesce(u.error_code,'')='' OR lower(u.error_code)='upstream_error' OR lower(u.error_code) LIKE '%timeout%')
 ), samples AS (
 SELECT id, count(*) FILTER (WHERE NOT recent) prev, count(*) FILTER (WHERE NOT recent AND interrupted) prev_err,
        count(*) FILTER (WHERE recent) curr, count(*) FILTER (WHERE recent AND interrupted) curr_err
 FROM calls GROUP BY id
 ), watching AS (
 SELECT DISTINCT subject_id id FROM risk_events WHERE rule_code=$7 AND subject_type=$8 AND status=$9
 AND (coalesce(evidence->'recheck'->>'phase','')<>'recovered' OR evidence->'recheck'->>'escalated_at' IS NOT NULL)
 )
 SELECT l.id,l.status_changed_at,coalesce(s.prev,0),coalesce(s.prev_err,0),coalesce(s.curr,0),coalesce(s.curr_err,0),w.id IS NOT NULL
 FROM listings l LEFT JOIN samples s ON l.id=s.id LEFT JOIN watching w ON l.id=w.id
 WHERE l.status=$4 AND (w.id IS NOT NULL OR (s.prev>=$6 AND s.curr>=$6))
 ORDER BY l.id`, start, split, end, enum.ListingListed, enum.BillingCharged, p.MinSamples, riskcore.RuleStreamDelivery, enum.SubjectListing, enum.RiskPending)
	if err != nil {
		return err
	}
	defer rows.Close()
	type observation struct {
		changed  time.Time
		window   riskcore.StreamWindow
		watching bool
	}
	var listings []int64
	warnings := map[int64]observation{}
	for rows.Next() {
		var id int64
		var x observation
		w := &x.window
		w.From, w.Until = start, end
		if err := rows.Scan(&id, &x.changed, &w.Previous, &w.PreviousErrors, &w.Recent, &w.RecentErrors, &x.watching); err != nil {
			return err
		}
		if !x.watching && w.Phase(p.MinSamples, p.LowSuccessPPM) != "persistent" {
			continue
		}
		listings = append(listings, id)
		warnings[id] = x
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	eachListing(ctx, d, listings, func(tx pgx.Tx, l *Listing) error {
		x := warnings[l.ID]
		if l.Status != enum.ListingListed || !l.StatusChangedAt.Equal(x.changed) {
			return nil
		}
		// 与人工复核、重复运行和延迟到达的扫描串行。已被处理的旧快照不能重新开单。
		handled, err := recheckStream(ctx, tx, l, x.window, p, now)
		if err != nil || handled || x.window.Phase(p.MinSamples, p.LowSuccessPPM) != "persistent" {
			return err
		}
		code := ids.Format(ids.Listing, l.ID)
		key := "stream:" + code + ":" + now.In(clock.Shanghai).Format(time.DateOnly)
		_, created, err := riskcore.RecordEvent(ctx, tx, riskcore.Event{
			RuleCode: riskcore.RuleStreamDelivery, SubjectType: enum.SubjectListing, SubjectID: l.ID, Action: enum.RiskAlert,
			DedupeKey: fmt.Sprintf("delivery:%s:%d", code, end.Unix()),
			Evidence:  riskcore.StreamEvidence{StreamWindow: x.window, ListingID: code, Threshold: p.LowSuccessPPM, Minimum: p.MinSamples},
		})
		if err != nil || !created {
			return err
		}
		_, err = notify.Send(ctx, tx, notify.Message{UserID: l.SellerID, Kind: notify.KindListingDelivery,
			Title: "挂牌连续两小时断流偏多",
			Body: fmt.Sprintf("%s（%s）北京时间 %s 至 %s，上游异常或超时导致已扣费的请求中断。前一小时 %d/%d 次，后一小时 %d/%d 次。挂牌仍在售，请检查上游稳定性和超时设置。",
				l.ModelCode, l.ShortCode, start.In(clock.Shanghai).Format("01-02 15:04"), end.In(clock.Shanghai).Format("01-02 15:04"),
				x.window.PreviousErrors, x.window.Previous, x.window.RecentErrors, x.window.Recent),
			Target: "/sell/quality?listing_id=" + code + "&delivery_window=24h", DedupeKey: key})
		return err
	})
	return nil
}

// 初次预警与复查各用独立的两个小时，不能用同一批请求反复证明持续异常。
// 首次告警保留原始样本。混合、样本不足会继续观察，转人工的进度只更新证据。
func recheckStream(ctx context.Context, tx pgx.Tx, l *Listing, w riskcore.StreamWindow, p QualityParams, now time.Time) (bool, error) {
	var id int64
	var status int16
	var reviewed, repeat *time.Time
	var ev riskcore.StreamEvidence
	err := tx.QueryRow(ctx, `SELECT id,status,reviewed_at,auto_repeat_at,evidence FROM risk_events
  WHERE rule_code=$1 AND subject_type=$2 AND subject_id=$3 AND action=$4
  ORDER BY created_at DESC,id DESC LIMIT 1 FOR UPDATE`, riskcore.RuleStreamDelivery, enum.SubjectListing, l.ID, enum.RiskAlert).
		Scan(&id, &status, &reviewed, &repeat, &ev)
	if db.IsNoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// 运营已经处理过的事件不再改动。后续告警必须全部来自结论之后的新请求。
	if status != enum.RiskPending {
		if ev.Recheck != nil && ev.Recheck.Phase == "recovered" {
			return w.From.Before(ev.Recheck.Until), nil
		}
		return reviewed != nil && w.From.Before(*reviewed), nil
	}
	if ev.Until.IsZero() || ev.ListingID != ids.Format(ids.Listing, l.ID) {
		return true, nil
	}
	if w.From.Before(ev.Until) || w.From.Before(l.StatusChangedAt) {
		return true, nil
	}
	// 兼容尚未记录最低样本数的旧告警。
	if ev.Minimum == 0 {
		ev.Minimum = p.MinSamples
	}
	check := riskcore.StreamRecheck{StreamWindow: w, Phase: w.Phase(ev.Minimum, ev.Threshold), EscalatedAt: repeat}
	if old := ev.Recheck; old != nil {
		if !w.Until.After(old.Until) {
			return true, nil
		}
		if old.EscalatedAt != nil {
			check.EscalatedAt = old.EscalatedAt
		}
		if old.Phase == "recovered" && check.EscalatedAt == nil {
			return w.From.Before(old.Until), nil
		}
		if old.Phase == check.Phase && old.Until.Add(time.Hour).After(w.Until) {
			return true, nil
		}
	}
	if check.Phase == "persistent" && check.EscalatedAt == nil {
		check.EscalatedAt = &now
	}
	raw, err := json.Marshal(check)
	if err != nil {
		return true, err
	}
	_, err = tx.Exec(ctx, `UPDATE risk_events SET evidence=evidence||jsonb_build_object('recheck',$2::jsonb,'min_samples',$3::bigint),
  updated_at=$4 WHERE id=$1`, id, raw, ev.Minimum, now)
	if err != nil || check.Phase != "recovered" || check.EscalatedAt != nil {
		return true, err
	}
	code := ids.Format(ids.Listing, l.ID)
	_, err = notify.Send(ctx, tx, notify.Message{UserID: l.SellerID, Kind: notify.KindListingDelivery,
		Title:  "流式交付已回到正常范围",
		Body:   fmt.Sprintf("%s（%s）告警后两个小时段的上游中断分别为 %d/%d 次和 %d/%d 次，均已回到告警阈值内。可在质量报告中核对。", l.ModelCode, l.ShortCode, w.PreviousErrors, w.Previous, w.RecentErrors, w.Recent),
		Target: "/sell/quality?listing_id=" + code + "&delivery_window=24h", DedupeKey: fmt.Sprintf("stream_recovered:%d", id)})
	return true, err
}
