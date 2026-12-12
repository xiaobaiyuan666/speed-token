package promo

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/redisx"
	"speedtoken/server/internal/risk/acctgroup"
	"speedtoken/server/internal/wallet"
)

// 兑换码。规则：
//  1. 运营建批次：每码金额 0.01～100 元（到分）、码数 1～10000、有效期（结束晚于开始，最长 1 年）、可选只限注册不满 N 天的新用户、
//     默认须有过充值到账才能兑（第 5 条「首次实付后才发赠送」；拉新批次可关掉，与体验额度同一例外口径）。
//  2. 明文码只在建批次的响应里返回一次（库里只存 SHA-256 与尾号）；运营当场复制或下载 CSV。
//  3. 买家在钱包页兑换：一码一次、每人每批一次；同一批次里与已兑换账号相关（acctgroup 赠金拦截）的不能兑，记 coupon_denials。
//     对买家只说「该兑换码不适用于当前账号」，不说具体原因（与体验额度同口径，不教人绕过）。
//  4. 每人每小时兑换失败（码不存在、已被用、不适用）10 次后 429，防穷举。
//  5. 兑到的是赠送余额（ref_type coupon，ref_id = coupon_codes.id，备注带批次名与尾号），不可退、只能用于自营。

const (
	couponMaxAmount   = int64(100 * money.MicrosPerYuan)
	couponMaxCount    = 10000
	couponMaxValidity = 366 * 24 * time.Hour
	redeemFailMax     = 10
	redeemFailWindow  = time.Hour
)

// 被拦原因（coupon_denials.reason）。
const (
	DenyRelated    = "related"
	DenyNotNewUser = "not_new_user"
	DenyUnpaid     = "unpaid"
)

// Batch 是一个兑换码批次。
type Batch struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	AmountMicros  int64      `json:"amount_micros"`
	TotalCount    int        `json:"total_count"`
	RedeemedCount int        `json:"redeemed_count"`
	ValidFrom     time.Time  `json:"valid_from"`
	ValidTo       time.Time  `json:"valid_to"`
	NewUsersOnly  bool       `json:"new_users_only"`
	NewUserDays   int        `json:"new_user_days"`
	RequirePaid   bool       `json:"require_paid"`
	Status        string     `json:"status"` // active / disabled
	State         string     `json:"state"`  // 现算：not_started / running / ended / exhausted / disabled
	Note          *string    `json:"note"`
	CreatedBy     *string    `json:"created_by_name"`
	CreatedAt     time.Time  `json:"created_at"`
	DisabledAt    *time.Time `json:"disabled_at"`
	DisableReason *string    `json:"disable_reason"`
	Denied        int64      `json:"denied_count"`
}

// BatchState 现算批次状态（纯函数）。
func BatchState(status int16, from, to, now time.Time, redeemed, total int) string {
	switch {
	case status == 2:
		return "disabled"
	case redeemed >= total:
		return "exhausted"
	case now.Before(from):
		return "not_started"
	case !now.Before(to):
		return "ended"
	}
	return "running"
}

const batchCols = `b.id, b.name, b.amount, b.total_count, b.redeemed_count, b.valid_from, b.valid_to, b.new_users_only, b.new_user_days,
	b.require_paid, b.status, b.note, (SELECT username FROM staff st WHERE st.id = b.created_by), b.created_at, b.disabled_at, b.disable_reason,
	(SELECT count(*) FROM coupon_denials d WHERE d.batch_id = b.id)`

func scanBatch(row pgx.Row, now time.Time) (*Batch, error) {
	var b Batch
	var id int64
	var st int16
	if err := row.Scan(&id, &b.Name, &b.AmountMicros, &b.TotalCount, &b.RedeemedCount, &b.ValidFrom, &b.ValidTo, &b.NewUsersOnly, &b.NewUserDays,
		&b.RequirePaid, &st, &b.Note, &b.CreatedBy, &b.CreatedAt, &b.DisabledAt, &b.DisableReason, &b.Denied); err != nil {
		return nil, err
	}
	b.ID = ids.Format(ids.CouponBatch, id)
	b.Status = map[int16]string{1: "active", 2: "disabled"}[st]
	b.State = BatchState(st, b.ValidFrom, b.ValidTo, now, b.RedeemedCount, b.TotalCount)
	return &b, nil
}

