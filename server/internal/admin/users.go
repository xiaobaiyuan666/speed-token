package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/account"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/listingsync"
	"speedtoken/server/internal/kyc"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
)

// ---- 金额脱敏（金额类字段对运营脱敏到量级） ----

// magnitude 把微元金额归到量级（英文码）：negative、zero、lt_100、lt_1k、lt_10k、lt_100k、gte_100k（单位：元）。
func magnitude(m int64) string {
	const yuan = 1_000_000
	switch {
	case m < 0:
		return "negative"
	case m == 0:
		return "zero"
	case m < 100*yuan:
		return "lt_100"
	case m < 1_000*yuan:
		return "lt_1k"
	case m < 10_000*yuan:
		return "lt_10k"
	case m < 100_000*yuan:
		return "lt_100k"
	}
	return "gte_100k"
}

// amounts 是一组金额。masked 为真时 values 为 null、magnitudes 给量级；否则 values 给整数微元、magnitudes 为 null。
type amounts struct {
	Masked     bool              `json:"masked"`
	Values     map[string]int64  `json:"values"`
	Magnitudes map[string]string `json:"magnitudes"`
}

func newAmounts(masked bool, kv map[string]int64) amounts {
	if !masked {
		return amounts{Values: kv}
	}
	m := make(map[string]string, len(kv))
	for k, v := range kv {
		m[k] = magnitude(v)
	}
	return amounts{Masked: true, Magnitudes: m}
}

// amountsMasked：运营看量级；财务、超管看原值。
func amountsMasked(s *auth.Session) bool { return s == nil || s.Role == enum.RoleOperator }

func maskEmail(e *string) *string {
	if e == nil || *e == "" {
		return nil
	}
	local, domain, ok := strings.Cut(*e, "@")
	if !ok || local == "" {
		s := "***"
		return &s
	}
	r := []rune(local)
	s := string(r[0]) + "***@" + domain
	return &s
}

func maskName(n string) string {
	r := []rune(strings.TrimSpace(n))
	if len(r) == 0 {
		return ""
	}
	if len(r) <= 2 {
		return string(r[0]) + "*"
	}
	return string(r[0]) + strings.Repeat("*", min(len(r)-2, 6)) + string(r[len(r)-1])
}

// ---- 列表与详情 ----

type userDTO struct {
	ID          string            `json:"id"`
	PhoneMasked string            `json:"phone_masked"`
	Status      enum.UserStatus   `json:"status"`
	KYCType     enum.KYCType      `json:"kyc_type"`
	SellStatus  enum.SellerStatus `json:"sell_status"`
	CanSell     bool              `json:"can_sell"`
	ListedCount int64             `json:"listed_count"`
	// EnterpriseName 是已通过企业实名的企业名称；个人或未实名为 null
	EnterpriseName *string `json:"enterprise_name"`
	// 金额键：cash_micros（充值余额 = 可退 + 转入）、gift_micros、income_pending_micros（待结算）、income_payable_micros（可用）
	Amounts   amounts   `json:"amounts"`
	CreatedAt time.Time `json:"created_at"`
}

type kycSummary struct {
	ID             string         `json:"id"`
	Kind           enum.KYCType   `json:"kind"`
	Status         enum.KYCStatus `json:"status"`
	RealNameMasked string         `json:"real_name_masked"`
	SubmittedAt    time.Time      `json:"submitted_at"`
	DecidedAt      *time.Time     `json:"decided_at"`
}

type sellerProfileDTO struct {
	Status         enum.SellerStatus `json:"status"`
	IsSelfOperated bool              `json:"is_self_operated"`
	HoldDays       int16             `json:"hold_days"`
	ListingLimit   int32             `json:"listing_limit"`
	AutoApprove    *bool             `json:"auto_approve"` // null 跟随全局；false 禁止免审
	UpdatedAt      time.Time         `json:"updated_at"`
}

type userDetailDTO struct {
	userDTO
	EmailMasked      *string           `json:"email_masked"`
	SellFrozenReason *string           `json:"sell_frozen_reason"`
	EngineSyncedAt   *time.Time        `json:"engine_synced_at"`
	UpdatedAt        time.Time         `json:"updated_at"`
	KYC              *kycSummary       `json:"kyc"` // 最近一次实名提交
	SellerProfile    *sellerProfileDTO `json:"seller_profile"`
	// 明细金额：cash_refundable_micros、cash_transferred_micros、gift_micros、frozen_micros、total_credited_micros、total_consumed_micros、
	// income_pending_micros、income_payable_micros、income_requested_micros、income_settled_micros、income_transferred_micros、
	// debt_micros、deposit_micros、deposit_required_micros
	AmountDetail         amounts              `json:"amount_detail"`
	ListingCounts        map[string]int64     `json:"listing_counts"` // 按挂牌状态英文码
	APIKeyCounts         map[string]int64     `json:"api_key_counts"` // active、total（不含已删除）
	PendingProfileChange *sellerProfileChange `json:"pending_seller_profile_change"`
}

