package review

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/review/reviewdb"
	"speedtoken/server/internal/verification"
)

func brandLabel(host string) string {
	ls := strings.Split(host, ".")
	if len(ls) < 2 {
		return ""
	}
	return ls[len(ls)-2]
}

func containsLabel(host, brand string) bool { return strings.Contains(host, brand) }

func asHTTP(err error) error {
	if errors.Is(err, asset.ErrBadTransition) {
		msg := err.Error()
		if i := strings.Index(msg, "："); i >= 0 {
			msg = "当前状态不允许该操作" + msg[i:]
		}
		return httpx.Conflict(msg)
	}
	return err
}

// ---- 卖家：撤回审核、提交说明材料 ----

type withdrawResult struct {
	ListingID string             `json:"listing_id"`
	ReviewID  string             `json:"review_id"`
	Status    enum.ListingStatus `json:"status"`
}

// withdrawOne 撤回一个挂牌进行中的审核：
//   - 新上架：验真中 → 草稿（中止验真、删除验真 deployment）；待审核（运营尚未通过）→ 草稿；
//   - 变更：放弃这次变更（同一资产版本的审核单一并撤回），旧配置继续服务。
func withdrawOne(ctx context.Context, tx db.Querier, l *asset.Listing, now time.Time) (withdrawResult, error) {
	rv, err := reviewdb.Active(ctx, tx, l.ID, true)
	if errors.Is(err, reviewdb.ErrNotFound) {
		return withdrawResult{}, httpx.Conflict("该挂牌没有进行中的审核")
	}
	if err != nil {
		return withdrawResult{}, err
	}
	res := withdrawResult{ListingID: ids.Format(ids.Listing, l.ID), ReviewID: ids.Format(ids.ListingReview, rv.ID)}
	if rv.Type == enum.ReviewNew {
		if l.Status != enum.ListingVerifying && l.Status != enum.ListingPendingReview {
			return res, httpx.Conflict("该挂牌不在审核中")
		}
		if l.ActivationRequestedAt != nil {
			return res, httpx.Conflict("审核已通过，正在上架生效，不能撤回")
		}
		if err := asset.CancelVerification(ctx, tx, l.ID, "withdrawn"); err != nil {
			return res, err
		}
		if err := asset.Transition(ctx, tx, l, asset.Move{To: enum.ListingDraft, Now: now, Action: "listing.withdraw_review"}); err != nil {
			return res, asHTTP(err)
		}
		if err := reviewdb.SetStatus(ctx, tx, rv.ID, enum.ReviewWithdrawn, 0, "卖家撤回", now); err != nil {
			return res, err
		}
	} else {
		if rv.AssetVersionID == nil {
			return res, httpx.Conflict("审核单缺少资产版本")
		}
		rows, err := tx.Query(ctx, `SELECT id, listing_id FROM listing_reviews WHERE asset_version_id = $1 AND status IN ($2, $3)`,
			*rv.AssetVersionID, enum.ReviewAwaitVerify, enum.ReviewPending)
		if err != nil {
			return res, err
		}
		type x struct{ id, lid int64 }
		var list []x
		for rows.Next() {
			var v x
			if err := rows.Scan(&v.id, &v.lid); err != nil {
				rows.Close()
				return res, err
			}
			list = append(list, v)
		}
		rows.Close()
		for _, v := range list {
			if err := reviewdb.SetStatus(ctx, tx, v.id, enum.ReviewWithdrawn, 0, "卖家撤回变更", now); err != nil {
				return res, err
			}
			if err := asset.CancelVerification(ctx, tx, v.lid, "withdrawn"); err != nil {
				return res, err
			}
		}
		if err := asset.DiscardPendingChange(ctx, tx, *rv.AssetVersionID, "withdrawn"); err != nil {
			return res, err
		}
	}
	res.Status = enum.ListingStatus(l.Status)
	return res, audit.Write(ctx, tx, audit.Entry{Action: "review.withdraw", ObjectType: "listing_review", ObjectID: res.ReviewID,
		After: map[string]any{"listing_id": res.ListingID, "type": enum.ReviewType(rv.Type)}})
}