// CreateBatchReq 是建批次的请求。
type CreateBatchReq struct {
	Name         string    `json:"name"`
	AmountMicros int64     `json:"amount_micros"`
	TotalCount   int       `json:"total_count"`
	ValidFrom    time.Time `json:"valid_from"`
	ValidTo      time.Time `json:"valid_to"`
	NewUsersOnly bool      `json:"new_users_only"`
	NewUserDays  int       `json:"new_user_days"`
	RequirePaid  *bool     `json:"require_paid"` // 不传 = true
	Note         string    `json:"note"`
}

// Validate 校验建批次请求（纯函数，便于单测）；返回规范化后的请求。
func (q CreateBatchReq) Validate() (CreateBatchReq, error) {
	q.Name = strings.TrimSpace(q.Name)
	q.Note = strings.TrimSpace(q.Note)
	if n := utf8.RuneCountInString(q.Name); n < 2 || n > 40 {
		return q, httpx.BadRequest("批次名称 2～40 个字")
	}
	if utf8.RuneCountInString(q.Note) > 200 {
		return q, httpx.BadRequest("备注最多 200 字")
	}
	if q.AmountMicros <= 0 || q.AmountMicros > couponMaxAmount || q.AmountMicros%int64(money.MicrosPerFen) != 0 {
		return q, httpx.BadRequest("每个码的金额 0.01～100 元，精确到分")
	}
	if q.TotalCount < 1 || q.TotalCount > couponMaxCount {
		return q, httpx.BadRequest("码数 1～10000")
	}
	if q.ValidFrom.IsZero() || q.ValidTo.IsZero() || !q.ValidTo.After(q.ValidFrom) {
		return q, httpx.BadRequest("有效期结束时间要晚于开始时间")
	}
	if q.ValidTo.Sub(q.ValidFrom) > couponMaxValidity {
		return q, httpx.BadRequest("有效期最长 1 年")
	}
	if q.NewUserDays == 0 {
		q.NewUserDays = 30
	}
	if q.NewUserDays < 1 || q.NewUserDays > 365 {
		return q, httpx.BadRequest("新用户天数 1～365")
	}
	if q.RequirePaid == nil {
		t := true
		q.RequirePaid = &t
	}
	return q, nil
}

// CreateBatch 建批次并生成码，返回批次与明文码（只此一次）。
func (s *Service) CreateBatch(ctx context.Context, staff int64, req CreateBatchReq) (*Batch, []string, error) {
	req, err := req.Validate()
	if err != nil {
		return nil, nil, err
	}
	now := s.now()
	if !req.ValidTo.After(now) {
		return nil, nil, httpx.BadRequest("有效期已经结束")
	}
	bid := ids.New()
	codes := make([]string, 0, req.TotalCount)
	seen := map[string]bool{}
	for len(codes) < req.TotalCount {
		c, err := NewCode()
		if err != nil {
			return nil, nil, err
		}
		if !seen[c] {
			seen[c] = true
			codes = append(codes, c)
		}
	}
	var note any
	if req.Note != "" {
		note = req.Note
	}
	err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO coupon_batches (id, name, amount, total_count, valid_from, valid_to, new_users_only, new_user_days,
			require_paid, note, created_by, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
			bid, req.Name, req.AmountMicros, req.TotalCount, req.ValidFrom, req.ValidTo, req.NewUsersOnly, req.NewUserDays, *req.RequirePaid, note, staff, now); err != nil {
			return err
		}
		rows := make([][]any, 0, len(codes))
		for _, c := range codes {
			rows = append(rows, []any{ids.New(), bid, CodeHash(c), CodeTail(c)})
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"coupon_codes"}, []string{"id", "batch_id", "code_hash", "code_tail"}, pgx.CopyFromRows(rows)); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorStaff, ActorID: staff, Action: "coupon.batch_create", ObjectType: "coupon_batch",
			ObjectID: ids.Format(ids.CouponBatch, bid), After: map[string]any{"name": req.Name, "amount_micros": req.AmountMicros, "total_count": req.TotalCount,
				"valid_from": req.ValidFrom, "valid_to": req.ValidTo, "new_users_only": req.NewUsersOnly, "new_user_days": req.NewUserDays,
				"require_paid": *req.RequirePaid, "total_micros": req.AmountMicros * int64(req.TotalCount)}})
	})
	if err != nil {
		return nil, nil, err
	}
	b, err := scanBatch(s.DB.QueryRow(ctx, `SELECT `+batchCols+` FROM coupon_batches b WHERE b.id = $1`, bid), now)
	if err != nil {
		return nil, nil, err
	}
	out := make([]string, len(codes))
	for i, c := range codes {
		out[i] = FormatCode(c)
	}
	return b, out, nil
}

