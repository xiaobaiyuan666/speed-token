package review

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 免审抽查队列、上架审核页顶部的免审统计，需复核暂停的复核单。

// AutoSummary 是上架审核页顶部「今天系统上架 N、系统退回 / 驳回 K、转人工 M 及原因分布」。
type AutoSummary struct {
	AutoApproved  int64            `json:"auto_approved"`
	AutoReturned  int64            `json:"auto_returned"` // 系统退回补充（名称或简介）与系统驳回（模型身份灰区）
	ToManual      int64            `json:"to_manual"`
	Reasons       map[string]int64 `json:"reasons"`
	OpenAudits    int64            `json:"open_audits"`
	PausedReviews int64            `json:"paused_reviews"` // 需人工复核的暂停（计量、对账，及转人工的指纹、附加量）
}

// PausedNeedHumanSQL 是「暂停待复核」的条件（listings 别名 l）：计量、对账暂停一律人工；指纹、附加量暂停只有系统判了例外
// （listing_auto_retests.human_reason 非空）才进人工。report 的待办用同一条件（直接拼 SQL，不依赖本包）。
const PausedNeedHumanSQL = `l.status = 6 AND (l.pause_reason IN ('metering', 'reconcile')
	OR (l.pause_reason IN ('fingerprint', 'overhead') AND EXISTS (SELECT 1 FROM listing_auto_retests t WHERE t.listing_id = l.id AND t.paused_at=l.paused_at AND t.pause_reason=l.pause_reason AND (t.human_reason IS NOT NULL OR t.next_at IS NULL))))`