// POST /api/console/sell/listings/{id}/withdraw-review
func withdrawListing(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		lid, err := httpx.PathID(r, "id", ids.Listing)
		if err != nil {
			return err
		}
		uid, _ := auth.UserID(ctx)
		var res withdrawResult
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			l, err := asset.GetListing(ctx, tx, lid, true)
			if err != nil || l.SellerID != uid {
				return httpx.NotFound("挂牌不存在")
			}
			res, err = withdrawOne(ctx, tx, l, nowOf(d))
			return err
		})
		if err != nil {
			return err
		}
		httpx.OK(w, res)
		return nil
	})
}

// POST /api/console/sell/assets/{id}/withdraw-review：作用于该资产下全部审核中的挂牌（含待验真的变更）。
func withdrawAsset(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		uid, _ := auth.UserID(ctx)
		out := struct {
			AssetID  string           `json:"asset_id"`
			Affected []withdrawResult `json:"affected"`
		}{AssetID: ids.Format(ids.Asset, aid), Affected: []withdrawResult{}}
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			a, err := asset.GetAsset(ctx, tx, aid, true)
			if err != nil || a.SellerID != uid {
				return httpx.NotFound("资产不存在")
			}
			rows, err := tx.Query(ctx, `SELECT DISTINCT rv.listing_id FROM listing_reviews rv JOIN listings l ON l.id = rv.listing_id
				WHERE l.asset_id = $1 AND rv.status IN ($2, $3) ORDER BY rv.listing_id`, aid, enum.ReviewAwaitVerify, enum.ReviewPending)
			if err != nil {
				return err
			}
			var lids []int64
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return err
				}
				lids = append(lids, id)
			}
			rows.Close()
			for _, id := range lids {
				l, err := asset.GetListing(ctx, tx, id, true)
				if err != nil {
					return err
				}
				if _, err := reviewdb.Active(ctx, tx, id, false); errors.Is(err, reviewdb.ErrNotFound) {
					continue // 同版本的变更已随前一个一起撤回
				}
				res, err := withdrawOne(ctx, tx, l, nowOf(d))
				if err != nil {
					if he := httpx.AsError(err); he != nil && he.Code == httpx.CodeConflict {
						continue
					}
					return err
				}
				out.Affected = append(out.Affected, res)
			}
			if len(out.Affected) == 0 {
				return httpx.Conflict("该资产下没有可以撤回的审核")
			}
			return nil
		})
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}

type statementReq struct {
	Text     string   `json:"text"`
	FileKeys []string `json:"file_keys"` // /api/console/files 返回的对象键
}

// POST /api/console/sell/listings/{id}/statements-of-fact：附到该挂牌进行中的审核单；在售被暂停时附到挂牌（风控复核读取）。
func statementsOfFact(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		lid, err := httpx.PathID(r, "id", ids.Listing)
		if err != nil {
			return err
		}
		var req statementReq
		if err := httpx.ReadJSON(w, r, &req, 64<<10); err != nil {
			return err
		}
		req.Text = strings.TrimSpace(req.Text)
		if req.Text == "" || len([]rune(req.Text)) > 2000 {
			return httpx.BadRequest("说明文字必填，不超过 2000 字")
		}
		if len(req.FileKeys) > 10 {
			return httpx.BadRequest("最多附 10 个文件")
		}
		for _, k := range req.FileKeys {
			if k == "" || len(k) > 300 || strings.ContainsAny(k, " \\\n") || strings.Contains(k, "..") {
				return httpx.BadRequest("文件对象键格式不对")
			}
		}
		if req.FileKeys == nil {
			req.FileKeys = []string{}
		}
		uid, _ := auth.UserID(ctx)
		now := nowOf(d)
		out := map[string]any{"listing_id": ids.Format(ids.Listing, lid)}
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			l, err := asset.GetListing(ctx, tx, lid, true)
			if err != nil || l.SellerID != uid {
				return httpx.NotFound("挂牌不存在")
			}
			st := reviewdb.Statement{Text: req.Text, FileKeys: req.FileKeys, At: now}
			rv, err := reviewdb.Active(ctx, tx, lid, true)
			switch {
			case err == nil:
				if err := reviewdb.AppendStatement(ctx, tx, rv.ID, st); err != nil {
					return err
				}
				out["attached_to"], out["review_id"] = "review", ids.Format(ids.ListingReview, rv.ID)
			case errors.Is(err, reviewdb.ErrNotFound) && l.Status == enum.ListingPaused:
				b, _ := json.Marshal([]reviewdb.Statement{st})
				if _, err := tx.Exec(ctx, `UPDATE listings SET pause_statements = pause_statements || $2::jsonb WHERE id = $1`, lid, b); err != nil {
					return err
				}
				out["attached_to"] = "pause"
			case errors.Is(err, reviewdb.ErrNotFound):
				return httpx.Conflict("该挂牌没有进行中的审核，也没有被暂停")
			default:
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "listing.statement_of_fact", ObjectType: "listing", ObjectID: ids.Format(ids.Listing, lid),
				After: map[string]any{"files": len(req.FileKeys), "attached_to": out["attached_to"]}})
		})
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}

