package verification

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/overhead"
	"speedtoken/server/internal/platform/settings"
)

// 指纹（模型一致性存疑）与附加量明显变大的系统暂停改为自动重测、按条件自动恢复，只把例外转「暂停待复核」。
// 重测走卖家自己的上游、费用由卖家承担，平台不额外花钱；计入 probe_daily_budget（保护卖家的用量上限）。
//
//	指纹：暂停之后连续两次全量验真（系统自动重测或卖家申请的重测，都是重新抽题）都通过、且两次相隔至少 2 小时 → 恢复上架，
//	  之后 14 天指纹抽检加密到每 2 小时（复用低价观察期 low_price_watch_until）。
//	  例外（转人工）：30 天内同一挂牌或同一主机名第二次指纹暂停；暂停后任一次重测灰区或失败；卖家有进行中的认定程序；卖家等级为观察。
//	附加量：重测附加量回到正常范围（V17 不再判「明显变大」）→ 恢复，基线不变；
//	  仍明显变大、但模型身份组通过、附加量由卖家承担（纯净计费，买家不为附加量付费）且附加量稳定 → 恢复并认可新基线（系统）。
//	  例外（转人工）：买家承担附加量且仍明显变大；买家承担且附加量不固定；买家承担且 30 天内同一挂牌第二次附加量暂停；重测模型一致性存疑。
//	  卖家承担（纯净计费）时附加量不固定、反复暂停都不再转人工——计费每次只扣实际多出的部分（overhead.Adj，上限为生效 max），
//	  上限调高不会让买家多付，只是卖家自己多承担上游成本；认可时上限只升不降（取历史生效值与最近实测的较大者），免得下一次波动又暂停。
//	  旧规则下已转人工的卖家承担挂牌，自动重测任务按新规则重新判一次，不再是例外的放回自动重测。
//	计量偏差、对账差异的暂停仍只由人工复核（结论决定资金调整）。
var (
	ruleReviewPauseResume = automation.Define(automation.Rule{Name: "listing.fingerprint_retest_resume", Version: 1,
		Desc:  "因模型一致性存疑或附加提示词变大被暂停的挂牌，系统自动重测：指纹连续两次全量验真通过（间隔不少于 2 小时）、附加量回到正常范围即恢复上架；指纹恢复后 14 天加密抽检。",
		Label: "需复核暂停的挂牌自动重测通过后恢复上架"})
	// RuleOverheadAccept 是「附加量由卖家承担时认可新的附加量」（暂停重测与上架审核共用）。
	RuleOverheadAccept = automation.Define(automation.Rule{Name: "listing.overhead_accept", Version: 1,
		Desc:  "附加提示词明显变大、但附加量由卖家承担（纯净计费，买家不为附加量付费）且附加量稳定、模型身份检查通过时，系统认可新的附加量（基线 = 最近实测），挂牌照常上架或恢复。",
		Label: "卖家承担附加量时系统认可新的附加量"})
)

// ReviewPauseAutoReasons 是 系统自动重测的需复核暂停原因（计量、对账仍只由人工复核）。
var ReviewPauseAutoReasons = []string{enum.PauseFingerprint, enum.PauseOverhead}

// fingerprintResumeGap 是指纹恢复要求的两次通过之间的最短间隔。
const fingerprintResumeGap = 2 * time.Hour

// afterResumeWatchDays 是指纹恢复后加密抽检的天数（复用低价观察期）。
const afterResumeWatchDays = 14