// GET /api/admin/reviews/auto-summary
func autoSummary(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		now := nowOf(d)
		out := AutoSummary{Reasons: map[string]int64{}}
		day := automation.BeijingDayStart(now)
		rows, err := d.DB.Query(ctx, `SELECT (auto_route->>'approved')::boolean, COALESCE(auto_route->>'outcome', ''), auto_route->'reasons' FROM listing_reviews
			WHERE auto_route IS NOT NULL AND (auto_route->>'at')::timestamptz >= $1`, day)
		if err != nil {
			return err
		}
		for rows.Next() {
			var ok bool
			var outcome string
			var reasons []byte
			if err := rows.Scan(&ok, &outcome, &reasons); err != nil {
				rows.Close()
				return err
			}
			if ok {
				out.AutoApproved++
				continue
			}
			if outcome == OutcomeNeedMore || outcome == OutcomeRejected {
				out.AutoReturned++
				continue
			}
			var list []string
			_ = json.Unmarshal(reasons, &list)
			if len(list) == 1 && list[0] == RouteFirstListingFit {
				continue // 还在等基线拟合，系统稍后再判
			}
			out.ToManual++
			for _, x := range list {
				out.Reasons[x]++
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if err := d.DB.QueryRow(ctx, `SELECT count(*) FROM listing_audits WHERE result IS NULL`).Scan(&out.OpenAudits); err != nil {
			return err
		}
		if err := d.DB.QueryRow(ctx, `SELECT count(*) FROM listings l WHERE `+PausedNeedHumanSQL).Scan(&out.PausedReviews); err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}

// AuditDTO 是一条免审抽查。
type AuditDTO struct {
	ReviewID     string     `json:"review_id"`
	ListingID    string     `json:"listing_id"`
	ListingShort *string    `json:"listing_short_code"`
	ListingName  string     `json:"listing_name"`
	ModelCode    string     `json:"model_code"`
	SellerID     string     `json:"seller_id"`
	SellerName   *string    `json:"seller_name"`
	Reason       string     `json:"reason"` // new_seller / sampled
	CreatedAt    time.Time  `json:"created_at"`
	DueAt        time.Time  `json:"due_at"`
	Result       *string    `json:"result"`     // ok / pause
	HandledBy    *string    `json:"handled_by"` // 为空且已有结论 = 系统按抽检结果出的结论
	HandledAt    *time.Time `json:"handled_at"`
	Note         *string    `json:"note"`
	ListingState string     `json:"listing_status"`
}

var auditReasonCodes = map[int16]string{AuditNewSeller: "new_seller", AuditSampled: "sampled"}
var auditResultCodes = map[int16]string{1: "ok", 2: "pause"}

// GET /api/admin/listing-audits?status=open|done|all
func listAudits(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		p, err := httpx.ParsePage(r)
		if err != nil {
			return err
		}
		where := "la.result IS NULL"
		switch r.URL.Query().Get("status") {
		case "", "open":
		case "done":
			where = "la.result IS NOT NULL"
		case "all":
			where = "true"
		default:
			return httpx.BadRequest("status 取 open、done 或 all")
		}
		var total int64
		if err := d.DB.QueryRow(ctx, `SELECT count(*) FROM listing_audits la WHERE `+where).Scan(&total); err != nil {
			return err
		}
		rows, err := d.DB.Query(ctx, `SELECT la.review_id, la.listing_id, l.short_code, a.name, l.model_code, la.seller_id, `+market.AdminSellerNameSQL("la.seller_id")+`,
			la.reason, la.created_at, la.due_at, la.result, (SELECT s.username FROM staff s WHERE s.id = la.handled_by), la.handled_at, la.note, l.status
			FROM listing_audits la JOIN listings l ON l.id = la.listing_id JOIN assets a ON a.id = l.asset_id WHERE `+where+`
			ORDER BY la.result IS NULL DESC, la.due_at ASC, la.review_id LIMIT $1 OFFSET $2`, p.PageSize, p.Offset())
		if err != nil {
			return err
		}
		defer rows.Close()
		items := []AuditDTO{}
		for rows.Next() {
			var x AuditDTO
			var rid, lid, sid int64
			var reason, status int16
			var result *int16
			if err := rows.Scan(&rid, &lid, &x.ListingShort, &x.ListingName, &x.ModelCode, &sid, &x.SellerName, &reason, &x.CreatedAt, &x.DueAt, &result,
				&x.HandledBy, &x.HandledAt, &x.Note, &status); err != nil {
				return err
			}
			x.ReviewID, x.ListingID, x.SellerID = ids.Format(ids.ListingReview, rid), ids.Format(ids.Listing, lid), ids.Format(ids.User, sid)
			x.Reason, x.ListingState = auditReasonCodes[reason], enum.ListingStatus(status).Code()
			if result != nil {
				c := auditResultCodes[*result]
				x.Result = &c
			}
			items = append(items, x)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		httpx.OK(w, httpx.NewList(items, total, p))
		return nil
	})
}

type auditReq struct {
	Result string `json:"result"` // ok | pause
	Note   string `json:"note"`
}

// POST /api/admin/reviews/{id}/audit：免审抽查结论「无问题 / 强制暂停」。强制暂停走运营强制暂停（只有运营能解除），原因必填。
func decideAudit(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		id, err := httpx.PathID(r, "id", ids.ListingReview)
		if err != nil {
			return err
		}
		var req auditReq
		if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
			return err
		}
		req.Note = strings.TrimSpace(req.Note)
		var result int16
		switch req.Result {
		case "ok":
			result = 1
		case "pause":
			result = 2
			if n := utf8.RuneCountInString(req.Note); n < 2 || n > 500 {
				return httpx.BadRequest("强制暂停必须写原因（2～500 字，卖家能看到）")
			}
		default:
			return httpx.BadRequest("result 取 ok（无问题）或 pause（强制暂停）")
		}
		if utf8.RuneCountInString(req.Note) > 500 {
			return httpx.BadRequest("说明不超过 500 字")
		}
		ss := auth.StaffSession(ctx)
		if ss == nil {
			return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
		}
		if err := decideAuditOne(ctx, d, ss.SubjectID, id, result, req.Note); err != nil {
			return err
		}
		httpx.OK(w, map[string]any{"review_id": ids.Format(ids.ListingReview, id), "result": auditResultCodes[result]})
		return nil
	})
}