const userListSelect = `
	SELECT u.id, u.phone, u.status, u.kyc_type, u.can_sell, u.created_at, COALESCE(sp.status, 0),
	       (SELECT count(*) FROM listings l WHERE l.seller_id = u.id AND l.status = 4),
	       COALESCE(w.cash_refundable, 0) + COALESCE(w.cash_transferred, 0), COALESCE(w.gift, 0),
	       COALESCE(sb.pending, 0), COALESCE(sb.payable, 0),
	       (SELECT iv.real_name FROM identity_verifications iv WHERE iv.user_id = u.id AND iv.kind = 2 AND iv.status = 3 -- 企业实名、已通过
	         ORDER BY iv.decided_at DESC NULLS LAST LIMIT 1)
	FROM users u
	LEFT JOIN seller_profiles sp ON sp.user_id = u.id
	LEFT JOIN wallets w ON w.user_id = u.id
	LEFT JOIN seller_balances sb ON sb.seller_id = u.id`

func scanUser(row pgx.Row, masked bool) (userDTO, error) {
	var u userDTO
	var id int64
	var phone string
	var status, kycType, sellStatus int16
	var cash, gift, pending, payable int64
	err := row.Scan(&id, &phone, &status, &kycType, &u.CanSell, &u.CreatedAt, &sellStatus, &u.ListedCount, &cash, &gift, &pending, &payable, &u.EnterpriseName)
	utc(&u.CreatedAt)
	u.ID = ids.Format(ids.User, id)
	u.PhoneMasked = auth.MaskPhone(phone)
	u.Status, u.KYCType, u.SellStatus = enum.UserStatus(status), enum.KYCType(kycType), enum.SellerStatus(sellStatus)
	u.Amounts = newAmounts(masked, map[string]int64{"cash_micros": cash, "gift_micros": gift,
		"income_pending_micros": pending, "income_payable_micros": payable})
	return u, err
}

