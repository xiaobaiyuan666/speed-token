package review

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/review/reviewdb"
	"speedtoken/server/internal/verification"
)

// 任务 review.listing_followups：上架审核里由系统收尾的两件事。
//
//	（1）免审抽查自动出结论（取代员工逐条点「无问题」）：到期（随机抽中的 listing_audit_workdays 个工作日；新卖家上架后
//	  listing_new_seller_days 天）时看这段时间的抽检——
//	    挂牌已被系统或运营暂停、或因违规下架 → 结论「强制暂停」，交给那次暂停自己的处理流程（暂停待复核、风控事件），这里不再重复；
//	    至少 1 次（新卖家至少 3 次）身份或全量抽检通过、没有不通过的抽检、没有该挂牌的风控事件 → 结论「无问题」；
//	    样本不够或有异常但没有触发暂停 → 顺延 1 天，最多 3 次，之后按现有结果出「无问题」结论并写明。
//	  结论由系统写（handled_by 为空），auto_actions + 审计记规则与依据（抽检报告编号）；新卖家抽查出结论后对账单才能自动锁定。
//	（2）首个上架采集基线拟合出结论后再判一次：上架验真当时候选基线还在拟合（first_listing_fit_pending）的审核单，
//	  拟合跑完后按同一套规则（routeAuto）放行或转人工。
var ruleAuditAutoClose = automation.Define(automation.Rule{Name: "listing.audit_autoclose", Version: 1,
	Desc:  "免审上架的事后抽查到期时按抽检结果自动出结论：抽检通过且无异常记「无问题」，挂牌已被暂停或违规下架的记「强制暂停」交给暂停的处理流程，样本不足最多顺延 3 天。",
	Label: "免审抽查按抽检结果自动出结论"})

// auditMaxExtends 是样本不足或有异常时最多顺延的次数（每次 1 天）。
const auditMaxExtends = 3

// RunFollowups 是 review.listing_followups 的一轮。
func (s *Service) RunFollowups(ctx context.Context) error {
	if _, err := s.AutoCloseAudits(ctx); err != nil {
		return err
	}
	_, err := s.RetryFirstListing(ctx)
	return err
}

// AutoCloseAudits 给到期的免审抽查出结论，返回处理（出结论或顺延）的条数。
func (s *Service) AutoCloseAudits(ctx context.Context) (int, error) {
	now := s.now()
	rows, err := s.d.DB.Query(ctx, `SELECT review_id FROM listing_audits WHERE result IS NULL AND due_at <= $1 ORDER BY due_at LIMIT 200`, now)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range list {
		if err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error { return s.autoCloseAudit(ctx, tx, id, now) }); err != nil {
			return n, fmt.Errorf("review: 免审抽查 %s 自动出结论: %w", ids.Format(ids.ListingReview, id), err)
		}
		n++
	}
	return n, nil
}

