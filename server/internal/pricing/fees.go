package pricing

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// 平台服务费规则（财务发起、超管复核）：
//   - 只有两级：卖家特殊费率 > 平台默认费率；
//   - 下限取平台默认行的 min_rate_ppm，任何卖家特殊费率不得低于它，不设 0 服务费期；
//   - 费率在请求开始时刻快照（FeeRateAt），新规则只对生效之后开始的请求生效；
//   - status：1 待复核 2 已生效 3 已驳回（enum.ApprovalStatus），只有已生效的参与计费，区间排他只约束已生效行。

// ErrNoPlatformRule 表示该时刻没有生效的平台默认费率（配置缺失，计费应告警并按失败处理）。
var ErrNoPlatformRule = errors.New("pricing: 没有生效的平台默认服务费率")

// FeeRate 是某卖家在某时刻的服务费率快照。
type FeeRate struct {
	RatePPM    money.PPM
	MinRatePPM money.PPM // 平台默认行的下限
	RuleID     int64     // 实际采用的规则
	Special    bool      // 是否卖家特殊费率
}

// FeeRateAt 返回卖家在 t 时刻（请求开始时刻）的服务费率：卖家特殊费率优先，否则平台默认；结果不低于平台默认行的 min_rate_ppm。
// 自营和探针的 0 费率由调用方处理，不经过这里。
func FeeRateAt(ctx context.Context, q db.Querier, sellerID int64, t time.Time) (FeeRate, error) {
	var out FeeRate
	var pid, prate, pmin int64
	err := q.QueryRow(ctx, `SELECT id, rate_ppm, min_rate_ppm FROM service_fee_rules
		WHERE scope = $1 AND scope_id = 0 AND status = $2 AND effective_from <= $3 AND (effective_to IS NULL OR effective_to > $3)
		ORDER BY effective_from DESC LIMIT 1`, enum.FeeScopePlatform, enum.ApprovalApproved, t).Scan(&pid, &prate, &pmin)
	if db.IsNoRows(err) {
		return out, ErrNoPlatformRule
	}
	if err != nil {
		return out, err
	}
	out = FeeRate{RatePPM: money.PPM(prate), MinRatePPM: money.PPM(pmin), RuleID: pid}
	if sellerID != 0 {
		var sid, srate int64
		err = q.QueryRow(ctx, `SELECT id, rate_ppm FROM service_fee_rules
			WHERE scope = $1 AND scope_id = $2 AND status = $3 AND effective_from <= $4 AND (effective_to IS NULL OR effective_to > $4)
			ORDER BY effective_from DESC LIMIT 1`, enum.FeeScopeSeller, sellerID, enum.ApprovalApproved, t).Scan(&sid, &srate)
		switch {
		case err == nil:
			out.RatePPM, out.RuleID, out.Special = money.PPM(srate), sid, true
		case !db.IsNoRows(err):
			return out, err
		}
	}
	if out.RatePPM < out.MinRatePPM {
		out.RatePPM = out.MinRatePPM
	}
	return out, nil
}

type feeRuleDTO struct {
	ID            string              `json:"id"`
	Scope         enum.FeeScope       `json:"scope"`
	SellerID      *string             `json:"seller_id"`
	SellerName    *string             `json:"seller_name,omitempty"` // 卖家特殊费率的卖家名称（昵称、企业名称或脱敏手机号）
	RatePPM       int64               `json:"rate_ppm"`
	MinRatePPM    int64               `json:"min_rate_ppm"`
	EffectiveFrom time.Time           `json:"effective_from"`
	EffectiveTo   *time.Time          `json:"effective_to"`
	Status        enum.ApprovalStatus `json:"status"`
	InEffect      bool                `json:"in_effect"` // 已生效且当前时刻在区间内
	Note          *string             `json:"note"`
	CreatedBy     *string             `json:"created_by"`
	ReviewedBy    *string             `json:"reviewed_by"`
	// CreatedByName、ReviewedByName 是后台账号显示名（display_name，未设时 username）
	CreatedByName  *string    `json:"created_by_name"`
	ReviewedByName *string    `json:"reviewed_by_name"`
	ReviewOpinion  *string    `json:"review_opinion"`
	ReviewedAt     *time.Time `json:"reviewed_at"`
	CreatedAt      time.Time  `json:"created_at"`
}