// ---- 管理端审核队列 ----

type reportBrief struct {
	ID             string          `json:"id"`
	Verdict        *enum.Verdict   `json:"verdict"`
	GrayFlag       bool            `json:"gray_flag"`
	SuspicionScore *int            `json:"suspicion_score"`
	FinishedAt     *time.Time      `json:"finished_at"`
	Items          json.RawMessage `json:"items"`
}

type priceRow struct {
	Item      string `json:"item"` // in / out / cache_read / cache_write
	Listing   int64  `json:"listing_micros_per_m"`
	Ref       int64  `json:"ref_micros_per_m"`
	RatioPPM  int64  `json:"ratio_to_ref_ppm"`
	Cap       *int64 `json:"cap_micros_per_m"`
	Floor     *int64 `json:"floor_micros_per_m"`
	MarketMin *int64 `json:"market_min_micros_per_m"`
}

type sellerHistory struct {
	Listed      int `json:"listed"`
	Submissions int `json:"submissions"`
	Rejections  int `json:"rejections"`
	Pauses      int `json:"system_or_operator_pauses"`
	Fingerprint int `json:"fingerprint_hits"`
}

// ReviewDTO 是审核队列的一行（「待审核」列与审核详情抽屉）。
type ReviewDTO struct {
	ID                   string            `json:"id"`
	No                   string            `json:"no"` // 审核单号（展示用）
	Type                 enum.ReviewType   `json:"type"`
	Status               enum.ReviewStatus `json:"status"`
	RiskTags             []string          `json:"risk_tags"`
	SubmittedAt          time.Time         `json:"submitted_at"`
	WaitedMinutes        int64             `json:"waited_minutes"`
	DecidedAt            *time.Time        `json:"decided_at"`
	Opinion              *string           `json:"opinion"`
	ReviewerID           *string           `json:"reviewer_id"` // 免审为 null（系统）
	ReusedReport         bool              `json:"reused_report"`
	AssetVersion         *string           `json:"asset_version_id"`
	Listing              asset.ListingDTO  `json:"listing"`
	Asset                asset.AssetDTO    `json:"asset"`
	Seller               any               `json:"seller" ts:"SellerBrief"`
	SellerHistory        sellerHistory     `json:"seller_history"`
	SameHostOtherSellers int               `json:"same_host_other_sellers"`
	Pricing              []priceRow        `json:"pricing"`
	Report               *reportBrief      `json:"report"`
	Statements           json.RawMessage   `json:"seller_statements"`
	Timeline             []timelineItem    `json:"timeline"`
	CanApprove           bool              `json:"can_approve"`
	ApproveBlock         *string           `json:"approve_block_reason"`
	// GrayDecidable：唯一挡住通过的是「灰区尚未裁决放行」，可以用「放行灰区并上架」一步完成；
	// 其他原因（卖出能力无效、必过项失败等）挡着时为 false，按钮置灰并显示 approve_block_reason。
	GrayDecidable bool `json:"gray_decidable"`
	// AutoRoute：免审开关打开时系统的判断（放行 / 转人工及原因）；Audit：免审抽查，没有为 null
	AutoRoute json.RawMessage `json:"auto_route" ts:"AutoRoute | null"`
	Audit     *AuditDTO       `json:"audit"`
}