// decideAuditOne 处理一条免审抽查：result 1 无问题、2 强制暂停；强制暂停的提交后刷新行情。
func decideAuditOne(ctx context.Context, d *app.Deps, staffID, id int64, result int16, noteText string) error {
	now := nowOf(d)
	var model string
	var lid int64
	err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
		var cur *int16
		if err := tx.QueryRow(ctx, `SELECT la.result, la.listing_id, l.model_code FROM listing_audits la JOIN listings l ON l.id = la.listing_id
				WHERE la.review_id = $1 FOR UPDATE OF la`, id).Scan(&cur, &lid, &model); err != nil {
			if db.IsNoRows(err) {
				return httpx.NotFound("这张审核单没有免审抽查")
			}
			return err
		}
		if cur != nil {
			return httpx.Conflict("这条抽查已经处理过")
		}
		if result == 2 {
			if err := asset.ForcePause(ctx, tx, lid, staffID, "免审抽查："+noteText, now); err != nil {
				return asHTTP(err)
			}
		}
		var note any
		if noteText != "" {
			note = noteText
		}
		if _, err := tx.Exec(ctx, `UPDATE listing_audits SET result = $2, handled_by = $3, handled_at = $4, note = $5 WHERE review_id = $1`,
			id, result, staffID, now, note); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "review.audit_decide", ObjectType: "listing_review", ObjectID: ids.Format(ids.ListingReview, id),
			After: map[string]any{"result": auditResultCodes[result], "note": noteText, "listing_id": ids.Format(ids.Listing, lid)}})
	})
	if err != nil {
		return err
	}
	if result == 2 {
		listingsync.RefreshMarket(ctx, d, model)
	}
	return nil
}

// ---- 指纹、计量、对账、附加量暂停的复核单 ----

// ReviewPauseReasons 是只有运营复核才能解除的系统暂停（与 asset 的 autoResumeReasons 互补）。
var ReviewPauseReasons = []string{enum.PauseFingerprint, enum.PauseMetering, enum.PauseReconcile, enum.PauseOverhead}

// PausedReviewDTO 是一张需复核暂停的复核单：系统把两轮指纹、前后附加量、同时段成功率与对账差、卖家说明整理在一起。
// 指纹、附加量暂停由系统自动重测，列表照样显示（AutoRetest = true，员工不用处理）；转人工的写 HumanReason。
type PausedReviewDTO struct {
	AutoRetest    bool             `json:"auto_retest"`  // 系统自动重测中，不需要人工处理
	HumanReason   *string          `json:"human_reason"` // 指纹、附加量暂停转人工的原因
	ListingID     string           `json:"listing_id"`
	ListingShort  *string          `json:"listing_short_code"`
	ListingName   string           `json:"listing_name"`
	ModelCode     string           `json:"model_code"`
	SellerID      string           `json:"seller_id"`
	SellerName    *string          `json:"seller_name"`
	PauseReason   string           `json:"pause_reason"`
	PauseNote     *string          `json:"pause_note"`
	PausedAt      time.Time        `json:"paused_at"`
	PausedHours   int64            `json:"paused_hours"`
	Fingerprint   []reportLine     `json:"fingerprint_reports"` // 最近两轮指纹（含全量）结论
	Overhead      *overheadLine    `json:"overhead,omitempty"`
	SuccessBefore *int64           `json:"success_rate_ppm_before"` // 暂停前 24 小时真实流量成功率
	RiskEvidence  []riskLine       `json:"risk_events"`             // 暂停前后 2 小时这个挂牌的风控事件（计量、对账差在 evidence 里）
	SellerNote    *sellerPauseNote `json:"seller_note"`
	Suggest       string           `json:"suggest"` // lift（建议解除）/ review（人工判断）
	SuggestWhy    string           `json:"suggest_reason"`
}