var feeCols = `id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, effective_to, status, note, created_by, reviewed_by,
	review_opinion, reviewed_at, created_at,
	(SELECT COALESCE(NULLIF(st.display_name, ''), st.username) FROM staff st WHERE st.id = service_fee_rules.created_by),
	(SELECT COALESCE(NULLIF(st.display_name, ''), st.username) FROM staff st WHERE st.id = service_fee_rules.reviewed_by),
	CASE WHEN service_fee_rules.scope = 2 THEN ` + market.AdminAccountNameSQL("service_fee_rules.scope_id") + ` END`

func scanFee(row interface{ Scan(...any) error }, now time.Time) (feeRuleDTO, error) {
	var r feeRuleDTO
	var id, scopeID int64
	var scope, status int16
	var createdBy, reviewedBy *int64
	if err := row.Scan(&id, &scope, &scopeID, &r.RatePPM, &r.MinRatePPM, &r.EffectiveFrom, &r.EffectiveTo, &status, &r.Note,
		&createdBy, &reviewedBy, &r.ReviewOpinion, &r.ReviewedAt, &r.CreatedAt, &r.CreatedByName, &r.ReviewedByName, &r.SellerName); err != nil {
		return r, err
	}
	r.ID = ids.Format(ids.FeeRule, id)
	r.Scope, r.Status = enum.FeeScope(scope), enum.ApprovalStatus(status)
	if scope == enum.FeeScopeSeller {
		s := ids.Format(ids.User, scopeID)
		r.SellerID = &s
	}
	if createdBy != nil {
		s := ids.Format(ids.Staff, *createdBy)
		r.CreatedBy = &s
	}
	if reviewedBy != nil {
		s := ids.Format(ids.Staff, *reviewedBy)
		r.ReviewedBy = &s
	}
	r.InEffect = status == enum.ApprovalApproved && !r.EffectiveFrom.After(now) && (r.EffectiveTo == nil || r.EffectiveTo.After(now))
	return r, nil
}

// GET /api/admin/service-fee-rules?scope=&seller_id=&status=&page=&page_size=
func listFeeRules(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		p, err := httpx.ParsePage(r)
		if err != nil {
			return err
		}
		q := r.URL.Query()
		where := []string{"true"}
		var args []any
		add := func(cond string, v any) {
			args = append(args, v)
			where = append(where, strings.ReplaceAll(cond, "?", "$"+itoa(len(args))))
		}
		if s := q.Get("scope"); s != "" {
			v, err := enum.ParseFeeScope(s)
			if err != nil {
				return httpx.BadRequest("适用范围不正确")
			}
			add("scope = ?", v)
		}
		if s := q.Get("status"); s != "" {
			v, err := enum.ParseApprovalStatus(s)
			if err != nil {
				return httpx.BadRequest("状态不正确")
			}
			add("status = ?", v)
		}
		if s := q.Get("seller_id"); s != "" {
			id, err := ids.Parse(ids.User, s)
			if err != nil {
				return httpx.BadRequest("请输入正确的卖家用户 ID")
			}
			add("scope_id = ?", id)
		}
		cond := strings.Join(where, " AND ")
		var total int64
		if err := d.DB.QueryRow(r.Context(), `SELECT count(*) FROM service_fee_rules WHERE `+cond, args...).Scan(&total); err != nil {
			return err
		}
		args = append(args, p.PageSize, p.Offset())
		rows, err := d.DB.Query(r.Context(), `SELECT `+feeCols+` FROM service_fee_rules WHERE `+cond+
			` ORDER BY created_at DESC, id DESC LIMIT $`+itoa(len(args)-1)+` OFFSET $`+itoa(len(args)), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		now := nowOf(d)
		var items []feeRuleDTO
		for rows.Next() {
			it, err := scanFee(rows, now)
			if err != nil {
				return err
			}
			items = append(items, it)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		httpx.OK(w, httpx.NewList(items, total, p))
		return nil
	})
}