// RedeemResult 是兑换结果。
type RedeemResult struct {
	BatchName    string `json:"batch_name"`
	AmountMicros int64  `json:"amount_micros"`
	GiftMicros   int64  `json:"gift_micros"` // 兑换后的赠送余额
	CodeTail     string `json:"code_tail"`
}

var (
	errCodeInvalid  = httpx.NotFound("兑换码不存在，请检查是否输错")
	errCodeUsed     = httpx.Conflict("该兑换码已被使用")
	errNotApplied   = httpx.E(httpx.CodeForbidden, "该兑换码不适用于当前账号")
	errTooManyTries = httpx.E(httpx.CodeTooManyRequests, "兑换失败次数太多，请 1 小时后再试")
)

func failKey(uid int64) string { return redisx.Key("promo", "redeem_fail", ids.Format(ids.User, uid)) }

// tooManyFails 看本小时失败次数（Redis 不可用时不挡）。
func (s *Service) tooManyFails(ctx context.Context, uid int64) bool {
	if s.Redis == nil {
		return false
	}
	n, err := s.Redis.Get(ctx, failKey(uid)).Int64()
	return err == nil && n >= redeemFailMax
}

func (s *Service) countFail(ctx context.Context, uid int64) {
	if s.Redis != nil {
		_, _ = redisx.CountWindow(ctx, s.Redis, failKey(uid), redeemFailWindow)
	}
}

// denial 是事务里判出的「不适用」，需要在事务外单独记一行。
type denial struct {
	batch  int64
	reason string
	hit    *acctgroup.GiftHit
}