// GET /api/admin/users?keyword=&status=&kyc_type=&sell_status=&page=&page_size=
// keyword：usr_ 开头按 ID；全数字按手机号（11 位精确、4 位按尾号）；其他按企业名称（包含）或个人实名姓名（完全一致）。
func (h *handler) listUsers(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	var a sqlArgs
	if kw := strings.TrimSpace(r.URL.Query().Get("keyword")); kw != "" {
		switch {
		case strings.HasPrefix(kw, string(ids.User)+"_"):
			id, err := ids.Parse(ids.User, kw)
			if err != nil {
				return httpx.BadRequest("用户 ID 格式不对")
			}
			a.add(`u.id = ?`, id)
		case isDigits(kw) && len(kw) == 11:
			a.add(`u.phone = ?`, kw)
		case isDigits(kw) && len(kw) == 4:
			a.add(`right(u.phone, 4) = ?`, kw)
		case isDigits(kw):
			return httpx.BadRequest("keyword 支持用户 ID（usr_…）、11 位手机号、手机尾号 4 位、企业名称或实名姓名")
		case len([]rune(kw)) < 2:
			return httpx.BadRequest("企业名称或姓名至少 2 个字")
		default:
			// 企业名称（已通过的企业实名）包含匹配；个人实名姓名只做完全匹配（不做模糊，避免按姓氏枚举个人）
			a.add(`EXISTS (SELECT 1 FROM identity_verifications iv WHERE iv.user_id = u.id AND iv.status = ? AND
				((iv.kind = ? AND iv.real_name ILIKE '%' || ? || '%') OR (iv.kind = ? AND iv.real_name = ?)))`,
				enum.KYCApproved, enum.IdentityEnterprise, escapeLike(kw), enum.IdentityIndividual, kw)
		}
	}
	for _, f := range []struct {
		name, col string
		parse     func(string) (int16, error)
	}{
		{"status", "u.status", enum.ParseUserStatus},
		{"kyc_type", "u.kyc_type", enum.ParseKYCType},
		{"sell_status", "COALESCE(sp.status, 0)", enum.ParseSellerStatus},
	} {
		v, ok, err := parseEnumQuery(r, f.name, f.parse)
		if err != nil {
			return err
		}
		if ok {
			a.add(f.col+` = ?`, v)
		}
	}
	ctx := r.Context()
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM users u LEFT JOIN seller_profiles sp ON sp.user_id = u.id`+a.where(), a.args...).Scan(&total); err != nil {
		return err
	}
	lim, off := a.next(p.PageSize), a.next(p.Offset())
	rows, err := h.d.DB.Query(ctx, userListSelect+a.where()+` ORDER BY u.id DESC LIMIT `+lim+` OFFSET `+off, a.args...)
	if err != nil {
		return err
	}
	masked := amountsMasked(staffOf(r))
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (userDTO, error) { return scanUser(row, masked) })
	if err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(list, total, p))
	return nil
}

// escapeLike 转义 LIKE 的通配符。
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func isDigits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

func (h *handler) loadUserDetail(ctx context.Context, q db.Querier, id int64, masked bool) (*userDetailDTO, error) {
	u, err := scanUser(q.QueryRow(ctx, userListSelect+` WHERE u.id = $1`, id), masked)
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("用户不存在")
	}
	if err != nil {
		return nil, err
	}
	d := &userDetailDTO{userDTO: u, ListingCounts: map[string]int64{}, APIKeyCounts: map[string]int64{"active": 0, "total": 0}}
	var email *string
	if err := q.QueryRow(ctx, `SELECT email, sell_frozen_reason, engine_synced_at, updated_at FROM users WHERE id = $1`, id).
		Scan(&email, &d.SellFrozenReason, &d.EngineSyncedAt, &d.UpdatedAt); err != nil {
		return nil, err
	}
	d.EmailMasked = maskEmail(email)
	utc(&d.UpdatedAt)
	utcp(&d.EngineSyncedAt)

	var k kycSummary
	var kid int64
	var kkind, kstatus int16
	var realName string
	err = q.QueryRow(ctx, `SELECT id, kind, status, real_name, submitted_at, decided_at FROM identity_verifications
		WHERE user_id = $1 ORDER BY submitted_at DESC, id DESC LIMIT 1`, id).Scan(&kid, &kkind, &kstatus, &realName, &k.SubmittedAt, &k.DecidedAt)
	switch {
	case err == nil:
		utc(&k.SubmittedAt)
		utcp(&k.DecidedAt)
		k.ID, k.Kind, k.Status, k.RealNameMasked = ids.Format(ids.IdentityVerify, kid), enum.KYCType(kkind), enum.KYCStatus(kstatus), maskName(realName)
		d.KYC = &k
	case !db.IsNoRows(err):
		return nil, err
	}

	var sp sellerProfileDTO
	var spStatus int16
	var depositReq int64
	err = q.QueryRow(ctx, `SELECT status, is_self_operated, hold_days, listing_limit, auto_approve, deposit_required, updated_at
		FROM seller_profiles WHERE user_id = $1`, id).Scan(&spStatus, &sp.IsSelfOperated, &sp.HoldDays, &sp.ListingLimit, &sp.AutoApprove, &depositReq, &sp.UpdatedAt)
	switch {
	case err == nil:
		sp.Status = enum.SellerStatus(spStatus)
		utc(&sp.UpdatedAt)
		d.SellerProfile = &sp
	case !db.IsNoRows(err):
		return nil, err
	}

	var cr, ct, gift, frozen, credited, consumed, pend, pay, req, settled, transferred, debt, deposit int64
	if err := q.QueryRow(ctx, `SELECT COALESCE(w.cash_refundable, 0), COALESCE(w.cash_transferred, 0), COALESCE(w.gift, 0), COALESCE(w.frozen, 0),
			COALESCE(w.total_credited, 0), COALESCE(w.total_consumed, 0),
			COALESCE(sb.pending, 0), COALESCE(sb.payable, 0), COALESCE(sb.requested, 0), COALESCE(sb.settled, 0),
			COALESCE(sb.transferred, 0), COALESCE(sb.debt, 0), COALESCE(sb.deposit, 0)
		FROM users u LEFT JOIN wallets w ON w.user_id = u.id LEFT JOIN seller_balances sb ON sb.seller_id = u.id WHERE u.id = $1`, id).
		Scan(&cr, &ct, &gift, &frozen, &credited, &consumed, &pend, &pay, &req, &settled, &transferred, &debt, &deposit); err != nil {
		return nil, err
	}
	d.AmountDetail = newAmounts(masked, map[string]int64{
		"cash_refundable_micros": cr, "cash_transferred_micros": ct, "gift_micros": gift, "frozen_micros": frozen,
		"total_credited_micros": credited, "total_consumed_micros": consumed,
		"income_pending_micros": pend, "income_payable_micros": pay, "income_requested_micros": req, "income_settled_micros": settled,
		"income_transferred_micros": transferred, "debt_micros": debt, "deposit_micros": deposit, "deposit_required_micros": depositReq,
	})

	rows, err := q.Query(ctx, `SELECT status, count(*) FROM listings WHERE seller_id = $1 GROUP BY status`, id)
	if err != nil {
		return nil, err
	}
	_, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (struct{}, error) {
		var s int16
		var n int64
		if err := row.Scan(&s, &n); err != nil {
			return struct{}{}, err
		}
		if c := enum.ListingStatus(s); c.Valid() {
			d.ListingCounts[c.Code()] = n
		}
		return struct{}{}, nil
	})
	if err != nil {
		return nil, err
	}
	var active, total int64
	if err := q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = $2), count(*) FILTER (WHERE status <> 3) FROM api_keys WHERE user_id = $1`,
		id, enum.KeyEnabled).Scan(&active, &total); err != nil {
		return nil, err
	}
	d.APIKeyCounts["active"], d.APIKeyCounts["total"] = active, total

	pc, err := loadProfileChange(ctx, q, `user_id = $1 AND status = 1`, id)
	if err != nil {
		return nil, err
	}
	d.PendingProfileChange = pc
	return d, nil
}

// GET /api/admin/users/{id}
func (h *handler) getUser(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.User)
	if err != nil {
		return err
	}
	d, err := h.loadUserDetail(r.Context(), h.d.DB, id, amountsMasked(staffOf(r)))
	if err != nil {
		return err
	}
	httpx.OK(w, d)
	return nil
}

