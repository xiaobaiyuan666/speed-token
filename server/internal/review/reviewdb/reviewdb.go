// Package reviewdb 是上架审核单 listing_reviews 的读写（review 模块的表）。
//
// 单独成包是为了让 asset（提交、撤回、换 Key 时建单）和 review（审核接口、验真回调）都能用，又不形成 asset ↔ review 的 import 环：
// review import asset（状态机），asset import reviewdb。
package reviewdb

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// Review 是 listing_reviews 的一行。
type Review struct {
	ID               int64
	ListingID        int64
	AssetVersionID   *int64
	Type             int16
	Status           int16
	ReportID         *int64
	ApplicantID      *int64
	ReviewerID       *int64
	Opinion          *string
	RiskTags         []string
	SubmittedAt      time.Time
	DecidedAt        *time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
	SellerStatements json.RawMessage
	ReusedReport     bool
}

// Cols 是 Scan 对应的列（表别名 rv）。
const Cols = `rv.id, rv.listing_id, rv.asset_version_id, rv.type, rv.status, rv.verification_report_id, rv.applicant_id, rv.reviewer_id,
	rv.opinion, rv.risk_tags, rv.submitted_at, rv.decided_at, rv.created_at, rv.updated_at, rv.seller_statements, rv.reused_report`

// Scan 读一行。
func Scan(row interface{ Scan(...any) error }) (*Review, error) {
	var r Review
	err := row.Scan(&r.ID, &r.ListingID, &r.AssetVersionID, &r.Type, &r.Status, &r.ReportID, &r.ApplicantID, &r.ReviewerID,
		&r.Opinion, &r.RiskTags, &r.SubmittedAt, &r.DecidedAt, &r.CreatedAt, &r.UpdatedAt, &r.SellerStatements, &r.ReusedReport)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// ErrNotFound 表示审核单不存在。
var ErrNotFound = errors.New("reviewdb: 审核单不存在")

// ErrActiveExists 表示该挂牌已有进行中的审核单（待验真或待审核）。
var ErrActiveExists = errors.New("reviewdb: 该挂牌已有进行中的审核单")

// New 是新建审核单的参数。
type New struct {
	ListingID      int64
	AssetVersionID int64
	Type           int16 // enum.Review*
	Status         int16 // 一般为 enum.ReviewAwaitVerify
	ApplicantID    int64
	ReportID       int64 // 复用的验真报告（补充后重提且接入配置未变）
	ReusedReport   bool
	RiskTags       []string
	Now            time.Time
}

// Create 新建审核单。
func Create(ctx context.Context, q db.Querier, n New) (int64, error) {
	id := ids.New()
	if n.RiskTags == nil {
		n.RiskTags = []string{}
	}
	_, err := q.Exec(ctx, `INSERT INTO listing_reviews (id, listing_id, asset_version_id, type, status, verification_report_id, applicant_id,
		risk_tags, submitted_at, reused_report, created_at, updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$9,$9)`,
		id, n.ListingID, nz(n.AssetVersionID), n.Type, n.Status, nz(n.ReportID), nz(n.ApplicantID), n.RiskTags, n.Now, n.ReusedReport)
	if db.IsUniqueViolation(err, "listing_reviews_active_uq") {
		return 0, ErrActiveExists
	}
	return id, err
}

func nz(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

// Get 按 ID 读审核单。
func Get(ctx context.Context, q db.Querier, id int64, forUpdate bool) (*Review, error) {
	sql := `SELECT ` + Cols + ` FROM listing_reviews rv WHERE rv.id = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	r, err := Scan(q.QueryRow(ctx, sql, id))
	if db.IsNoRows(err) {
		return nil, ErrNotFound
	}
	return r, err
}

// Active 读挂牌进行中的审核单（待验真或待审核）；没有返回 ErrNotFound。
func Active(ctx context.Context, q db.Querier, listingID int64, forUpdate bool) (*Review, error) {
	sql := `SELECT ` + Cols + ` FROM listing_reviews rv WHERE rv.listing_id = $1 AND rv.status IN ($2, $3)`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	r, err := Scan(q.QueryRow(ctx, sql, listingID, enum.ReviewAwaitVerify, enum.ReviewPending))
	if db.IsNoRows(err) {
		return nil, ErrNotFound
	}
	return r, err
}

// Latest 读挂牌最近一张审核单；没有返回 ErrNotFound。
func Latest(ctx context.Context, q db.Querier, listingID int64) (*Review, error) {
	r, err := Scan(q.QueryRow(ctx, `SELECT `+Cols+` FROM listing_reviews rv WHERE rv.listing_id = $1 ORDER BY rv.submitted_at DESC, rv.id DESC LIMIT 1`, listingID))
	if db.IsNoRows(err) {
		return nil, ErrNotFound
	}
	return r, err
}

// SetStatus 更新审核单状态；终态（通过、驳回、撤回、待补充）写 decided_at。reviewerID 为 0 表示系统。
func SetStatus(ctx context.Context, q db.Querier, id int64, status int16, reviewerID int64, opinion string, now time.Time) error {
	var decided any
	switch status {
	case enum.ReviewApproved, enum.ReviewRejected, enum.ReviewWithdrawn, enum.ReviewNeedMore:
		decided = now
	}
	var op any
	if opinion != "" {
		op = opinion
	}
	_, err := q.Exec(ctx, `UPDATE listing_reviews SET status = $2, reviewer_id = COALESCE($3, reviewer_id), opinion = COALESCE($4, opinion),
		decided_at = COALESCE($5, decided_at), updated_at = $6 WHERE id = $1`, id, status, nz(reviewerID), op, decided, now)
	return err
}

// Statement 是卖家提交的说明材料。
type Statement struct {
	Text     string    `json:"text"`
	FileKeys []string  `json:"file_keys"`
	At       time.Time `json:"at"`
}

// AppendStatement 把说明材料附到审核单。
func AppendStatement(ctx context.Context, q db.Querier, id int64, s Statement) error {
	b, err := json.Marshal([]Statement{s})
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `UPDATE listing_reviews SET seller_statements = seller_statements || $2::jsonb, updated_at = $3 WHERE id = $1`, id, b, s.At)
	return err
}