type createFeeReq struct {
	Scope         enum.FeeScope `json:"scope"`
	SellerID      string        `json:"seller_id"`
	RatePPM       *int64        `json:"rate_ppm"`
	MinRatePPM    *int64        `json:"min_rate_ppm"`
	EffectiveFrom *time.Time    `json:"effective_from"`
	Note          string        `json:"note"`
}

// POST /api/admin/service-fee-rules（财务发起：单管理员模式下发起即生效；否则只写待复核，不影响计费）
func createFeeRule(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		var req createFeeReq
		if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
			return err
		}
		staff := auth.StaffSession(r.Context())
		now := nowOf(d)
		if req.RatePPM == nil || *req.RatePPM < 0 || *req.RatePPM > 1_000_000 {
			return httpx.BadRequest("请填写服务费率（0–100%）")
		}
		from := now
		if req.EffectiveFrom != nil {
			from = req.EffectiveFrom.UTC()
			if from.Before(now.Add(-time.Minute)) {
				return httpx.BadRequest("生效时间不能早于当前时间")
			}
			if from.Before(now) {
				from = now
			}
		}
		if len([]rune(req.Note)) > 500 {
			return httpx.BadRequest("说明不超过 500 字")
		}
		var scopeID int64
		var minRate int64
		switch int16(req.Scope) {
		case enum.FeeScopePlatform:
			if req.SellerID != "" {
				return httpx.BadRequest("平台默认费率不能指定卖家")
			}
			if req.MinRatePPM == nil || *req.MinRatePPM < 0 || *req.MinRatePPM > 1_000_000 {
				return httpx.BadRequest("平台默认费率须填写最低服务费率")
			}
			if *req.MinRatePPM > *req.RatePPM {
				return httpx.BadRequest("平台默认费率不得低于最低服务费率")
			}
			if *req.MinRatePPM == 0 || *req.RatePPM == 0 {
				return httpx.BadRequest("服务费率与最低服务费率均须大于 0")
			}
			minRate = *req.MinRatePPM
		case enum.FeeScopeSeller:
			id, err := ids.Parse(ids.User, req.SellerID)
			if err != nil {
				return httpx.BadRequest("卖家特殊费率须指定卖家")
			}
			if req.MinRatePPM != nil {
				return httpx.BadRequest("最低服务费率只能在平台默认费率上设置")
			}
			var exists bool
			if err := d.DB.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, id).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return httpx.NotFound("卖家不存在")
			}
			floor, err := FeeRateAt(r.Context(), d.DB, 0, from)
			if err != nil && !errors.Is(err, ErrNoPlatformRule) {
				return err
			}
			if err == nil && money.PPM(*req.RatePPM) < floor.MinRatePPM {
				return httpx.BadRequest("卖家特殊费率不得低于平台最低服务费率（" + pctText(int64(floor.MinRatePPM)) + "）")
			}
			scopeID = id
		default:
			return httpx.BadRequest("适用范围不正确")
		}
		id := newID()
		var dto feeRuleDTO
		err := db.InTx(r.Context(), d.DB, func(tx pgx.Tx) error {
			// 单管理员模式下发起即生效——同一事务里做原来复核通过时的生效检查（activateRule：同范围不能已有更晚生效的规则，
			// 当前生效的截止到 from），直接写成已生效，复核人记为发起人，另记审计 approval.one_step
			oneStep := approval.OneStep(r.Context(), tx)
			status := enum.ApprovalPending
			if oneStep {
				if err := activateRule(r.Context(), tx, int16(req.Scope), scopeID, from); err != nil {
					return err
				}
				status = enum.ApprovalApproved
			}
			_, err := tx.Exec(r.Context(), `INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status, created_by, note,
					reviewed_by, reviewed_at)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9, CASE WHEN $10 THEN $8::bigint END, CASE WHEN $10 THEN $11::timestamptz END)`,
				id, int16(req.Scope), scopeID, *req.RatePPM, minRate, from, status, staff.SubjectID, nullStr(req.Note), oneStep, now)
			if db.IsUniqueViolation(err, "service_fee_rules_pending_uq") {
				return httpx.Conflict("该范围已有一条待复核的费率规则，先复核或驳回它")
			}
			if err != nil {
				return err
			}
			dto, err = scanFee(tx.QueryRow(r.Context(), `SELECT `+feeCols+` FROM service_fee_rules WHERE id = $1`, id), now)
			if err != nil {
				return err
			}
			if err := audit.Write(r.Context(), tx, audit.Entry{Action: "fee_rule.create", ObjectType: "service_fee_rule", ObjectID: dto.ID, After: dto}); err != nil {
				return err
			}
			if !oneStep {
				return nil
			}
			if err := audit.Write(r.Context(), tx, audit.Entry{Action: "fee_rule.approve", ObjectType: "service_fee_rule", ObjectID: dto.ID, After: dto}); err != nil {
				return err
			}
			return approval.RecordOneStep(r.Context(), tx, "fee_rule.review", "service_fee_rule", dto.ID)
		})
		if err != nil {
			return err
		}
		httpx.OK(w, dto)
		return nil
	})
}