// ---- 禁用、冻结 ----

type userActionResp struct {
	User    *userDetailDTO `json:"user"`
	Effects struct {
		SessionsRevoked bool `json:"sessions_revoked"`
		// ListingsPaused 是本次暂停的在售挂牌数；asset 尚未提供暂停能力时为 null，ListingPausePending 为 true（README「跨模块需求」）
		ListingsPaused      *int `json:"listings_paused"`
		ListingPausePending bool `json:"listing_pause_pending"`
		// ListingsResumed 是启用账号时恢复的挂牌数；不适用时为 null
		ListingsResumed *int `json:"listings_resumed"`
	} `json:"effects"`
}

func readReason(w http.ResponseWriter, r *http.Request) (string, error) {
	var req struct {
		Reason string `json:"reason"`
	}
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return "", err
	}
	return cleanReason(req.Reason, "原因")
}

// pauseListings 调 asset 的暂停能力；没有接上时返回 nil（未执行）。
func (h *handler) pauseListings(ctx context.Context, tx pgx.Tx, userID int64, reason string) (*int, error) {
	if h.hooks.PauseSellerListings == nil {
		return nil, nil
	}
	n, err := h.hooks.PauseSellerListings(ctx, tx, userID, reason)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

// refreshSellerMarket 在暂停卖家挂牌的事务提交后即时重算涉及模型的行情；失败只记日志，下一轮聚合会补上。
func (h *handler) refreshSellerMarket(ctx context.Context, sellerID int64) {
	rows, err := h.d.DB.Query(ctx, `SELECT DISTINCT model_code FROM listings WHERE seller_id = $1`, sellerID)
	if err != nil {
		if h.d.Log != nil {
			h.d.Log.Warn("admin: 读取卖家挂牌模型失败，行情等下一轮聚合", "err", err)
		}
		return
	}
	codes, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return
	}
	listingsync.RefreshMarket(ctx, h.d, codes...)
}