// Redeem 兑换一个码。
func (s *Service) Redeem(ctx context.Context, uid int64, raw string) (*RedeemResult, error) {
	if s.tooManyFails(ctx, uid) {
		return nil, errTooManyTries
	}
	norm := NormalizeCode(raw)
	if norm == "" {
		s.countFail(ctx, uid)
		return nil, errCodeInvalid
	}
	now := s.now()
	var res RedeemResult
	var deny *denial
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		deny = nil
		var codeID, batchID int64
		var redeemedBy *int64
		var name string
		var amount int64
		var st int16
		var from, to time.Time
		var total, redeemed, newDays int
		var newOnly, requirePaid bool
		err := tx.QueryRow(ctx, `SELECT c.id, c.batch_id, c.redeemed_by, b.name, b.amount, b.status, b.valid_from, b.valid_to, b.total_count, b.redeemed_count,
				b.new_users_only, b.new_user_days, b.require_paid
			FROM coupon_codes c JOIN coupon_batches b ON b.id = c.batch_id WHERE c.code_hash = $1`, CodeHash(norm)).
			Scan(&codeID, &batchID, &redeemedBy, &name, &amount, &st, &from, &to, &total, &redeemed, &newOnly, &newDays, &requirePaid)
		if db.IsNoRows(err) {
			return errCodeInvalid
		}
		if err != nil {
			return err
		}
		switch BatchState(st, from, to, now, redeemed, total) {
		case "disabled":
			return httpx.E(httpx.CodeForbidden, "该兑换码所在活动已停止")
		case "not_started":
			return httpx.E(httpx.CodeForbidden, "该兑换码还没到可兑换时间（"+from.In(clock.Shanghai).Format("2006-01-02 15:04")+" 起）")
		case "ended":
			return httpx.E(httpx.CodeForbidden, "该兑换码已过期")
		}
		if redeemedBy != nil {
			if *redeemedBy == uid {
				return httpx.Conflict("你已经兑换过这个码")
			}
			return errCodeUsed
		}
		// 同一批次的兑换串行（关联判断要看到已兑换的人）
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, batchID); err != nil {
			return err
		}
		var mine bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM coupon_codes WHERE batch_id = $1 AND redeemed_by = $2)`, batchID, uid).Scan(&mine); err != nil {
			return err
		}
		if mine {
			return httpx.Conflict("这一批兑换码每人限兑一次，你已经兑换过")
		}
		var created time.Time
		var ustatus int16
		var paid bool
		// require_paid 与邀请奖励同口径：实收减已退 >= referral_min_recharge 的已到账 / 部分退款订单
		if err := tx.QueryRow(ctx, `SELECT u.created_at, u.status,
			`+realPaidExists("u.id", "$2", "$3", "$4")+` FROM users u WHERE u.id = $1`, uid, max(s.referralConfig(ctx).MinRecharge, 1), enum.RechargePaid, enum.RechargePartRefunded).
			Scan(&created, &ustatus, &paid); err != nil {
			return err
		}
		if ustatus != enum.UserActive {
			return httpx.E(httpx.CodeForbidden, "账号不可用")
		}
		if newOnly && now.Sub(created) > time.Duration(newDays)*24*time.Hour {
			deny = &denial{batchID, DenyNotNewUser, nil}
			return httpx.E(httpx.CodeForbidden, "该兑换码只限注册不满 "+strconv.Itoa(newDays)+" 天的新用户")
		}
		if requirePaid && !paid {
			deny = &denial{batchID, DenyUnpaid, nil}
			return httpx.E(httpx.CodeForbidden, "首次充值到账后才能兑换（赠送余额在首次实付后发放；需有一笔未全额退款、实付不低于 "+money.FormatYuan(money.Micros(max(s.referralConfig(ctx).MinRecharge, 1)), 2)+" 元的充值）").WithNext("recharge")
		}
		var others []int64
		rows, err := tx.Query(ctx, `SELECT redeemed_by FROM coupon_codes WHERE batch_id = $1 AND redeemed_by IS NOT NULL`, batchID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var o int64
			if err := rows.Scan(&o); err != nil {
				rows.Close()
				return err
			}
			others = append(others, o)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		hit, err := acctgroup.RelatedHit(ctx, tx, uid, others)
		if err != nil {
			return err
		}
		if hit != nil {
			deny = &denial{batchID, DenyRelated, hit}
			return errNotApplied
		}
		tag, err := tx.Exec(ctx, `UPDATE coupon_codes SET redeemed_by = $2, redeemed_at = $3 WHERE id = $1 AND redeemed_by IS NULL`, codeID, uid, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errCodeUsed
		}
		tag, err = tx.Exec(ctx, `UPDATE coupon_batches SET redeemed_count = redeemed_count + 1 WHERE id = $1 AND redeemed_count < total_count`, batchID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return httpx.E(httpx.CodeForbidden, "这一批兑换码已经兑完")
		}
		b, err := wallet.Open(ctx, tx, uid)
		if err != nil {
			return err
		}
		if err := b.Post(wallet.Posting{Ledger: enum.LedgerGift, Type: enum.WTxGift, Amount: amount, RefType: enum.RefCoupon, RefID: codeID,
			Remark: "兑换码兑换（" + clipName(name) + "，尾号 " + CodeTail(norm) + "）"}); err != nil {
			return err
		}
		if _, err := b.Commit(ctx); err != nil {
			return err
		}
		res = RedeemResult{BatchName: name, AmountMicros: amount, GiftMicros: b.W.Gift, CodeTail: CodeTail(norm)}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorUser, ActorID: uid, Action: "coupon.redeem", ObjectType: "coupon_batch",
			ObjectID: ids.Format(ids.CouponBatch, batchID), After: map[string]any{"code_tail": CodeTail(norm), "gift_micros": amount,
				"code_id": ids.Format(ids.CouponCode, codeID)}})
	})
	if err != nil {
		var he *httpx.Error
		if errors.As(err, &he) && (he.Code == httpx.CodeNotFound || he.Code == httpx.CodeConflict || he == errNotApplied) {
			s.countFail(ctx, uid)
		}
		if deny != nil {
			var ev any
			if deny.hit != nil {
				ev = deny.hit.JSON()
			}
			if _, e := s.DB.Exec(ctx, `INSERT INTO coupon_denials (id, batch_id, user_id, reason, evidence, created_at) VALUES ($1, $2, $3, $4, $5, $6)`,
				ids.New(), deny.batch, uid, deny.reason, ev, now); e != nil {
				return nil, e
			}
		}
		return nil, err
	}
	wallet.NotifyChanged(ctx, s.Redis, uid)
	return &res, nil
}

func clipName(s string) string {
	if utf8.RuneCountInString(s) <= 20 {
		return s
	}
	return string([]rune(s)[:20]) + "…"
}

// ---- 接口 ----

func (s *Service) handleRedeem(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	if strings.TrimSpace(req.Code) == "" {
		return httpx.BadRequest("请输入兑换码")
	}
	res, err := s.Redeem(r.Context(), uid, req.Code)
	if err != nil {
		return err
	}
	httpx.OK(w, res)
	return nil
}

// MyCoupon 是我兑换过的一个码。
type MyCoupon struct {
	BatchName    string    `json:"batch_name"`
	CodeTail     string    `json:"code_tail"`
	AmountMicros int64     `json:"amount_micros"`
	RedeemedAt   time.Time `json:"redeemed_at"`
}

func (s *Service) handleMyCoupons(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	rows, err := s.DB.Query(r.Context(), `SELECT b.name, c.code_tail, b.amount, c.redeemed_at FROM coupon_codes c JOIN coupon_batches b ON b.id = c.batch_id
		WHERE c.redeemed_by = $1 ORDER BY c.redeemed_at DESC LIMIT 100`, uid)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []MyCoupon{}
	for rows.Next() {
		var c MyCoupon
		if err := rows.Scan(&c.BatchName, &c.CodeTail, &c.AmountMicros, &c.RedeemedAt); err != nil {
			return err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": out})
	return nil
}

func (s *Service) handleBatches(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	cond, args := "true", []any{}
	switch r.URL.Query().Get("status") {
	case "", "all":
	case "active":
		cond = "b.status = 1"
	case "disabled":
		cond = "b.status = 2"
	default:
		return httpx.BadRequest("status 取 active、disabled 或 all")
	}
	ctx := r.Context()
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM coupon_batches b WHERE `+cond, args...).Scan(&total); err != nil {
		return err
	}
	rows, err := s.DB.Query(ctx, `SELECT `+batchCols+` FROM coupon_batches b WHERE `+cond+` ORDER BY b.created_at DESC LIMIT $1 OFFSET $2`,
		append(args, p.PageSize, p.Offset())...)
	if err != nil {
		return err
	}
	defer rows.Close()
	now := s.now()
	out := []Batch{}
	for rows.Next() {
		b, err := scanBatch(rows, now)
		if err != nil {
			return err
		}
		out = append(out, *b)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(out, total, p))
	return nil
}