type reviewFeeReq struct {
	Approve *bool  `json:"approve"`
	Opinion string `json:"opinion"`
}

// POST /api/admin/service-fee-rules/{id}/review（超管复核；复核人不得是发起人。单管理员模式下发起即生效，只有关掉该模式时发起的才会走到这里）
func reviewFeeRule(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		id, err := httpx.PathID(r, "id", ids.FeeRule)
		if err != nil {
			return err
		}
		var req reviewFeeReq
		if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
			return err
		}
		if req.Approve == nil {
			return httpx.BadRequest("请选择通过或驳回")
		}
		if !*req.Approve && strings.TrimSpace(req.Opinion) == "" {
			return httpx.BadRequest("驳回必须填写意见")
		}
		staff := auth.StaffSession(r.Context())
		now := nowOf(d)
		var dto feeRuleDTO
		err = db.InTx(r.Context(), d.DB, func(tx pgx.Tx) error {
			var scope, status int16
			var scopeID int64
			var createdBy *int64
			var from time.Time
			err := tx.QueryRow(r.Context(), `SELECT scope, scope_id, status, created_by, effective_from FROM service_fee_rules WHERE id = $1 FOR UPDATE`, id).
				Scan(&scope, &scopeID, &status, &createdBy, &from)
			if db.IsNoRows(err) {
				return httpx.NotFound("规则不存在")
			}
			if err != nil {
				return err
			}
			before, _ := scanFee(tx.QueryRow(r.Context(), `SELECT `+feeCols+` FROM service_fee_rules WHERE id = $1`, id), now)
			if status != enum.ApprovalPending {
				return httpx.Conflict("该规则已复核")
			}
			if createdBy != nil && *createdBy == staff.SubjectID {
				if err := approval.Self(r.Context(), tx, httpx.E(httpx.CodeForbidden, "复核人不得是发起人"), "fee_rule.review", "service_fee_rule", ids.Format(ids.FeeRule, id)); err != nil {
					return err
				}
			}
			if !*req.Approve {
				if _, err := tx.Exec(r.Context(), `UPDATE service_fee_rules SET status = $2, reviewed_by = $3, reviewed_at = $4, review_opinion = $5 WHERE id = $1`,
					id, enum.ApprovalRejected, staff.SubjectID, now, req.Opinion); err != nil {
					return err
				}
			} else {
				if from.Before(now) {
					from = now // 新费率只对生效之后开始的请求生效
				}
				if err := activateRule(r.Context(), tx, scope, scopeID, from); err != nil {
					return err
				}
				if _, err := tx.Exec(r.Context(), `UPDATE service_fee_rules SET status = $2, reviewed_by = $3, reviewed_at = $4, review_opinion = $5, effective_from = $6 WHERE id = $1`,
					id, enum.ApprovalApproved, staff.SubjectID, now, nullStr(req.Opinion), from); err != nil {
					return err
				}
			}
			dto, err = scanFee(tx.QueryRow(r.Context(), `SELECT `+feeCols+` FROM service_fee_rules WHERE id = $1`, id), now)
			if err != nil {
				return err
			}
			action := "fee_rule.approve"
			if !*req.Approve {
				action = "fee_rule.reject"
			}
			return audit.Write(r.Context(), tx, audit.Entry{Action: action, ObjectType: "service_fee_rule", ObjectID: dto.ID, Before: before, After: dto})
		})
		if err != nil {
			return err
		}
		httpx.OK(w, dto)
		return nil
	})
}