// userTransition 是一次账号状态变更的通用流程：锁用户行 → apply（状态校验与写入，审计与站内信由 account / kyc 的函数写）→
// 提交后按需注销该用户的全部会话。
func (h *handler) userTransition(w http.ResponseWriter, r *http.Request,
	apply func(ctx context.Context, tx pgx.Tx, id int64, reason string, resp *userActionResp) error, revokeSessions bool) error {
	id, err := httpx.PathID(r, "id", ids.User)
	if err != nil {
		return err
	}
	reason, err := readReason(w, r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var resp userActionResp
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		resp = userActionResp{}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT true FROM users WHERE id = $1 FOR UPDATE`, id).Scan(&exists); db.IsNoRows(err) {
			return httpx.NotFound("用户不存在")
		} else if err != nil {
			return err
		}
		if err := apply(ctx, tx, id, reason, &resp); err != nil {
			return err
		}
		resp.User, err = h.loadUserDetail(ctx, tx, id, amountsMasked(staffOf(r)))
		return err
	})
	if err != nil {
		return err
	}
	if n := resp.Effects.ListingsPaused; n != nil && *n > 0 {
		h.refreshSellerMarket(ctx, id)
	}
	if revokeSessions {
		if err := account.DestroySessions(ctx, h.d, id); err != nil {
			// 账号已禁用（Key 与控制台写操作按 users.status 拦截），会话注销失败只告警，响应里如实标出
			if h.d.Log != nil {
				h.d.Log.Error("admin: destroy user sessions failed", "user", ids.Format(ids.User, id), "err", err)
			}
		} else {
			resp.Effects.SessionsRevoked = true
		}
	}
	httpx.OK(w, resp)
	return nil
}

func userStatus(ctx context.Context, tx pgx.Tx, id int64) (int16, error) {
	var s int16
	err := tx.QueryRow(ctx, `SELECT status FROM users WHERE id = $1`, id).Scan(&s)
	return s, err
}

// POST /api/admin/users/{id}/disable {reason}：整号冻结。正常 → 禁用（account.SetStatus：改状态、审计 user.disable、站内信）；
// 其全部 Key 被网关拦截（Key 预检检查 users.status）；全部在售挂牌暂停（asset，pause_reason = account_disabled）；提交后注销用户全部会话。
func (h *handler) disableUser(w http.ResponseWriter, r *http.Request) error {
	return h.userTransition(w, r, func(ctx context.Context, tx pgx.Tx, id int64, reason string, resp *userActionResp) error {
		st, err := userStatus(ctx, tx, id)
		if err != nil {
			return err
		}
		switch st {
		case enum.UserDisabled:
			return httpx.Conflict("账号已是禁用状态")
		case enum.UserClosed:
			return httpx.Conflict("账号已注销，不能禁用")
		}
		if _, err := account.SetStatus(ctx, tx, id, enum.UserDisabled, reason, h.now().UTC()); err != nil {
			return err
		}
		n, err := h.pauseListings(ctx, tx, id, enum.PauseAccountDisabled)
		if err != nil {
			return err
		}
		resp.Effects.ListingsPaused, resp.Effects.ListingPausePending = n, n == nil
		return nil
	}, true)
}

// POST /api/admin/users/{id}/enable {reason}：禁用 → 正常。挂牌不自动恢复：account_disabled 暂停的挂牌
// 在账号正常且 can_sell 为真后由卖家「恢复」或运营「解除暂停」（asset.sellerResume / unpause）。
func (h *handler) enableUser(w http.ResponseWriter, r *http.Request) error {
	return h.userTransition(w, r, func(ctx context.Context, tx pgx.Tx, id int64, reason string, resp *userActionResp) error {
		st, err := userStatus(ctx, tx, id)
		if err != nil {
			return err
		}
		switch st {
		case enum.UserActive:
			return httpx.Conflict("账号未被禁用")
		case enum.UserClosed:
			return httpx.Conflict("账号已注销，不能启用")
		}
		if _, err = account.SetStatus(ctx, tx, id, enum.UserActive, reason, h.now().UTC()); err != nil {
			return err
		}
		// 启用账号后恢复因禁用而暂停的挂牌（只恢复 pause_reason = account_disabled 的；卖家自己暂停的、
		// 其他系统原因暂停的不动）。实名失效等导致 can_sell 仍为假时不恢复——SellerMayList 与系统自动恢复同一道关。
		ok, err := asset.SellerMayList(ctx, tx, id)
		if err != nil {
			return err
		}
		if ok {
			n, err := asset.ResumeSellerListings(ctx, tx, id, enum.PauseAccountDisabled)
			if err != nil {
				return err
			}
			resp.Effects.ListingsResumed = &n
		}
		return nil
	}, false)
}

func lockSellerStatus(ctx context.Context, tx pgx.Tx, id int64) (int16, bool, error) {
	var s int16
	err := tx.QueryRow(ctx, `SELECT status FROM seller_profiles WHERE user_id = $1 FOR UPDATE`, id).Scan(&s)
	if db.IsNoRows(err) {
		return 0, false, nil
	}
	return s, err == nil, err
}

// POST /api/admin/users/{id}/sell-freeze {reason}：只冻结卖出能力（4.1 APPROVED → FROZEN，kyc.SetSellFrozen：写 sell_frozen_reason、
// can_sell 置 false、审计 seller.freeze、站内信）。全部在售挂牌暂停（asset，seller_frozen）；买入不受影响。
func (h *handler) sellFreeze(w http.ResponseWriter, r *http.Request) error {
	return h.userTransition(w, r, func(ctx context.Context, tx pgx.Tx, id int64, reason string, resp *userActionResp) error {
		st, ok, err := lockSellerStatus(ctx, tx, id)
		if err != nil {
			return err
		}
		switch {
		case ok && st == enum.SellerFrozen:
			return httpx.Conflict("卖出能力已是冻结状态")
		case !ok || st != enum.SellerApproved:
			return httpx.Conflict("只有卖出能力已开通的用户可以冻结")
		}
		if err := kyc.SetSellFrozen(ctx, tx, id, true, reason, h.now().UTC()); err != nil {
			return err
		}
		n, err := h.pauseListings(ctx, tx, id, enum.PauseSellerFrozen)
		if err != nil {
			return err
		}
		resp.Effects.ListingsPaused, resp.Effects.ListingPausePending = n, n == nil
		return nil
	}, false)
}

// POST /api/admin/users/{id}/sell-unfreeze {reason}：FROZEN → APPROVED（kyc.SetSellFrozen 重算 can_sell）。挂牌不自动恢复：
// seller_frozen 暂停的挂牌在 can_sell 恢复后由卖家「恢复」或运营「解除暂停」（asset.sellerResume / unpause）。
func (h *handler) sellUnfreeze(w http.ResponseWriter, r *http.Request) error {
	return h.userTransition(w, r, func(ctx context.Context, tx pgx.Tx, id int64, reason string, resp *userActionResp) error {
		st, ok, err := lockSellerStatus(ctx, tx, id)
		if err != nil {
			return err
		}
		if !ok || st != enum.SellerFrozen {
			return httpx.Conflict("卖出能力未被冻结")
		}
		return kyc.SetSellFrozen(ctx, tx, id, false, reason, h.now().UTC())
	}, false)
}

// ---- 卖家档案（运营发起、超管复核，超管发起或单管理员模式下发起即生效） ----

type sellerProfileChange struct {
	ID              string              `json:"id"`
	UserID          string              `json:"user_id"`
	Before          json.RawMessage     `json:"before"`
	Changes         json.RawMessage     `json:"changes"`
	Reason          string              `json:"reason"`
	Status          enum.ApprovalStatus `json:"status"`
	RequestedBy     *string             `json:"requested_by"`
	RequestedByName *string             `json:"requested_by_name"` // 后台账号显示名（display_name，未设为 username）
	RequestedAt     time.Time           `json:"requested_at"`
	ReviewedBy      *string             `json:"reviewed_by"`
	ReviewedByName  *string             `json:"reviewed_by_name"`
	ReviewedAt      *time.Time          `json:"reviewed_at"`
	ReviewOpinion   *string             `json:"review_opinion"`

	reqBy  int64
	rawID  int64
	userID int64
}

var profileChangeCols = `id, user_id, before, changes, reason, status, requested_by, requested_at, reviewed_by, reviewed_at, review_opinion, ` +
	staffNameSQL("requested_by") + `, ` + staffNameSQL("reviewed_by")

// staffNameSQL 是后台账号显示名子查询（display_name，未设时 username；不存在为 NULL）。
func staffNameSQL(col string) string {
	return `(SELECT COALESCE(NULLIF(st.display_name, ''), st.username) FROM staff st WHERE st.id = ` + col + `)`
}

func scanProfileChange(row pgx.Row) (*sellerProfileChange, error) {
	var c sellerProfileChange
	var status int16
	var revBy *int64
	var before, changes []byte
	if err := row.Scan(&c.rawID, &c.userID, &before, &changes, &c.Reason, &status, &c.reqBy, &c.RequestedAt, &revBy, &c.ReviewedAt, &c.ReviewOpinion, &c.RequestedByName, &c.ReviewedByName); err != nil {
		return nil, err
	}
	utc(&c.RequestedAt)
	utcp(&c.ReviewedAt)
	c.ID, c.UserID = ids.Format(kindSellerProfileChange, c.rawID), ids.Format(ids.User, c.userID)
	c.Before, c.Changes = rawOrNull(before), rawOrNull(changes)
	c.Status = enum.ApprovalStatus(status)
	c.RequestedBy = staffRef(c.reqBy)
	if revBy != nil {
		c.ReviewedBy = staffRef(*revBy)
	}
	return &c, nil
}

func loadProfileChange(ctx context.Context, q db.Querier, where string, arg any) (*sellerProfileChange, error) {
	c, err := scanProfileChange(q.QueryRow(ctx, `SELECT `+profileChangeCols+` FROM seller_profile_change_requests WHERE `+where, arg))
	if db.IsNoRows(err) {
		return nil, nil
	}
	return c, err
}

// profileFields 是可改的三项。AutoApproveSet 区分「没传」和「传了 null」。
type profileFields struct {
	HoldDays       *int64 `json:"hold_days,omitempty"`
	ListingLimit   *int64 `json:"listing_limit,omitempty"`
	AutoApproveSet bool   `json:"-"`
	AutoApprove    *bool  `json:"-"`
}

func (p profileFields) MarshalJSON() ([]byte, error) {
	m := map[string]any{}
	if p.HoldDays != nil {
		m["hold_days"] = *p.HoldDays
	}
	if p.ListingLimit != nil {
		m["listing_limit"] = *p.ListingLimit
	}
	if p.AutoApproveSet {
		m["auto_approve"] = p.AutoApprove
	}
	return json.Marshal(m)
}

func parseProfileFields(b []byte) (profileFields, error) {
	var raw struct {
		HoldDays     *int64          `json:"hold_days"`
		ListingLimit *int64          `json:"listing_limit"`
		AutoApprove  json.RawMessage `json:"auto_approve"`
	}
	var p profileFields
	if err := json.Unmarshal(b, &raw); err != nil {
		return p, err
	}
	p.HoldDays, p.ListingLimit = raw.HoldDays, raw.ListingLimit
	if raw.AutoApprove != nil {
		p.AutoApproveSet = true
		if string(raw.AutoApprove) != "null" {
			var v bool
			if err := json.Unmarshal(raw.AutoApprove, &v); err != nil {
				return p, err
			}
			p.AutoApprove = &v
		}
	}
	return p, nil
}

type profileCurrent struct {
	HoldDays     int64 `json:"hold_days"`
	ListingLimit int64 `json:"listing_limit"`
	AutoApprove  *bool `json:"auto_approve"`
}

func holdDaysMax(ctx context.Context, q db.Querier) (int64, error) {
	var v int64
	var b []byte
	if err := q.QueryRow(ctx, `SELECT value FROM system_settings WHERE key = $1`, settings.HoldDaysMax).Scan(&b); err != nil {
		return 0, err
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return 0, err
	}
	return v, nil
}

// validateProfile 校验修改项：hold_days ∈ [8, hold_days_max]，listing_limit ∈ [0, 10000]，auto_approve 只能 null 或 false。
func validateProfile(ctx context.Context, q db.Querier, p profileFields) error {
	if p.HoldDays != nil {
		hmax, err := holdDaysMax(ctx, q)
		if err != nil {
			return err
		}
		if *p.HoldDays < 8 || *p.HoldDays > hmax {
			return httpx.BadRequest("观察期天数取值范围 [8, " + itoa(int(hmax)) + "]")
		}
	}
	if p.ListingLimit != nil && (*p.ListingLimit < 0 || *p.ListingLimit > 10000) {
		return httpx.BadRequest("在售挂牌数上限取值范围 [0, 10000]")
	}
	if p.AutoApproveSet && p.AutoApprove != nil && *p.AutoApprove {
		return httpx.BadRequest("是否免审只有「跟随全局」（null）和「禁止」（false）两档")
	}
	return nil
}

func loadProfileCurrent(ctx context.Context, q db.Querier, userID int64, lock bool) (*profileCurrent, int16, error) {
	sql := `SELECT hold_days, listing_limit, auto_approve, status FROM seller_profiles WHERE user_id = $1`
	if lock {
		sql += ` FOR UPDATE`
	}
	var c profileCurrent
	var status int16
	err := q.QueryRow(ctx, sql, userID).Scan(&c.HoldDays, &c.ListingLimit, &c.AutoApprove, &status)
	if db.IsNoRows(err) {
		return nil, 0, nil
	}
	return &c, status, err
}

func boolPtrEq(a, b *bool) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// PATCH /api/admin/users/{id}/seller-profile {hold_days?, listing_limit?, auto_approve?, reason}
// 超管发起、或单管理员模式下，发起即生效（修改单直接记为已通过，复核人即发起人，审计写修改前后与 approval.one_step），返回 200；
// 多名员工时运营发起的仍只生成待复核单（同一用户同时只有一张），超管复核通过后才改 seller_profiles，返回 202。
func (h *handler) patchSellerProfile(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.User)
	if err != nil {
		return err
	}
	var req struct {
		HoldDays     *int64          `json:"hold_days"`
		ListingLimit *int64          `json:"listing_limit"`
		AutoApprove  json.RawMessage `json:"auto_approve"`
		Reason       string          `json:"reason"`
	}
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	reason, err := cleanReason(req.Reason, "原因")
	if err != nil {
		return err
	}
	p := profileFields{HoldDays: req.HoldDays, ListingLimit: req.ListingLimit}
	if req.AutoApprove != nil {
		p.AutoApproveSet = true
		if string(req.AutoApprove) != "null" {
			var v bool
			if err := json.Unmarshal(req.AutoApprove, &v); err != nil {
				return httpx.BadRequest("auto_approve 只能是 null 或 false")
			}
			p.AutoApprove = &v
		}
	}
	if p.HoldDays == nil && p.ListingLimit == nil && !p.AutoApproveSet {
		return httpx.BadRequest("没有要修改的字段")
	}
	ctx := r.Context()
	me := staffOf(r)
	var out *sellerProfileChange
	var applied bool
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		applied = false
		if err := validateProfile(ctx, tx, p); err != nil {
			return err
		}
		cur, _, err := loadProfileCurrent(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if cur == nil {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, id).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return httpx.NotFound("用户不存在")
			}
			return httpx.Conflict("该用户还没有卖家档案")
		}
		// 去掉与当前值相同的项
		if p.HoldDays != nil && *p.HoldDays == cur.HoldDays {
			p.HoldDays = nil
		}
		if p.ListingLimit != nil && *p.ListingLimit == cur.ListingLimit {
			p.ListingLimit = nil
		}
		if p.AutoApproveSet && boolPtrEq(p.AutoApprove, cur.AutoApprove) {
			p.AutoApproveSet, p.AutoApprove = false, nil
		}
		if p.HoldDays == nil && p.ListingLimit == nil && !p.AutoApproveSet {
			return httpx.BadRequest("没有变化：新值与当前值相同")
		}
		cid := ids.New()
		_, err = tx.Exec(ctx, `INSERT INTO seller_profile_change_requests (id, user_id, before, changes, reason, status, requested_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, cid, id, jsonOf(cur), jsonOf(p), reason, enum.ApprovalPending, me.SubjectID)
		if db.IsUniqueViolation(err, "seller_profile_change_requests_pending_uq") {
			return httpx.Conflict("该用户已有待复核的卖家档案修改，复核完成前不能再次发起")
		}
		if err != nil {
			return err
		}
		changeID := ids.Format(kindSellerProfileChange, cid)
		uext := ids.Format(ids.User, id)
		if err := audit.Write(ctx, tx, audit.Entry{Action: "seller_profile.change_request", ObjectType: "user", ObjectID: uext,
			Before: cur, After: map[string]any{"changes": p, "reason": reason, "change_id": changeID}}); err != nil {
			return err
		}
		if me.Role == enum.RoleSuper || approval.OneStep(ctx, tx) {
			after, err := applyProfileChange(ctx, tx, id, cur, p)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE seller_profile_change_requests SET status = $2, reviewed_by = $3, reviewed_at = now() WHERE id = $1`,
				cid, enum.ApprovalApproved, me.SubjectID); err != nil {
				return err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Action: "seller_profile.change_approve", ObjectType: "user", ObjectID: uext,
				Before: cur, After: map[string]any{"change_id": changeID, "profile": after, "one_step": true}}); err != nil {
				return err
			}
			if err := approval.RecordOneStep(ctx, tx, "seller_profile_change.review", "user", uext); err != nil {
				return err
			}
			applied = true
		}
		out, err = loadProfileChange(ctx, tx, `id = $1`, cid)
		return err
	})
	if err != nil {
		return err
	}
	if applied {
		httpx.OK(w, out)
		return nil
	}
	httpx.WriteJSON(w, http.StatusAccepted, out)
	return nil
}

// applyProfileChange 把修改项写进 seller_profiles（与调用方同一事务；调用方已锁卖家档案并校验过），返回修改后的值。
// 超管复核通过与 单管理员模式下一步生效共用。
func applyProfileChange(ctx context.Context, tx pgx.Tx, id int64, cur *profileCurrent, p profileFields) (*profileCurrent, error) {
	next := *cur
	if p.HoldDays != nil {
		next.HoldDays = *p.HoldDays
	}
	if p.ListingLimit != nil {
		next.ListingLimit = *p.ListingLimit
	}
	if p.AutoApproveSet {
		next.AutoApprove = p.AutoApprove
	}
	if err := kyc.SetSellerProfile(ctx, tx, id, kyc.SellerProfileFields{HoldDays: next.HoldDays, ListingLimit: next.ListingLimit,
		AutoApprove: next.AutoApprove}); err != nil {
		return nil, err
	}
	return &next, nil
}

// POST /api/admin/users/{id}/seller-profile/review {approve, opinion}：超管复核该用户待复核的卖家档案修改；复核人不能是发起人。
func (h *handler) reviewSellerProfile(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.User)
	if err != nil {
		return err
	}
	var req reviewReq
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	approve, opinion, err := req.validate()
	if err != nil {
		return err
	}
	ctx := r.Context()
	me := staffOf(r)
	var out *sellerProfileChange
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		// 加锁顺序与发起一致：先 seller_profiles，再待复核单
		cur, _, err := loadProfileCurrent(ctx, tx, id, true)
		if err != nil {
			return err
		}
		c, err := loadProfileChange(ctx, tx, `user_id = $1 AND status = 1 FOR UPDATE`, id)
		if err != nil {
			return err
		}
		if c == nil {
			return httpx.NotFound("该用户没有待复核的卖家档案修改")
		}
		if c.reqBy == me.SubjectID {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "复核人不能是发起人"), "seller_profile_change.review", "user", ids.Format(ids.User, id)); err != nil {
				return err
			}
		}
		status := enum.ApprovalRejected
		var after *profileCurrent
		if approve {
			p, err := parseProfileFields(c.Changes)
			if err != nil {
				return err
			}
			var before profileCurrent
			if err := json.Unmarshal(c.Before, &before); err != nil {
				return err
			}
			if cur == nil {
				return httpx.Conflict("卖家档案已不存在")
			}
			if (p.HoldDays != nil && cur.HoldDays != before.HoldDays) || (p.ListingLimit != nil && cur.ListingLimit != before.ListingLimit) ||
				(p.AutoApproveSet && !boolPtrEq(cur.AutoApprove, before.AutoApprove)) {
				return httpx.Conflict("发起后卖家档案已被修改，请驳回后重新发起")
			}
			if err := validateProfile(ctx, tx, p); err != nil {
				return err
			}
			if after, err = applyProfileChange(ctx, tx, id, cur, p); err != nil {
				return err
			}
			status = enum.ApprovalApproved
		}
		if _, err := tx.Exec(ctx, `UPDATE seller_profile_change_requests SET status = $2, reviewed_by = $3, reviewed_at = now(),
			review_opinion = NULLIF($4, '') WHERE id = $1`, c.rawID, status, me.SubjectID, opinion); err != nil {
			return err
		}
		action := "seller_profile.change_reject"
		aft := map[string]any{"change_id": c.ID, "opinion": opinion, "requested_by": c.RequestedBy}
		if approve {
			action = "seller_profile.change_approve"
			aft["profile"] = after
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "user", ObjectID: ids.Format(ids.User, id),
			Before: c.Before, After: aft}); err != nil {
			return err
		}
		out, err = loadProfileChange(ctx, tx, `id = $1`, c.rawID)
		return err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// GET /api/admin/seller-profile-changes?status=&user_id=&page=&page_size=
func (h *handler) listSellerProfileChanges(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	var a sqlArgs
	if v, ok, err := parseEnumQuery(r, "status", enum.ParseApprovalStatus); err != nil {
		return err
	} else if ok {
		a.add(`status = ?`, v)
	}
	if v := strings.TrimSpace(r.URL.Query().Get("user_id")); v != "" {
		uid, err := ids.Parse(ids.User, v)
		if err != nil {
			return httpx.BadRequest("user_id 格式不对")
		}
		a.add(`user_id = ?`, uid)
	}
	ctx := r.Context()
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM seller_profile_change_requests`+a.where(), a.args...).Scan(&total); err != nil {
		return err
	}
	lim, off := a.next(p.PageSize), a.next(p.Offset())
	rows, err := h.d.DB.Query(ctx, `SELECT `+profileChangeCols+` FROM seller_profile_change_requests`+a.where()+
		` ORDER BY requested_at DESC, id DESC LIMIT `+lim+` OFFSET `+off, a.args...)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (sellerProfileChange, error) {
		c, err := scanProfileChange(row)
		if err != nil {
			return sellerProfileChange{}, err
		}
		return *c, nil
	})
	if err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(list, total, p))
	return nil
}