type reportLine struct {
	ReportID   string     `json:"report_id"`
	Scope      string     `json:"scope"`
	Verdict    *string    `json:"verdict"`
	Suspicion  *int32     `json:"suspicion_score"`
	FinishedAt *time.Time `json:"finished_at"`
}

type overheadLine struct {
	Baseline   *int64     `json:"baseline_tokens"`
	Effective  *int64     `json:"effective_tokens"`
	Last       *int64     `json:"last_tokens"`
	MeasuredAt *time.Time `json:"measured_at"`
	// RetestedAfterPause：暂停之后有过复测（卖家申请重新验真或运营重新验真）
	RetestedAfterPause bool   `json:"retested_after_pause"`
	WithinPPM          *int64 `json:"deviation_ppm"` // 最近实测相对基线的偏差
}

type riskLine struct {
	RuleCode  string          `json:"rule_code"`
	CreatedAt time.Time       `json:"created_at"`
	Evidence  json.RawMessage `json:"evidence"`
}

type sellerPauseNote struct {
	Note      string    `json:"note"`
	FileKeys  []string  `json:"file_keys"`
	CreatedAt time.Time `json:"created_at"`
}

// liftWithinPPM 是附加量暂停「建议解除」的门槛：卖家已补说明且暂停后复测回到基线 20% 以内。
const liftWithinPPM = 200_000

// GET /api/admin/paused-reviews：需复核暂停的复核单，「建议解除」排最前，其余按暂停时长从长到短。
func pausedReviews(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		items, err := PausedReviews(ctx, d.DB, nowOf(d), 200)
		if err != nil {
			return err
		}
		httpx.OK(w, map[string]any{"items": items, "total": len(items)})
		return nil
	})
}