type timelineItem struct {
	ReviewID    string            `json:"review_id"`
	Type        enum.ReviewType   `json:"type"`
	Status      enum.ReviewStatus `json:"status"`
	SubmittedAt time.Time         `json:"submitted_at"`
	DecidedAt   *time.Time        `json:"decided_at"`
	Opinion     *string           `json:"opinion"`
}

// grayUndecided 表示最近一份全量验真是未裁决的灰区（可以在审核时一并裁决）。
func grayUndecided(ctx context.Context, q db.Querier, l *asset.Listing) bool {
	a, err := verification.ApprovalCheck(ctx, q, l.ID)
	return err == nil && a.Verdict == enum.VerdictGray && a.Decision == nil
}

// approveBlock 返回不能通过的原因（空串表示可以通过）：必过项失败不可强制通过、灰区须先裁决（verification.ApprovalCheck）；卖出能力有效。
func approveBlock(ctx context.Context, q db.Querier, rv *reviewdb.Review, l *asset.Listing) string {
	if msg := sellerBlock(ctx, q, l); msg != "" {
		return msg
	}
	a, err := verification.ApprovalCheck(ctx, q, l.ID)
	if errors.Is(err, verification.ErrNoReport) {
		return "没有已完成的验真报告"
	}
	if err != nil {
		return "读取验真报告失败"
	}
	if !a.CanApprove {
		return a.Reason
	}
	// 首个上架采集：模型还没有验真基线时，本挂牌须已采集到候选基线，通过时启用它
	if rv.Type == enum.ReviewNew {
		has, err := verification.ModelHasBaseline(ctx, q, l.ModelCode)
		if err != nil {
			return "读取模型基线失败"
		}
		if !has {
			v, err := verification.FirstListingCandidate(ctx, q, l.ModelCode, l.ID)
			if err != nil {
				return "读取候选基线失败"
			}
			if v == "" {
				return "该模型还没有验真基线，本次上架验真未采集到足够的分词样本，请重新验真后再审核"
			}
		}
	}
	return ""
}

// sellerBlock 返回卖家侧不能通过的原因（卖出能力无效）；空串表示没问题。
func sellerBlock(ctx context.Context, q db.Querier, l *asset.Listing) string {
	var canSell bool
	var sellerStatus int16
	if err := q.QueryRow(ctx, `SELECT u.can_sell, COALESCE((SELECT status FROM seller_profiles WHERE user_id = u.id), 0) FROM users u WHERE u.id = $1`, l.SellerID).
		Scan(&canSell, &sellerStatus); err != nil {
		return "卖家不存在"
	}
	if !canSell || sellerStatus == enum.SellerFrozen || sellerStatus == enum.SellerExiting || sellerStatus == enum.SellerExited {
		return "卖家的卖出能力无效（未开通、已冻结或退出中）"
	}
	return ""
}