// reviewPauseException 返回指纹、附加量暂停不适合系统自动重测的原因（空串 = 可以自动重测）。暂停一开始（跟踪行建立时）判一次。
func reviewPauseException(ctx context.Context, q db.Querier, lid int64, reason string, pausedAt time.Time, p params) (string, error) {
	var seller int64
	var host string
	var last, lastMin *int64
	var bearer int16
	if err := q.QueryRow(ctx, `SELECT l.seller_id, a.base_host, l.overhead_last_tokens, l.overhead_last_min_tokens, l.overhead_bearer
		FROM listings l JOIN assets a ON a.id = l.asset_id WHERE l.id = $1`, lid).Scan(&seller, &host, &last, &lastMin, &bearer); err != nil {
		return "", err
	}
	since := pausedAt.Add(-30 * 24 * time.Hour)
	switch reason {
	case enum.PauseFingerprint:
		var n int
		if err := q.QueryRow(ctx, `SELECT count(*) FROM risk_events e JOIN listings l ON l.id = e.subject_id JOIN assets a ON a.id = l.asset_id
			WHERE e.subject_type = $1 AND e.rule_code = 'fingerprint_gray' AND e.created_at > $2 AND (l.id = $3 OR a.base_host = $4)`,
			enum.SubjectListing, since, lid, host).Scan(&n); err != nil {
			return "", err
		}
		if n >= 2 {
			return "30 天内同一挂牌或同一主机名第二次模型一致性存疑", nil
		}
		var cases int
		if err := q.QueryRow(ctx, `SELECT count(*) FROM seller_cases WHERE seller_id = $1 AND status IN ($2, $3, $4, $5)`,
			seller, enum.CaseDraft, enum.CaseDisclosed, enum.CaseAppealed, enum.CaseConcluded).Scan(&cases); err != nil {
			return "", err
		}
		if cases > 0 {
			return "卖家有进行中的认定程序", nil
		}
		var watch bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM seller_grades WHERE seller_id = $1 AND grade = 3)`, seller).Scan(&watch); err != nil {
			return "", err
		}
		if watch {
			return "卖家等级为观察", nil
		}
	case enum.PauseOverhead:
		if bearer == enum.OverheadSeller {
			return "", nil // 卖家承担时附加量波动、反复暂停都不影响买家计费，不转人工
		}
		if last != nil && lastMin != nil && overhead.Unstable(overhead.Dist{Min: *lastMin, Max: *last}, p.OverheadUnstableAbs, p.OverheadUnstablePPM) {
			return "附加量不固定", nil
		}
		var n int
		if err := q.QueryRow(ctx, `SELECT count(*) FROM risk_events WHERE subject_type = $1 AND subject_id = $2 AND rule_code = $3 AND created_at > $4`,
			enum.SubjectListing, lid, RuleOverheadIncreased, since).Scan(&n); err != nil {
			return "", err
		}
		if n >= 2 {
			return "30 天内同一挂牌第二次附加量暂停", nil
		}
	}
	return "", nil
}

// markReviewPauseExceptions 给新建的指纹、附加量暂停跟踪行判例外：例外的写 human_reason、停止自动重测（转「暂停待复核」）。
func (s *Service) markReviewPauseExceptions(ctx context.Context, p params, now time.Time) error {
	rows, err := s.DB.Query(ctx, `SELECT listing_id, pause_reason, paused_at FROM listing_auto_retests
		WHERE pause_reason = ANY($1) AND human_reason IS NULL AND attempts = 0 AND last_report_id IS NULL AND next_at IS NOT NULL`, ReviewPauseAutoReasons)
	if err != nil {
		return err
	}
	type row struct {
		lid    int64
		reason string
		at     time.Time
	}
	var list []row
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.lid, &x.reason, &x.at); err != nil {
			rows.Close()
			return err
		}
		list = append(list, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, x := range list {
		why, err := reviewPauseException(ctx, s.DB, x.lid, x.reason, x.at, p)
		if err != nil {
			return err
		}
		if why == "" {
			continue
		}
		if err := setHumanReason(ctx, s.DB, x.lid, why, now, x.at, x.reason); err != nil {
			return err
		}
	}
	return nil
}

// releaseStaleOverheadHuman 把旧规则下转人工、按新规则已不是例外的附加量暂停放回自动重测：
// 只看「附加量不固定」「30 天内同一挂牌第二次附加量暂停」两种原因，重新判一次例外，不是例外的清掉 human_reason、立即排重测。
func (s *Service) releaseStaleOverheadHuman(ctx context.Context, p params, now time.Time) error {
	rows, err := s.DB.Query(ctx, `SELECT listing_id, paused_at FROM listing_auto_retests
		WHERE pause_reason = $1 AND human_reason IN ('附加量不固定', '30 天内同一挂牌第二次附加量暂停')`, enum.PauseOverhead)
	if err != nil {
		return err
	}
	type row struct {
		lid int64
		at  time.Time
	}
	var list []row
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.lid, &x.at); err != nil {
			rows.Close()
			return err
		}
		list = append(list, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, x := range list {
		why, err := reviewPauseException(ctx, s.DB, x.lid, enum.PauseOverhead, x.at, p)
		if err != nil {
			return err
		}
		if why != "" {
			continue
		}
		if _, err := s.DB.Exec(ctx, `UPDATE listing_auto_retests SET human_reason = NULL, next_at = $2, updated_at = $2 WHERE listing_id = $1 AND paused_at=$3 AND pause_reason=$4`, x.lid, now, x.at, enum.PauseOverhead); err != nil {
			return err
		}
	}
	return nil
}

// setHumanReason 停止自动重测、写明转人工的原因（「暂停待复核」待办按它计数）。
func setHumanReason(ctx context.Context, q db.Querier, lid int64, why string, now, pausedAt time.Time, reason string) error {
	_, err := q.Exec(ctx, `UPDATE listing_auto_retests SET human_reason = $2, next_at = NULL, updated_at = $3 WHERE listing_id = $1 AND human_reason IS NULL AND paused_at=$4 AND pause_reason=$5`,
		lid, why, now, pausedAt, reason)
	return err
}

// reviewPauseOutcome 是一次全量验真对指纹、附加量暂停的影响。
type reviewPauseOutcome struct {
	resume         bool
	acceptOverhead bool // 认可新的附加量（基线 = 最近实测）
	basis          map[string]any
	human          string // 非空：转人工的原因
}

// reviewPauseRetest 判断暂停中的指纹、附加量挂牌这一次全量验真后能否恢复（applyOutcome 在同一事务里调用）。
// identityPass：本次模型身份组通过；bearer：挂牌当前的附加量承担方。
func (s *Service) reviewPauseRetest(ctx context.Context, tx pgx.Tx, rep *reportRow, pauseReason string, verdict int16, failures []failure, identityPass bool) (reviewPauseOutcome, error) {
	var out reviewPauseOutcome
	var pausedAt time.Time
	var human *string
	err := tx.QueryRow(ctx, `SELECT t.paused_at,t.human_reason FROM listing_auto_retests t JOIN listings l ON l.id=t.listing_id
		WHERE t.listing_id=$1 AND t.paused_at=l.paused_at AND t.pause_reason=l.pause_reason FOR UPDATE OF t`, rep.ListingID).Scan(&pausedAt, &human)
	if db.IsNoRows(err) {
		// 尚未建跟踪行时读取本次暂停时间。旧记录缺失时间无法确认所属周期，只记验真结论。
		var current *time.Time
		if err := tx.QueryRow(ctx, `SELECT paused_at FROM listings WHERE id = $1`, rep.ListingID).Scan(&current); err != nil {
			return out, err
		}
		if current == nil || current.IsZero() {
			return out, nil
		}
		pausedAt = *current
		why, err := reviewPauseException(ctx, tx, rep.ListingID, pauseReason, pausedAt, s.params(ctx))
		if err != nil {
			return out, err
		}
		if why != "" {
			out.human = why
			return out, nil
		}
	} else if err != nil {
		return out, err
	} else if human != nil {
		return out, nil // 已转人工：不再自动处理
	}
	now := s.now()
	out.basis = map[string]any{"report_id": ids.Format(ids.VerifyReport, rep.ID), "pause_reason": pauseReason, "paused_at": pausedAt}
	switch pauseReason {
	case enum.PauseFingerprint:
		if verdict != enum.VerdictPass {
			out.human = "暂停后的重测出现灰区或失败"
			return out, nil
		}
		var prevID int64
		var prevAt *time.Time
		// 先取上一次全量结果，再看是否通过。直接筛通过会跳过最近的失败、灰区或资产变更。
		err := tx.QueryRow(ctx, `SELECT id,CASE WHEN verdict=$5 AND recovery_reason=$7
			AND asset_version_id IS NOT DISTINCT FROM $8::bigint THEN finished_at END
			FROM verification_reports WHERE listing_id=$1 AND id<>$2 AND scope=$3 AND state=$4
			AND created_at>$6 ORDER BY finished_at DESC,id DESC LIMIT 1`, rep.ListingID, rep.ID, ScopeFull,
			StateFinished, enum.VerdictPass, pausedAt, pauseReason, rep.AssetVersionID).Scan(&prevID, &prevAt)
		if err != nil && !db.IsNoRows(err) {
			return out, err
		}
		if prevAt == nil || now.Sub(*prevAt) < fingerprintResumeGap {
			// 第一次通过（或与上一次通过相隔不到 2 小时）：2 小时后再重测一次
			_, err := tx.Exec(ctx, `UPDATE listing_auto_retests SET next_at = GREATEST(COALESCE(next_at, $2), $2), updated_at = $3 WHERE listing_id = $1`,
				rep.ListingID, now.Add(fingerprintResumeGap), now)
			return out, err
		}
		out.resume = true
		out.basis["previous_report_id"] = ids.Format(ids.VerifyReport, prevID)
		out.basis["gap_minutes"] = int64(now.Sub(*prevAt).Minutes())
	case enum.PauseOverhead:
		switch verdict {
		case enum.VerdictPass:
			out.resume = true
			out.basis["overhead"] = "back_to_normal"
		case enum.VerdictGray:
			out.human = "暂停后的重测模型一致性存疑"
		case enum.VerdictFail:
			onlyOverhead := len(failures) > 0
			for _, f := range failures {
				if f.Check != CheckOverhead || f.Reason != ReasonOverheadIncreased {
					onlyOverhead = false
				}
			}
			if !onlyOverhead || !identityPass {
				return out, nil // 其他失败（连不上等）：按退避表继续自动重测
			}
			var bearer int16
			var last, lastMin *int64
			if err := tx.QueryRow(ctx, `SELECT overhead_bearer, overhead_last_tokens, overhead_last_min_tokens FROM listings WHERE id = $1`, rep.ListingID).
				Scan(&bearer, &last, &lastMin); err != nil {
				return out, err
			}
			p := s.params(ctx)
			switch {
			case bearer != enum.OverheadSeller:
				out.human = "附加量由买家承担，复测仍明显变大"
			default:
				// 卖家承担时不再因「附加量不固定」转人工（买家按每次实际多出的部分扣减，不会多付）
				if last != nil && lastMin != nil && overhead.Unstable(overhead.Dist{Min: *lastMin, Max: *last}, p.OverheadUnstableAbs, p.OverheadUnstablePPM) {
					out.basis["overhead_unstable"] = true
				}
				out.resume, out.acceptOverhead = true, true
				out.basis["overhead"] = "accepted"
				out.basis["overhead_last_tokens"] = last
			}
		}
	}
	if out.resume {
		// 恢复前按最新事实再判一次例外（建跟踪行之后可能新开了认定程序、同级主机又被暂停、卖家降到观察）：
		// 有例外就不恢复，写明原因转「暂停待复核」，避免按旧事实自动放行
		why, err := reviewPauseException(ctx, tx, rep.ListingID, pauseReason, pausedAt, s.params(ctx))
		if err != nil {
			return out, err
		}
		if why != "" {
			out.resume, out.acceptOverhead, out.human = false, false, why
			out.basis["human_reason"] = why
		}
	}
	return out, nil
}

// afterReviewPauseResume 在挂牌恢复后补做：认可新附加量、指纹恢复后 14 天加密抽检、记系统自动动作。
func (s *Service) afterReviewPauseResume(ctx context.Context, tx pgx.Tx, rep *reportRow, sellerID int64, pauseReason string, rp reviewPauseOutcome) error {
	now := s.now()
	lst := ids.Format(ids.Listing, rep.ListingID)
	if rp.acceptOverhead {
		if err := AcceptOverheadBaseline(ctx, tx, rep.ListingID, "pause_retest"); err != nil {
			return err
		}
		_, err := automation.Done(ctx, tx, automation.Action{Rule: RuleOverheadAccept, ObjectType: "listing", ObjectID: lst, UserID: sellerID,
			AuditAction: "listing.overhead_accept", Before: map[string]any{"status": "paused", "pause_reason": pauseReason},
			After: map[string]any{"status": "listed"}, Basis: rp.basis}, now)
		return err
	}
	if pauseReason == enum.PauseFingerprint {
		if _, err := tx.Exec(ctx, `UPDATE listings SET low_price_watch_until = GREATEST(COALESCE(low_price_watch_until, $2), $2) WHERE id = $1`,
			rep.ListingID, now.Add(afterResumeWatchDays*24*time.Hour)); err != nil {
			return err
		}
	}
	_, err := automation.Done(ctx, tx, automation.Action{Rule: ruleReviewPauseResume, ObjectType: "listing", ObjectID: lst, UserID: sellerID,
		AuditAction: "listing.review_pause_resume", Before: map[string]any{"status": "paused", "pause_reason": pauseReason},
		After: map[string]any{"status": "listed"}, Basis: rp.basis}, now)
	return err
}

// AcceptOverheadBaseline 由系统认可新的附加量：基线 = 生效值 = max(原生效值, 最近实测)（只升不降；记系统审计）。
// via：pause_retest（暂停后重测）/ review（上架审核）。
func AcceptOverheadBaseline(ctx context.Context, tx db.Querier, listingID int64, via string) error {
	var before, after *int64
	// 上限只升不降——取原生效值与最近实测 max 的较大者（附加量波动的上游，单次实测的 max 不一定覆盖下一次）
	if err := tx.QueryRow(ctx, `UPDATE listings n SET overhead_baseline_tokens = GREATEST(n.overhead_last_tokens, COALESCE(o.overhead_in_tokens, 0)),
		overhead_in_tokens = GREATEST(n.overhead_last_tokens, COALESCE(o.overhead_in_tokens, 0)),
		overhead_baseline_legacy = false,
		overhead_min_tokens = COALESCE(n.overhead_last_min_tokens, n.overhead_last_tokens),
		overhead_median_tokens = COALESCE(n.overhead_last_median_tokens, n.overhead_last_tokens)
		FROM listings o WHERE n.id = o.id AND n.id = $1 AND n.overhead_last_tokens IS NOT NULL
		RETURNING o.overhead_baseline_tokens, n.overhead_baseline_tokens`, listingID).Scan(&before, &after); err != nil {
		if db.IsNoRows(err) {
			return nil
		}
		return err
	}
	return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "listing.overhead_baseline_reset", ObjectType: "listing",
		ObjectID: ids.Format(ids.Listing, listingID), Before: map[string]any{"overhead_baseline_tokens": before},
		After: map[string]any{"overhead_baseline_tokens": after, "overhead_in_tokens": after, "via": via}})
}

// OverheadUnstable 报告挂牌最近一次实测的附加量是否「不固定」（max − min ≥ max(abs, ppm × max)，阈值取系统设置）。
func OverheadUnstable(ctx context.Context, st *settings.Store, minTokens, maxTokens int64) bool {
	p := loadParams(ctx, st)
	return overhead.Unstable(overhead.Dist{Min: minTokens, Max: maxTokens}, p.OverheadUnstableAbs, p.OverheadUnstablePPM)
}