// PausedReviews 组装需复核暂停的复核单（最多 limit 条）。
func PausedReviews(ctx context.Context, q db.Querier, now time.Time, limit int) ([]PausedReviewDTO, error) {
	rows, err := q.Query(ctx, `SELECT l.id, l.short_code, a.name, l.model_code, l.seller_id, `+market.AdminSellerNameSQL("l.seller_id")+`,
		l.pause_reason, l.pause_note, COALESCE(l.paused_at, l.status_changed_at), l.overhead_baseline_tokens, l.overhead_in_tokens, l.overhead_last_tokens, l.overhead_measured_at,
		(SELECT COALESCE(t.human_reason,CASE WHEN t.next_at IS NULL AND t.pause_reason IN ('fingerprint','overhead')
			THEN '系统已停止自动重测，需复核' END) FROM listing_auto_retests t
			WHERE t.listing_id=l.id AND t.paused_at=l.paused_at AND t.pause_reason=l.pause_reason)
		FROM listings l JOIN assets a ON a.id = l.asset_id WHERE l.status = $1 AND l.pause_reason = ANY($2)
		ORDER BY (`+PausedNeedHumanSQL+`) DESC, COALESCE(l.paused_at, l.status_changed_at),l.id LIMIT $3`, enum.ListingPaused, ReviewPauseReasons, limit)
	if err != nil {
		return nil, err
	}
	type raw struct {
		x               PausedReviewDTO
		lid             int64
		base, eff, last *int64
		measured        *time.Time
	}
	var list []raw
	for rows.Next() {
		var v raw
		var sid int64
		if err := rows.Scan(&v.lid, &v.x.ListingShort, &v.x.ListingName, &v.x.ModelCode, &sid, &v.x.SellerName, &v.x.PauseReason, &v.x.PauseNote,
			&v.x.PausedAt, &v.base, &v.eff, &v.last, &v.measured, &v.x.HumanReason); err != nil {
			rows.Close()
			return nil, err
		}
		v.x.AutoRetest = (v.x.PauseReason == enum.PauseFingerprint || v.x.PauseReason == enum.PauseOverhead) && v.x.HumanReason == nil
		v.x.ListingID, v.x.SellerID = ids.Format(ids.Listing, v.lid), ids.Format(ids.User, sid)
		v.x.PausedHours = int64(now.Sub(v.x.PausedAt).Hours())
		list = append(list, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]PausedReviewDTO, 0, len(list))
	for _, v := range list {
		x := v.x
		x.Fingerprint, x.RiskEvidence = []reportLine{}, []riskLine{}
		rr, err := q.Query(ctx, `SELECT id, scope, verdict, suspicion_score, finished_at FROM verification_reports
			WHERE listing_id = $1 AND scope IN (1, 3, 4) AND state = 3 ORDER BY finished_at DESC LIMIT 2`, v.lid)
		if err != nil {
			return nil, err
		}
		for rr.Next() {
			var rl reportLine
			var id int64
			var scope int16
			var verdict *int16
			if err := rr.Scan(&id, &scope, &verdict, &rl.Suspicion, &rl.FinishedAt); err != nil {
				rr.Close()
				return nil, err
			}
			rl.ReportID, rl.Scope = ids.Format(ids.VerifyReport, id), scopeCode(scope)
			if verdict != nil {
				c := enum.Verdict(*verdict).Code()
				rl.Verdict = &c
			}
			x.Fingerprint = append(x.Fingerprint, rl)
		}
		rr.Close()
		var req, ok int64
		if err := q.QueryRow(ctx, `SELECT COALESCE(sum(req_n), 0)::bigint, COALESCE(sum(success_n), 0)::bigint FROM listing_stats_5m
			WHERE listing_id = $1 AND bucket_start >= $2 AND bucket_start < $3`, v.lid, x.PausedAt.Add(-24*time.Hour), x.PausedAt).Scan(&req, &ok); err != nil {
			return nil, err
		}
		if req > 0 {
			ppm := ok * 1_000_000 / req
			x.SuccessBefore = &ppm
		}
		er, err := q.Query(ctx, `SELECT rule_code, created_at, evidence FROM risk_events WHERE subject_type = $1 AND subject_id = $2
			AND created_at BETWEEN $3 AND $4 ORDER BY created_at DESC LIMIT 5`, enum.SubjectListing, v.lid, x.PausedAt.Add(-2*time.Hour), x.PausedAt.Add(2*time.Hour))
		if err != nil {
			return nil, err
		}
		for er.Next() {
			var rl riskLine
			if err := er.Scan(&rl.RuleCode, &rl.CreatedAt, &rl.Evidence); err != nil {
				er.Close()
				return nil, err
			}
			x.RiskEvidence = append(x.RiskEvidence, rl)
		}
		er.Close()
		var sn sellerPauseNote
		err = q.QueryRow(ctx, `SELECT note, file_keys, created_at FROM listing_pause_notes WHERE listing_id = $1 AND paused_at = $2`, v.lid, x.PausedAt).
			Scan(&sn.Note, &sn.FileKeys, &sn.CreatedAt)
		if err == nil {
			x.SellerNote = &sn
		} else if !db.IsNoRows(err) {
			return nil, err
		}
		x.Suggest, x.SuggestWhy = "review", "需人工核对证据"
		if x.PauseReason == enum.PauseOverhead {
			ol := &overheadLine{Baseline: v.base, Effective: v.eff, Last: v.last, MeasuredAt: v.measured}
			ol.RetestedAfterPause = v.measured != nil && v.measured.After(x.PausedAt)
			if v.base != nil && *v.base > 0 && v.last != nil {
				dev := (*v.last - *v.base) * 1_000_000 / *v.base
				ol.WithinPPM = &dev
			}
			x.Overhead = ol
			switch {
			case x.SellerNote == nil:
				x.SuggestWhy = "卖家未提交说明"
			case !ol.RetestedAfterPause:
				x.SuggestWhy = "卖家已提交说明，尚未复测"
			case ol.WithinPPM != nil && *ol.WithinPPM <= liftWithinPPM:
				x.Suggest, x.SuggestWhy = "lift", "卖家已提交说明，复测附加量已恢复正常范围"
			default:
				x.SuggestWhy = "复测附加量仍高于标准值 20% 以上"
			}
		}
		out = append(out, x)
	}
	// 要人工处理的在前（「建议解除」最前），系统自动重测中的排最后
	rank := func(x PausedReviewDTO) int {
		switch {
		case x.AutoRetest:
			return 2
		case x.Suggest == "lift":
			return 0
		}
		return 1
	}
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i]) < rank(out[j]) })
	return out, nil
}