// GET /api/admin/reviews?status=pending|await_verify|need_more|approved|rejected|withdrawn|all&type=&model=&source=&ownership=&risk_tag=&q=&page=&page_size=
// 默认只看「待审核」；排序：带「一致性存疑」的在最前，其次按已等待时长。
func listReviews(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		p, err := httpx.ParsePage(r)
		if err != nil {
			return err
		}
		qv := r.URL.Query()
		ownership, err := asset.ListingOwnershipSQL(qv.Get("ownership"))
		if err != nil {
			return err
		}
		where := []string{ownership}
		var args []any
		add := func(cond string, v any) {
			args = append(args, v)
			where = append(where, strings.ReplaceAll(cond, "?", "$"+itoa(len(args))))
		}
		switch s := qv.Get("status"); s {
		case "":
			add("rv.status = ?", enum.ReviewPending)
		case "all":
		default:
			v, err := enum.ParseReviewStatus(s)
			if err != nil {
				return httpx.BadRequest("status 取值不对")
			}
			add("rv.status = ?", v)
		}
		if s := qv.Get("type"); s != "" {
			v, err := enum.ParseReviewType(s)
			if err != nil {
				return httpx.BadRequest("type 取值不对")
			}
			add("rv.type = ?", v)
		}
		if s := qv.Get("model"); s != "" {
			add("l.model_code = ?", strings.ToLower(s))
		}
		if s := qv.Get("source"); s != "" {
			v, err := enum.ParseSourceTag(s)
			if err != nil {
				return httpx.BadRequest("source 取值不对")
			}
			add("l.source_tag = ?", v)
		}
		if s := qv.Get("risk_tag"); s != "" {
			add("? = ANY (rv.risk_tags)", s)
		}
		if s := strings.TrimSpace(qv.Get("q")); s != "" {
			args = append(args, s)
			n := "$" + itoa(len(args))
			where = append(where, "(a.name ILIKE '%' || "+n+" || '%' OR a.base_host ILIKE '%' || "+n+" || '%' OR u.phone LIKE '%' || "+n+" || '%'"+
				" OR EXISTS (SELECT 1 FROM identity_verifications iv WHERE iv.user_id = u.id AND iv.real_name ILIKE '%' || "+n+" || '%'))")
		}
		if s := qv.Get("submitted_from"); s != "" {
			t, err := time.Parse(time.RFC3339, s)
			if err != nil {
				return httpx.BadRequest("submitted_from 需为 RFC3339 时间")
			}
			add("rv.submitted_at >= ?", t)
		}
		if s := qv.Get("submitted_to"); s != "" {
			t, err := time.Parse(time.RFC3339, s)
			if err != nil {
				return httpx.BadRequest("submitted_to 需为 RFC3339 时间")
			}
			add("rv.submitted_at < ?", t)
		}
		from := ` FROM listing_reviews rv JOIN listings l ON l.id = rv.listing_id JOIN assets a ON a.id = l.asset_id JOIN users u ON u.id = l.seller_id WHERE ` +
			strings.Join(where, " AND ")
		var total int64
		if err := d.DB.QueryRow(ctx, `SELECT count(*)`+from, args...).Scan(&total); err != nil {
			return err
		}
		args = append(args, enum.ReviewPending, p.PageSize, p.Offset())
		n := len(args)
		rows, err := d.DB.Query(ctx, `SELECT `+reviewdb.Cols+from+` ORDER BY ('gray' = ANY (rv.risk_tags)) DESC,
			CASE WHEN rv.status = $`+itoa(n-2)+` THEN rv.submitted_at END ASC NULLS LAST, rv.submitted_at DESC, rv.id DESC
			LIMIT $`+itoa(n-1)+` OFFSET $`+itoa(n), args...)
		if err != nil {
			return err
		}
		var rvs []*reviewdb.Review
		for rows.Next() {
			x, err := reviewdb.Scan(rows)
			if err != nil {
				rows.Close()
				return err
			}
			rvs = append(rvs, x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		// 本页审核单一次批量组装（list_batch.go），不再逐行调 buildReview
		items, err := buildReviews(ctx, d, rvs, nowOf(d))
		if err != nil {
			return err
		}
		httpx.OK(w, httpx.NewList(items, total, p))
		return nil
	})
}

type decideReq struct {
	Opinion string   `json:"opinion"`
	Reasons []string `json:"reasons"` // 驳回原因快捷项（可选）：model_identity / metering / price / contact_info / other
	// DecideGray：本单验真报告是未裁决的灰区时，同一事务里先按同一条意见登记灰区裁决（通过 = 放行，驳回 = 不予放行），
	// 再通过并上架 / 驳回，运营只写一次理由。驳回时只有 reasons 含 model_identity 才允许带。
	DecideGray bool `json:"decide_gray"`
}

// ReasonModelIdentity 是驳回原因「模型一致性不符」。
const ReasonModelIdentity = "model_identity"

func hasReason(rs []string, code string) bool {
	for _, r := range rs {
		if r == code {
			return true
		}
	}
	return false
}