func (s *Service) autoCloseAudit(ctx context.Context, tx pgx.Tx, id int64, now time.Time) error {
	var lid, seller int64
	var reason, status, pausedBy, extends int16
	var created time.Time
	var result *int16
	var pauseReason string
	var violation bool
	if err := tx.QueryRow(ctx, `SELECT la.listing_id, la.seller_id, la.reason, la.created_at, la.result, la.auto_extends,
			l.status, COALESCE(l.paused_by, 0), COALESCE(l.pause_reason, ''), l.delist_violation
		FROM listing_audits la JOIN listings l ON l.id = la.listing_id WHERE la.review_id = $1 FOR UPDATE OF la`, id).
		Scan(&lid, &seller, &reason, &created, &result, &extends, &status, &pausedBy, &pauseReason, &violation); err != nil {
		return err
	}
	if result != nil {
		return nil
	}
	basis := map[string]any{"listing_id": ids.Format(ids.Listing, lid), "audit_reason": auditReasonCodes[reason], "extends": extends}
	closeAs := func(res int16, note string) error {
		if _, err := tx.Exec(ctx, `UPDATE listing_audits SET result = $2, handled_by = NULL, handled_at = $3, note = $4 WHERE review_id = $1`,
			id, res, now, note); err != nil {
			return err
		}
		basis["result"], basis["note"] = auditResultCodes[res], note
		_, err := automation.Done(ctx, tx, automation.Action{Rule: ruleAuditAutoClose, ObjectType: "listing_review", ObjectID: ids.Format(ids.ListingReview, id),
			UserID: seller, AuditAction: "review.audit_decide", Before: map[string]any{"result": nil},
			After: map[string]any{"result": auditResultCodes[res], "note": note}, Basis: basis}, now)
		return err
	}
	switch {
	case status == enum.ListingPaused && pausedBy != enum.PausedBySeller:
		basis["pause_reason"] = pauseReason
		return closeAs(2, "抽查期内挂牌已被暂停（"+pauseReason+"），按暂停的处理流程处理")
	case status == enum.ListingDelisted && violation:
		return closeAs(2, "抽查期内挂牌已因违规下架")
	case status == enum.ListingDelisted:
		return closeAs(1, "抽查期内卖家已下架该挂牌")
	}
	rr, err := tx.Query(ctx, `SELECT id, COALESCE(verdict, 0) FROM verification_reports WHERE listing_id = $1 AND scope IN (1, 3, 4) AND state = $2
		AND finished_at > $3 AND finished_at <= $4 ORDER BY finished_at`, lid, verification.StateFinished, created, now)
	if err != nil {
		return err
	}
	var passIDs, badIDs []string
	for rr.Next() {
		var rid int64
		var v int16
		if err := rr.Scan(&rid, &v); err != nil {
			rr.Close()
			return err
		}
		if v == enum.VerdictPass {
			passIDs = append(passIDs, ids.Format(ids.VerifyReport, rid))
		} else {
			badIDs = append(badIDs, ids.Format(ids.VerifyReport, rid))
		}
	}
	rr.Close()
	if err := rr.Err(); err != nil {
		return err
	}
	var risks int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM risk_events WHERE subject_type = $1 AND subject_id = $2 AND created_at > $3`,
		enum.SubjectListing, lid, created).Scan(&risks); err != nil {
		return err
	}
	need := 1
	if reason == AuditNewSeller {
		need = 3
	}
	basis["pass_reports"], basis["other_reports"], basis["risk_events"], basis["need"] = passIDs, badIDs, risks, need
	if len(passIDs) >= need && len(badIDs) == 0 && risks == 0 {
		return closeAs(1, fmt.Sprintf("系统按抽检结果出结论：抽查期内 %d 次身份或全量抽检全部通过，没有异常", len(passIDs)))
	}
	if extends < auditMaxExtends {
		_, err := tx.Exec(ctx, `UPDATE listing_audits SET due_at = due_at + interval '1 day', auto_extends = auto_extends + 1 WHERE review_id = $1`, id)
		return err
	}
	note := fmt.Sprintf("系统按抽检结果出结论（已顺延 %d 天）：抽检通过 %d 次", extends, len(passIDs))
	if len(passIDs) < need {
		note += "，样本偏少"
	}
	if len(badIDs) > 0 || risks > 0 {
		note += fmt.Sprintf("；有 %d 次抽检未通过、%d 条风控记录，均未触发暂停", len(badIDs), risks)
	}
	return closeAs(1, note)
}

// RetryFirstListing 给等基线拟合的首个上架审核单再判一次，返回处理的条数。
func (s *Service) RetryFirstListing(ctx context.Context) (int, error) {
	rows, err := s.d.DB.Query(ctx, `SELECT id FROM listing_reviews WHERE status = $1 AND type = $2 AND auto_route->'reasons' ? $3 ORDER BY id LIMIT 100`,
		enum.ReviewPending, enum.ReviewNew, RouteFirstListingFit)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range list {
		err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
			rv, err := reviewdb.Get(ctx, tx, id, true)
			if err != nil || rv.Status != enum.ReviewPending || rv.ReportID == nil {
				return err
			}
			o := verification.Outcome{ReportID: *rv.ReportID, ListingID: rv.ListingID, Trigger: enum.TriggerListing}
			var verdict *int16
			var reason *string
			if err := tx.QueryRow(ctx, `SELECT verdict, COALESCE(gray_flag, false), error_code FROM verification_reports WHERE id = $1`, *rv.ReportID).
				Scan(&verdict, &o.GrayFlag, &reason); err != nil {
				return err
			}
			if verdict == nil || reason == nil || *reason != verification.ReasonFirstListing {
				return nil
			}
			o.Verdict, o.Reason = *verdict, *reason
			var model string
			var lstatus int16
			if err := tx.QueryRow(ctx, `SELECT model_code, status FROM listings WHERE id = $1`, rv.ListingID).Scan(&model, &lstatus); err != nil {
				return err
			}
			if lstatus != enum.ListingPendingReview {
				return nil
			}
			fl, err := verification.CheckFirstListingAuto(ctx, tx, model, rv.ListingID, hasTag(rv.RiskTags, TagOfficial))
			if err != nil || fl.Pending {
				return err // 还在拟合：下一轮再看
			}
			tags, err := RiskTags(ctx, tx, s.d.Settings, rv.ListingID, true)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE listing_reviews SET risk_tags = $2 WHERE id = $1`, id, tags); err != nil {
				return err
			}
			n++
			return s.routeAuto(ctx, tx, id, o, tags, s.now())
		})
		if err != nil {
			return n, err
		}
	}
	return n, nil
}