func scopeCode(s int16) string {
	switch s {
	case 1:
		return "full"
	case 3:
		return "quick_identity"
	case 4:
		return "identity"
	}
	return "other"
}

type pauseNoteReq struct {
	Note     string   `json:"note"`
	FileKeys []string `json:"file_keys"`
}

// POST /api/console/sell/listings/{id}/pause-note：卖家对需复核的暂停（指纹、计量、对账、附加量）补充说明，每轮暂停一条，再提交覆盖。
func sellerPauseNoteHandler(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		lid, err := httpx.PathID(r, "id", ids.Listing)
		if err != nil {
			return err
		}
		var req pauseNoteReq
		if err := httpx.ReadJSON(w, r, &req, 32<<10); err != nil {
			return err
		}
		req.Note = strings.TrimSpace(req.Note)
		if n := utf8.RuneCountInString(req.Note); n < 5 || n > 2000 {
			return httpx.BadRequest("说明 5～2000 字")
		}
		if len(req.FileKeys) > 5 {
			return httpx.BadRequest("附件最多 5 个")
		}
		uid, _ := auth.UserID(ctx)
		now := nowOf(d)
		return db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			l, err := asset.GetListing(ctx, tx, lid, true)
			if err != nil || l.SellerID != uid {
				return httpx.NotFound("挂牌不存在")
			}
			reviewable := false
			for _, x := range ReviewPauseReasons {
				if l.PauseReason != nil && *l.PauseReason == x {
					reviewable = true
				}
			}
			if l.Status != enum.ListingPaused || !reviewable || l.PausedAt == nil {
				return httpx.Conflict("只有被系统暂停、需要运营复核才能解除的挂牌（指纹、计量、对账、附加量）可以补充说明")
			}
			keys := req.FileKeys
			if keys == nil {
				keys = []string{}
			}
			if len(keys) > 0 {
				var n int
				if err := tx.QueryRow(ctx, `SELECT count(*) FROM files WHERE key = ANY($1) AND owner_type = $2 AND owner_id = $3`, keys, enum.FileOwnerUser, uid).Scan(&n); err != nil {
					return err
				}
				if n != len(keys) {
					return httpx.BadRequest("文件不存在（先上传）")
				}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO listing_pause_notes (listing_id, paused_at, note, file_keys, created_at) VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (listing_id, paused_at) DO UPDATE SET note = EXCLUDED.note, file_keys = EXCLUDED.file_keys, created_at = EXCLUDED.created_at`,
				lid, *l.PausedAt, req.Note, keys, now); err != nil {
				return err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Action: "listing.pause_note", ObjectType: "listing", ObjectID: ids.Format(ids.Listing, lid),
				After: map[string]any{"pause_reason": *l.PauseReason, "files": len(keys)}}); err != nil {
				return err
			}
			httpx.OK(w, map[string]any{"listing_id": ids.Format(ids.Listing, lid), "created_at": now})
			return nil
		})
	})
}

// NewSellerAuditPending 是 settlement 用的：卖家有没有新卖家免审抽查还没出结论（有则对账单不自动锁定，「新卖家免审待抽查」）。
// 放在这里只为说明口径；settlement 不依赖 review，直接按同一条 SQL 查（settlement.riskChecks）。
const NewSellerAuditPendingSQL = `SELECT count(*) FROM listing_audits WHERE seller_id = $1 AND reason = 1 AND result IS NULL`