// decideGrayWith 在审核事务里登记灰区裁决：只有最近一份全量验真是未裁决的灰区时才写；已裁决或不是灰区时不动。
func decideGrayWith(ctx context.Context, tx db.Querier, l *asset.Listing, decision int16, opinion string, staff int64) error {
	a, err := verification.ApprovalCheck(ctx, tx, l.ID)
	if errors.Is(err, verification.ErrNoReport) {
		return nil
	}
	if err != nil {
		return err
	}
	if a.Verdict != enum.VerdictGray || a.Decision != nil {
		return nil
	}
	if n := len([]rune(opinion)); n < 2 || n > 1000 {
		return httpx.BadRequest("灰区放行或驳回须填写理由（2–1000 字），同一条理由同时作为灰区裁决理由与审核意见")
	}
	ptx, ok := tx.(pgx.Tx)
	if !ok {
		return errors.New("review: 灰区裁决需要事务")
	}
	return verification.DecideGray(ctx, ptx, a.ReportID, decision, opinion, staff)
}

// decide 包装审核动作：锁审核单与挂牌，执行 fn，写审计。
func decide(d *app.Deps, action string, fn func(ctx context.Context, tx db.Querier, s *Service, rv *reviewdb.Review, l *asset.Listing, req decideReq, staff int64, now time.Time) error) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		id, err := httpx.PathID(r, "id", ids.ListingReview)
		if err != nil {
			return err
		}
		var req decideReq
		if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
			return err
		}
		req.Opinion = strings.TrimSpace(req.Opinion)
		if len([]rune(req.Opinion)) > 2000 {
			return httpx.BadRequest("意见不超过 2000 字")
		}
		staff := auth.StaffSession(ctx).SubjectID
		svc := &Service{d: d}
		var out ReviewDTO
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			rv, err := reviewdb.Get(ctx, tx, id, true)
			if errors.Is(err, reviewdb.ErrNotFound) {
				return httpx.NotFound("审核单不存在")
			}
			if err != nil {
				return err
			}
			if rv.Status != enum.ReviewPending {
				return httpx.Conflict("该审核单不在「待审核」状态（当前：" + enum.ReviewStatus(rv.Status).Code() + "）")
			}
			l, err := asset.GetListing(ctx, tx, rv.ListingID, true)
			if err != nil {
				return err
			}
			now := svc.now()
			before := map[string]any{"status": enum.ReviewStatus(rv.Status), "listing_status": enum.ListingStatus(l.Status)}
			if err := fn(ctx, tx, svc, rv, l, req, staff, now); err != nil {
				return asHTTP(err)
			}
			if err := notifyDecision(ctx, tx, action, rv, l, req.Opinion); err != nil {
				return err
			}
			after, err := reviewdb.Get(ctx, tx, id, false)
			if err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "listing_review", ObjectID: ids.Format(ids.ListingReview, id), Before: before,
				After: map[string]any{"status": enum.ReviewStatus(after.Status), "listing_status": enum.ListingStatus(l.Status), "opinion": req.Opinion, "reasons": req.Reasons}})
		})
		if err != nil {
			return err
		}
		rv, err := reviewdb.Get(ctx, d.DB, id, false)
		if err != nil {
			return err
		}
		var model string
		_ = d.DB.QueryRow(ctx, `SELECT model_code FROM listings WHERE id = $1`, rv.ListingID).Scan(&model)
		listingsync.RefreshMarket(ctx, d, model)
		if out, err = buildReview(ctx, d, rv, nowOf(d)); err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}