// activateRule 在把一条规则改为已生效之前调用（同一事务）：同范围已有更晚生效的已生效规则时拒绝（避免区间交错），
// 否则把当前生效的规则截止到 from。超管复核（reviewFeeRule）与初始化导入（InsertApprovedPlatformRule）共用。
func activateRule(ctx context.Context, tx pgx.Tx, scope int16, scopeID int64, from time.Time) error {
	var later bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM service_fee_rules WHERE scope = $1 AND scope_id = $2 AND status = $3 AND effective_from >= $4)`,
		scope, scopeID, enum.ApprovalApproved, from).Scan(&later); err != nil {
		return err
	}
	if later {
		return httpx.Conflict("该范围已有更晚生效的规则，请调整生效时间后重新发起")
	}
	_, err := tx.Exec(ctx, `UPDATE service_fee_rules SET effective_to = $4, updated_at = now()
		WHERE scope = $1 AND scope_id = $2 AND status = $3 AND effective_from < $4 AND (effective_to IS NULL OR effective_to > $4)`,
		scope, scopeID, enum.ApprovalApproved, from)
	return err
}

// ValidatePlatformRule 是平台默认费率的取值校验（与 POST /api/admin/service-fee-rules 的 scope=platform 相同）。
func ValidatePlatformRule(ratePPM, minRatePPM int64) error {
	switch {
	case ratePPM <= 0 || ratePPM > 1_000_000 || minRatePPM <= 0 || minRatePPM > 1_000_000:
		return httpx.BadRequest("服务费率与最低服务费率均须大于 0，且不超过 100%")
	case minRatePPM > ratePPM:
		return httpx.BadRequest("平台默认费率不得低于最低服务费率")
	}
	return nil
}

// InsertApprovedPlatformRule 写一条已复核的平台默认费率（初始化导入经超管复核后调用）：发起人 createdBy、复核人 reviewedBy
// 必须不同（表约束），生效时间早于 now 时取 now，截止当前生效的规则的规则与超管复核相同（activateRule）。返回规则 ID。
func InsertApprovedPlatformRule(ctx context.Context, tx pgx.Tx, ratePPM, minRatePPM int64, from time.Time, createdBy, reviewedBy int64,
	note, opinion string, now time.Time) (int64, error) {
	if err := ValidatePlatformRule(ratePPM, minRatePPM); err != nil {
		return 0, err
	}
	if from.Before(now) {
		from = now
	}
	if err := activateRule(ctx, tx, enum.FeeScopePlatform, 0, from); err != nil {
		return 0, err
	}
	id := newID()
	_, err := tx.Exec(ctx, `INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status, created_by, note,
			reviewed_by, reviewed_at, review_opinion)
		VALUES ($1, $2, 0, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		id, enum.FeeScopePlatform, ratePPM, minRatePPM, from, enum.ApprovalApproved, createdBy, nullStr(note), reviewedBy, now, nullStr(opinion))
	if err != nil {
		return 0, err
	}
	return id, nil
}