func (s *Service) handleCreateBatch(w http.ResponseWriter, r *http.Request) error {
	var req CreateBatchReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	b, codes, err := s.CreateBatch(r.Context(), staffID(r), req)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"batch": b, "codes": codes})
	return nil
}

// Redemption 是批次详情里的一条兑换记录。
type Redemption struct {
	CodeTail   string    `json:"code_tail"`
	UserID     string    `json:"user_id"`
	UserName   *string   `json:"user_name"`
	RedeemedAt time.Time `json:"redeemed_at"`
}

// Denial 是批次详情里的一条被拦记录。
type Denial struct {
	UserID    string          `json:"user_id"`
	UserName  *string         `json:"user_name"`
	Reason    string          `json:"reason"`
	Evidence  json.RawMessage `json:"evidence"`
	CreatedAt time.Time       `json:"created_at"`
}

func (s *Service) handleBatchDetail(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.CouponBatch)
	if err != nil {
		return err
	}
	ctx := r.Context()
	b, err := scanBatch(s.DB.QueryRow(ctx, `SELECT `+batchCols+` FROM coupon_batches b WHERE b.id = $1`, id), s.now())
	if db.IsNoRows(err) {
		return httpx.NotFound("批次不存在")
	}
	if err != nil {
		return err
	}
	reds := []Redemption{}
	rows, err := s.DB.Query(ctx, `SELECT c.code_tail, c.redeemed_by, `+market.AdminAccountNameSQL("c.redeemed_by")+`, c.redeemed_at FROM coupon_codes c
		WHERE c.batch_id = $1 AND c.redeemed_by IS NOT NULL ORDER BY c.redeemed_at DESC LIMIT 500`, id)
	if err != nil {
		return err
	}
	for rows.Next() {
		var x Redemption
		var u int64
		if err := rows.Scan(&x.CodeTail, &u, &x.UserName, &x.RedeemedAt); err != nil {
			rows.Close()
			return err
		}
		x.UserID = ids.Format(ids.User, u)
		reds = append(reds, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	dens := []Denial{}
	rows, err = s.DB.Query(ctx, `SELECT d.user_id, `+market.AdminAccountNameSQL("d.user_id")+`, d.reason, d.evidence, d.created_at FROM coupon_denials d
		WHERE d.batch_id = $1 ORDER BY d.created_at DESC LIMIT 200`, id)
	if err != nil {
		return err
	}
	for rows.Next() {
		var x Denial
		var u int64
		var ev []byte
		if err := rows.Scan(&u, &x.UserName, &x.Reason, &ev, &x.CreatedAt); err != nil {
			rows.Close()
			return err
		}
		x.UserID = ids.Format(ids.User, u)
		if len(ev) > 0 {
			x.Evidence = ev
		}
		dens = append(dens, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"batch": b, "redemptions": reds, "denials": dens, "reason_labels": acctgroup.GiftReasonLabel})
	return nil
}

func (s *Service) handleDisableBatch(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.CouponBatch)
	if err != nil {
		return err
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	if err := s.DisableBatch(r.Context(), staffID(r), id, req.Reason); err != nil {
		return err
	}
	httpx.OK(w, map[string]bool{"ok": true})
	return nil
}

// DisableBatch 停用批次（已兑的不收回，没兑的码不能再兑）。
func (s *Service) DisableBatch(ctx context.Context, staff, id int64, reason string) error {
	reason = strings.TrimSpace(reason)
	if utf8.RuneCountInString(reason) < 2 || utf8.RuneCountInString(reason) > 200 {
		return httpx.BadRequest("请写停用理由（2～200 字）")
	}
	now := s.now()
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE coupon_batches SET status = 2, disabled_by = $2, disabled_at = $3, disable_reason = $4 WHERE id = $1 AND status = 1`,
			id, staff, now, reason)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM coupon_batches WHERE id = $1)`, id).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return httpx.NotFound("批次不存在")
			}
			return httpx.Conflict("批次已经停用")
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorStaff, ActorID: staff, Action: "coupon.batch_disable", ObjectType: "coupon_batch",
			ObjectID: ids.Format(ids.CouponBatch, id), After: map[string]any{"reason": reason}})
	})
}