// approve：通过并上架。新上架 → 审核单通过、挂牌「上架生效中」（PENDING_REVIEW + activation_requested_at），同事务入队 deployment.upsert，
// worker 注册正式 deployment、回读四项单价与 weight、order 一致后才置 LISTED；换主机名的变更 → 原子切换到新配置。
// 必过项失败不可强制通过；灰区须先在验真页裁决放行；灰区、低价放行必填意见。
func approve(ctx context.Context, tx db.Querier, s *Service, rv *reviewdb.Review, l *asset.Listing, req decideReq, staff int64, now time.Time) error {
	if req.DecideGray {
		// 先看卖家侧：卖出能力无效时不写灰区裁决，直接告诉运营真正的原因
		if msg := sellerBlock(ctx, tx, l); msg != "" {
			return httpx.Conflict(msg)
		}
		if err := decideGrayWith(ctx, tx, l, enum.ApprovalApproved, req.Opinion, staff); err != nil {
			return err
		}
	}
	if msg := approveBlock(ctx, tx, rv, l); msg != "" {
		return httpx.Conflict(msg)
	}
	tags, err := RiskTags(ctx, tx, s.d.Settings, l.ID, hasTag(rv.RiskTags, TagGray))
	if err != nil {
		return err
	}
	if (hasTag(tags, TagGray) || hasTag(tags, TagLowPrice) || hasTag(tags, TagBelowMarket)) && req.Opinion == "" {
		return httpx.BadRequest("灰区或低价放行必须填写审核意见")
	}
	if hasTag(tags, TagOverheadIncreased) && req.Opinion == "" {
		return httpx.BadRequest("附加提示词明显变大的挂牌放行必须填写审核意见")
	}
	if _, err := tx.Exec(ctx, `UPDATE listing_reviews SET risk_tags = $2 WHERE id = $1`, rv.ID, tags); err != nil {
		return err
	}
	if rv.Type == enum.ReviewNew {
		if l.Status != enum.ListingPendingReview || l.ActivationRequestedAt != nil {
			return httpx.Conflict("挂牌不在待审核状态")
		}
		if err := reviewdb.SetStatus(ctx, tx, rv.ID, enum.ReviewApproved, staff, req.Opinion, now); err != nil {
			return err
		}
		watch := ""
		if hasTag(tags, TagLowPrice) || hasTag(tags, TagBelowMarket) {
			watch = "low"
		}
		days := int64(14)
		if s.d.Settings != nil {
			if v, err := s.d.Settings.Int64(ctx, "low_price_watch_days"); err == nil {
				days = v
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE listings SET activation_requested_at = $2, auto_approved = false,
			low_price_watch_until = CASE WHEN $3 = 'low' THEN $4::timestamptz ELSE low_price_watch_until END WHERE id = $1`,
			l.ID, now, watch, now.Add(time.Duration(days)*24*time.Hour)); err != nil {
			return err
		}
		// 新卖家 100% 事后抽查（抽查期内不结算、指纹抽检加密到每 2 小时）按新卖家身份内置，
		// 异常转人工的单人工通过后照样建抽查单——执行控制不因为「已经有人看过」就跳过
		if f, err := s.loadFacts(ctx, tx, l.ID, tags, now); err != nil {
			return err
		} else if f.NewSeller && !f.PlatformSelf {
			if err := s.openNewSellerAudit(ctx, tx, rv.ID, l.ID, l.SellerID, now); err != nil {
				return err
			}
		}
		// 首个上架采集：把本挂牌采集的候选基线设为模型当前基线（模型已有基线时不动）
		if _, err := verification.ActivateFirstListingBaseline(ctx, tx, l.ModelCode, l.ID); err != nil {
			return err
		}
		if hasTag(tags, TagOverheadIncreased) {
			// 运营人工复核认可新的附加量：基线 = 生效值（与运营解除 overhead 暂停同口径，审计同一动作）
			if err := resetOverheadBaseline(ctx, tx, l.ID, l.OverheadBaseline, staff); err != nil {
				return err
			}
		}
		_, err := listingsync.Enqueue(ctx, tx, l.ID, outbox.KindDeploymentUpsert, "approve")
		return err
	}
	// 变更审核（主机名变了的完整验真，或改上游模型名的灰区）：通过后切换
	if err := reviewdb.SetStatus(ctx, tx, rv.ID, enum.ReviewApproved, staff, req.Opinion, now); err != nil {
		return err
	}
	if rv.AssetVersionID == nil {
		return httpx.Conflict("审核单缺少资产版本")
	}
	return maybeApplyChange(ctx, tx, *rv.AssetVersionID, now)
}

// resetOverheadBaseline 在通过「附加提示词明显变大」的上架时把基线改为生效值，记审计 listing.overhead_baseline_reset。
// staff = 0 表示系统认可（附加量由卖家承担且稳定时免审放行）。
func resetOverheadBaseline(ctx context.Context, tx db.Querier, listingID int64, before *int64, staff int64) error {
	var in *int64
	if err := tx.QueryRow(ctx, `UPDATE listings SET overhead_baseline_tokens = overhead_in_tokens, overhead_baseline_legacy = false WHERE id = $1 RETURNING overhead_in_tokens`, listingID).
		Scan(&in); err != nil {
		return err
	}
	e := audit.Entry{ActorType: enum.ActorStaff, ActorID: staff, Action: "listing.overhead_baseline_reset",
		ObjectType: "listing", ObjectID: ids.Format(ids.Listing, listingID), Before: map[string]any{"overhead_baseline_tokens": before},
		After: map[string]any{"overhead_baseline_tokens": in, "via": "review_approve"}}
	if staff == 0 {
		e.ActorType, e.After = enum.ActorSystem, map[string]any{"overhead_baseline_tokens": in, "via": "review_auto"}
	}
	return audit.Write(ctx, tx, e)
}

// reject：驳回（必填原因）。新上架 → 挂牌已驳回；变更 → 放弃变更，旧版本继续服务。
func reject(ctx context.Context, tx db.Querier, s *Service, rv *reviewdb.Review, l *asset.Listing, req decideReq, staff int64, now time.Time) error {
	if req.Opinion == "" {
		return httpx.BadRequest("驳回必须填写原因")
	}
	if req.DecideGray {
		// 驳回只在选了「模型一致性不符」时才同时登记灰区「不予放行」；价格、联系方式等原因驳回，灰区报告保持待裁决
		if !hasReason(req.Reasons, ReasonModelIdentity) {
			return httpx.BadRequest("只有驳回原因选了「模型一致性不符」才同时登记灰区不予放行；其他原因驳回请不要勾选灰区裁决")
		}
		if err := decideGrayWith(ctx, tx, l, enum.ApprovalRejected, req.Opinion, staff); err != nil {
			return err
		}
	}
	if rv.Type == enum.ReviewNew {
		if l.ActivationRequestedAt != nil {
			return httpx.Conflict("审核已通过，正在上架生效")
		}
		if err := asset.CancelVerification(ctx, tx, l.ID, "rejected"); err != nil {
			return err
		}
		if err := asset.Transition(ctx, tx, l, asset.Move{To: enum.ListingRejected, ActorType: enum.ActorStaff, ActorID: staff, Note: req.Opinion, Now: now,
			Action: "listing.review_reject"}); err != nil {
			return err
		}
		return reviewdb.SetStatus(ctx, tx, rv.ID, enum.ReviewRejected, staff, req.Opinion, now)
	}
	if rv.AssetVersionID == nil {
		return httpx.Conflict("审核单缺少资产版本")
	}
	return rejectChange(ctx, tx, *rv.AssetVersionID, staff, req.Opinion, now)
}

// requestInfo：要求补充（必填说明）：挂牌回到草稿，审核单「待补充」；卖家补完重提时接入配置没变则复用 7 天内的验真报告。
func requestInfo(ctx context.Context, tx db.Querier, s *Service, rv *reviewdb.Review, l *asset.Listing, req decideReq, staff int64, now time.Time) error {
	if req.Opinion == "" {
		return httpx.BadRequest("要求补充必须填写说明")
	}
	if rv.Type != enum.ReviewNew {
		return httpx.Conflict("变更审核不能要求补充，请驳回（旧配置继续服务）")
	}
	if l.ActivationRequestedAt != nil {
		return httpx.Conflict("审核已通过，正在上架生效")
	}
	if err := asset.Transition(ctx, tx, l, asset.Move{To: enum.ListingDraft, ActorType: enum.ActorStaff, ActorID: staff, Note: req.Opinion, Now: now,
		Action: "listing.request_info"}); err != nil {
		return err
	}
	return reviewdb.SetStatus(ctx, tx, rv.ID, enum.ReviewNeedMore, staff, req.Opinion, now)
}

func hasTag(tags []string, t string) bool {
	for _, x := range tags {
		if x == t {
			return true
		}
	}
	return false
}
