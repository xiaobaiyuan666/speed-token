package settlement

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/file"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/signing"
)

// 处理函数。路由在 module.go 的 Register 里；这里的方法可直接被测试调用（上下文里放 auth.WithUser / auth.WithStaff）。

func userOf(r *http.Request) (int64, error) {
	id, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return id, nil
}

// StaffOf 返回当前后台账号。
func StaffOf(r *http.Request) (Staff, error) {
	s := auth.StaffSession(r.Context())
	if s == nil {
		return Staff{}, httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	return Staff{ID: s.SubjectID, Role: s.Role}, nil
}

// ParseOptionalID 解析可选的对外 ID 查询参数；格式不对返回 400。
func ParseOptionalID(r *http.Request, name string, kind ids.Kind) (int64, error) {
	v := strings.TrimSpace(r.URL.Query().Get(name))
	if v == "" {
		return 0, nil
	}
	id, err := ids.Parse(kind, v)
	if err != nil {
		return 0, httpx.BadRequest(name + " 格式不对")
	}
	return id, nil
}

// ParseTimeParam 解析 RFC3339 或 YYYY-MM-DD（北京日期零点）。
func ParseTimeParam(r *http.Request, name string) (*time.Time, error) {
	v := strings.TrimSpace(r.URL.Query().Get(name))
	if v == "" {
		return nil, nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return &t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02", v, clock.Shanghai); err == nil {
		return &t, nil
	}
	return nil, httpx.BadRequest(name + " 格式为 RFC3339 或 YYYY-MM-DD")
}

func parseEnumParam(r *http.Request, name string, parse func(string) (int16, error)) (int16, error) {
	v := strings.TrimSpace(r.URL.Query().Get(name))
	if v == "" {
		return 0, nil
	}
	n, err := parse(v)
	if err != nil {
		return 0, httpx.BadRequest(name + " 取值不对")
	}
	return n, nil
}

// where 是拼装可选筛选条件的小工具。
type where struct {
	conds []string
	args  []any
}

func (w *where) add(cond string, arg any) {
	w.args = append(w.args, arg)
	w.conds = append(w.conds, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(w.args))))
}

func (w *where) sql() string {
	if len(w.conds) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(w.conds, " AND ")
}

func (w *where) page(p httpx.Page) (string, []any) {
	args := append(append([]any{}, w.args...), p.PageSize, p.Offset())
	return fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(w.args)+1, len(w.args)+2), args
}

// mapErr 把包内错误转成接口错误。
func mapErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrEntryNotFound):
		return httpx.NotFound("结算明细不存在")
	case errors.Is(err, ErrAlreadyReversed):
		return httpx.Conflict("该明细已全额冲正")
	case errors.Is(err, ErrReversalTooLarge):
		return httpx.BadRequest("冲正金额超过可冲正余额")
	case errors.Is(err, ErrNotReversible):
		return httpx.Conflict("仅成交与验真调用明细可冲正")
	}
	var lb *LockBlocked
	if errors.As(err, &lb) {
		return &httpx.Error{Code: httpx.CodeConflict, Message: lb.Reason}
	}
	return err
}

// ---- 我的卖出：台账 ----

type ledgerResp struct {
	httpx.List[LedgerDTO]
	Balances balancesView `json:"balances"` // 科目余额 + probe_pending_micros（待结算里的验真补偿）
	// FreePayableMicros 是可用中未被对账单收录、未被申请占用的部分（随时转上限）
	FreePayableMicros int64 `json:"free_payable_micros"`
}

func (s *Service) handleLedger(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	f := &where{}
	f.add("seller_id = ?", uid)
	if a, err := parseEnumParam(r, "account", enum.ParseSellerAccount); err != nil {
		return err
	} else if a != 0 {
		f.add("account = ?", a)
	}
	if t, err := parseEnumParam(r, "type", enum.ParseSellerLedgerType); err != nil {
		return err
	} else if t != 0 {
		f.add("type = ?", t)
	}
	if t, err := ParseTimeParam(r, "from"); err != nil {
		return err
	} else if t != nil {
		f.add("created_at >= ?", *t)
	}
	if t, err := ParseTimeParam(r, "to"); err != nil {
		return err
	} else if t != nil {
		f.add("created_at < ?", *t)
	}
	ctx := r.Context()
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM seller_ledgers`+f.sql(), f.args...).Scan(&total); err != nil {
		return err
	}
	lim, args := f.page(p)
	rows, err := s.DB.Query(ctx, `SELECT id, account, type, amount, balance_after, ref_type, ref_id, created_at FROM seller_ledgers`+f.sql()+
		` ORDER BY created_at DESC, id DESC`+lim, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []LedgerDTO
	for rows.Next() {
		var d LedgerDTO
		var id, refID int64
		var acct, typ, refType int16
		if err := rows.Scan(&id, &acct, &typ, &d.AmountMicros, &d.BalanceAfterMicros, &refType, &refID, &d.CreatedAt); err != nil {
			return err
		}
		d.ID, d.Account, d.Type, d.RefType, d.RefID = ids.Format(ids.SellerLedger, id), enum.SellerAccount(acct), enum.SellerLedgerType(typ),
			enum.RefType(refType), RefString(refType, refID)
		items = append(items, d)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	bal, err := GetBalances(ctx, s.DB, uid)
	if err != nil {
		return err
	}
	free, err := FreePayable(ctx, s.DB, uid)
	if err != nil {
		return err
	}
	bv, err := viewBalances(ctx, s.DB, uid, bal)
	if err != nil {
		return err
	}
	httpx.OK(w, ledgerResp{List: httpx.NewList(items, total, p), Balances: bv, FreePayableMicros: free})
	return nil
}

// ---- 我的卖出：对账单 ----

func (s *Service) listStatements(r *http.Request, sellerID int64, admin bool) (any, error) {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return nil, err
	}
	f := &where{}
	if sellerID != 0 {
		f.add("seller_id = ?", sellerID)
	}
	if admin && r.URL.Query().Get("status") == "late_disputed" {
		// 视为确认后有待财务处理的异议
		f.add("EXISTS (SELECT 1 FROM statement_late_disputes ld WHERE ld.statement_id = statements.id AND ld.status = ?)", 1)
	} else if st, err := parseEnumParam(r, "status", enum.ParseStatementStatus); err != nil {
		return nil, err
	} else if st != 0 {
		f.add("status = ?", st)
	} else if !admin {
		f.add("status <> ?", enum.StatementVoided)
	}
	if v := r.URL.Query().Get("period"); v != "" {
		pp, err := ParsePeriod(v)
		if err != nil {
			return nil, httpx.BadRequest(err.Error())
		}
		f.add("period_start = ?", pp.FirstDay())
	}
	ctx := r.Context()
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM statements`+f.sql(), f.args...).Scan(&total); err != nil {
		return nil, err
	}
	lim, args := f.page(p)
	rows, err := s.DB.Query(ctx, `SELECT `+stmtCols+` FROM statements`+f.sql()+` ORDER BY period_start DESC, created_at DESC`+lim, args...)
	if err != nil {
		return nil, err
	}
	var list []*Statement
	for rows.Next() {
		st, err := scanStmt(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, st)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var items []StatementDTO
	for _, st := range list {
		d, err := s.statementDTO(ctx, s.DB, st, admin)
		if err != nil {
			return nil, err
		}
		items = append(items, *d)
	}
	return httpx.NewList(items, total, p), nil
}

func (s *Service) handleSellerStatements(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	out, err := s.listStatements(r, uid, false)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

func (s *Service) handleSellerStatement(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Statement)
	if err != nil {
		return err
	}
	ctx := r.Context()
	st, err := getStmt(ctx, s.DB, id, false)
	if err != nil {
		return err
	}
	if st.SellerID != uid {
		return httpx.NotFound("对账单不存在")
	}
	return s.writeStatementDetail(w, r, st, false)
}

// handleAdminStatement 是 GET /api/admin/statements/{id}：与卖家详情同一结构（管理端视图，含按挂牌子表；?include=entries 带明细）。
func (s *Service) handleAdminStatement(w http.ResponseWriter, r *http.Request) error {
	if _, err := StaffOf(r); err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Statement)
	if err != nil {
		return err
	}
	st, err := getStmt(r.Context(), s.DB, id, false)
	if err != nil {
		return err
	}
	return s.writeStatementDetail(w, r, st, true)
}

func (s *Service) writeStatementDetail(w http.ResponseWriter, r *http.Request, st *Statement, admin bool) error {
	ctx := r.Context()
	id := st.ID
	d, err := s.statementDTO(ctx, s.DB, st, admin)
	if err != nil {
		return err
	}
	if d.Listings, err = statementListings(ctx, s.DB, id); err != nil {
		return err
	}
	if r.URL.Query().Get("include") == "entries" {
		rows, err := s.DB.Query(ctx, `SELECT `+entryListCols+entryListFrom+` WHERE e.statement_id = $1 ORDER BY e.id LIMIT 5000`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		d.Entries = []EntryDTO{}
		for rows.Next() {
			e, err := scanEntryDTO(rows, admin)
			if err != nil {
				return err
			}
			d.Entries = append(d.Entries, e)
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	httpx.OK(w, d)
	return nil
}

type noteBody struct {
	Note string `json:"note"`
}

func (s *Service) handleConfirm(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Statement)
	if err != nil {
		return err
	}
	// 请求体可选 {after_lock: none|transfer|settle, payout_account_id, remember}；不带时用记住的偏好
	var b struct {
		AfterLock       string `json:"after_lock"`
		PayoutAccountID string `json:"payout_account_id"`
		Remember        bool   `json:"remember"`
	}
	if r.ContentLength != 0 {
		if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
			return err
		}
	}
	var opt *ConfirmOption
	if b.AfterLock != "" {
		al, err := ParseAfterLock(b.AfterLock)
		if err != nil {
			return err
		}
		opt = &ConfirmOption{AfterLock: &al, Remember: b.Remember}
		if b.PayoutAccountID != "" {
			if opt.PayoutAccountID, err = ids.Parse(ids.PayoutAccount, b.PayoutAccountID); err != nil {
				return httpx.BadRequest("payout_account_id 格式不对")
			}
		}
	}
	st, err := s.ConfirmWith(r.Context(), uid, id, opt)
	if err != nil {
		return err
	}
	return s.writeStatement(w, r, st, false)
}

func (s *Service) handleSellerDispute(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Statement)
	if err != nil {
		return err
	}
	var b struct {
		Note        string   `json:"note"`
		Attachments []string `json:"attachments"`
	}
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	st, err := s.SellerDispute(r.Context(), uid, id, b.Note, b.Attachments...)
	if err != nil {
		return err
	}
	return s.writeStatement(w, r, st, false)
}

// handleSellerLateDispute 是 POST /api/console/sell/statements/{id}/late-dispute。
func (s *Service) handleSellerLateDispute(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Statement)
	if err != nil {
		return err
	}
	var b struct {
		Note        string   `json:"note"`
		Attachments []string `json:"attachments"`
	}
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	if _, err := s.SellerLateDispute(r.Context(), uid, id, b.Note, b.Attachments...); err != nil {
		return err
	}
	st, err := getStmt(r.Context(), s.DB, id, false)
	if err != nil {
		return err
	}
	return s.writeStatement(w, r, st, false)
}

// handleResolveLateDispute 是 POST /api/admin/statements/{id}/late-dispute/resolve {decision: correct|maintain, note, adjustment_id}。
func (s *Service) handleResolveLateDispute(w http.ResponseWriter, r *http.Request) error {
	staff, err := StaffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Statement)
	if err != nil {
		return err
	}
	var b struct {
		Decision     string `json:"decision"`
		Note         string `json:"note"`
		AdjustmentID string `json:"adjustment_id"`
	}
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	if _, err := s.ResolveLateDispute(r.Context(), staff, id, b.Decision, b.Note, b.AdjustmentID); err != nil {
		return err
	}
	st, err := getStmt(r.Context(), s.DB, id, false)
	if err != nil {
		return err
	}
	return s.writeStatement(w, r, st, true)
}

func (s *Service) writeStatement(w http.ResponseWriter, r *http.Request, st *Statement, admin bool) error {
	d, err := s.statementDTO(r.Context(), s.DB, st, admin)
	if err != nil {
		return err
	}
	httpx.OK(w, d)
	return nil
}

// ---- 我的卖出：收款账户 ----

type payoutBody struct {
	HolderName  *string `json:"holder_name"`
	AccountNo   *string `json:"account_no"`
	BankName    *string `json:"bank_name"`
	AccountKind *string `json:"account_kind"`
	IsDefault   *bool   `json:"is_default"`
}

func (b payoutBody) input() (PayoutInput, error) {
	in := PayoutInput{HolderName: b.HolderName, AccountNo: b.AccountNo, BankName: b.BankName, IsDefault: b.IsDefault}
	if b.AccountKind != nil {
		k, err := enum.ParsePayoutAccountKind(*b.AccountKind)
		if err != nil {
			return in, httpx.BadRequest("account_kind 取 " + strings.Join(enum.PayoutAccountKindCodes(), "、"))
		}
		in.AccountKind = &k
	}
	return in, nil
}

func (s *Service) handleListPayout(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	list, err := s.ListPayoutAccounts(r.Context(), uid)
	if err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(list, int64(len(list)), httpx.Page{Page: 1, PageSize: max(len(list), 1)}))
	return nil
}

// GET /api/console/sell/payout-accounts/expected-holder：户名预检
func (s *Service) handleExpectedHolder(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	out, err := s.ExpectedHolderOf(r.Context(), uid)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

func (s *Service) handleCreatePayout(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	var b payoutBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	in, err := b.input()
	if err != nil {
		return err
	}
	// 银行账号是敏感个人信息，添加前须有单独同意（未撤回、当前版本、30 分钟内）
	if err := signing.RequireSensitiveConsent(r.Context(), s.DB, uid, signing.ConsentScenePayout, s.now()); err != nil {
		return err
	}
	out, err := s.CreatePayoutAccount(r.Context(), uid, in)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, out)
	return nil
}

func (s *Service) handleUpdatePayout(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.PayoutAccount)
	if err != nil {
		return err
	}
	var b payoutBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	in, err := b.input()
	if err != nil {
		return err
	}
	// 改户名、账号、开户行、账户类型等于重新提交银行账户信息，同样须有单独同意；只设默认账户不涉及
	if in.HolderName != nil || in.AccountNo != nil || in.BankName != nil || in.AccountKind != nil {
		if err := signing.RequireSensitiveConsent(r.Context(), s.DB, uid, signing.ConsentScenePayout, s.now()); err != nil {
			return err
		}
	}
	out, err := s.UpdatePayoutAccount(r.Context(), uid, id, in)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

func (s *Service) handleDeletePayout(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.PayoutAccount)
	if err != nil {
		return err
	}
	if err := s.DisablePayoutAccount(r.Context(), uid, id); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"id": ids.Format(ids.PayoutAccount, id), "status": enum.PayoutAccountStatus(enum.PayoutDisabled)})
	return nil
}

func (s *Service) handleVerifyPayout(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.PayoutAccount)
	if err != nil {
		return err
	}
	out, err := s.SubmitPayoutVerify(r.Context(), uid, id)
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"account": out, "verify_method": "manual",
		"message": "已提交人工核验，财务核验后状态变为已验证；小额打款自动验证在后续版本提供"})
	return nil
}

// ---- 我的卖出：结算申请 ----

func (s *Service) listRequests(r *http.Request, sellerID int64, admin bool) (any, error) {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return nil, err
	}
	q := r.URL.Query()
	f := &where{}
	if sellerID != 0 {
		f.add("seller_id = ?", sellerID)
	}
	if st, err := parseEnumParam(r, "status", enum.ParseSettlementStatus); err != nil {
		return nil, err
	} else if st != 0 {
		f.add("status = ?", st)
	}
	if admin {
		if sid, err := ParseOptionalID(r, "seller_id", ids.User); err != nil {
			return nil, err
		} else if sid != 0 {
			f.add("seller_id = ?", sid)
		}
		// 按编号只取这一张（管理端抽屉链接直达 ?id=srq_…）
		if rid, err := ParseOptionalID(r, "id", ids.SettlementRequest); err != nil {
			return nil, err
		} else if rid != 0 {
			f.add("id = ?", rid)
		}
		th := s.reviewThreshold(r.Context())
		switch q.Get("queue") {
		case "":
		case "first_review": // 待审核：首审未完成
			f.add("status = ? AND reviewer_id IS NULL", enum.SettleReviewing)
		case "second_review": // 待复核：大额首审已通过、未复核
			f.add("status = ? AND reviewer_id IS NOT NULL AND second_reviewer_id IS NULL", enum.SettleReviewing)
			f.add("amount > ?", th)
		default:
			return nil, httpx.BadRequest("queue 取 first_review 或 second_review")
		}
		if t, err := ParseTimeParam(r, "from"); err != nil {
			return nil, err
		} else if t != nil {
			f.add("created_at >= ?", *t)
		}
		if t, err := ParseTimeParam(r, "to"); err != nil {
			return nil, err
		} else if t != nil {
			f.add("created_at < ?", *t)
		}
		for _, k := range []string{"min_amount_micros", "max_amount_micros"} {
			if v := q.Get(k); v != "" {
				n, err := strconv.ParseInt(v, 10, 64)
				if err != nil {
					return nil, httpx.BadRequest(k + " 必须是整数")
				}
				if k == "min_amount_micros" {
					f.add("amount >= ?", n)
				} else {
					f.add("amount <= ?", n)
				}
			}
		}
	}
	ctx := r.Context()
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM settlement_requests`+f.sql(), f.args...).Scan(&total); err != nil {
		return nil, err
	}
	lim, args := f.page(p)
	rows, err := s.DB.Query(ctx, `SELECT `+reqCols+` FROM settlement_requests`+f.sql()+` ORDER BY created_at DESC`+lim, args...)
	if err != nil {
		return nil, err
	}
	var list []*reqRow
	for rows.Next() {
		rr, err := scanReq(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, rr)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var items []SettlementRequest
	for _, rr := range list {
		d, err := s.reqDTO(ctx, s.DB, rr, admin)
		if err != nil {
			return nil, err
		}
		items = append(items, *d)
	}
	return httpx.NewList(items, total, p), nil
}

func (s *Service) handleSellerRequests(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	out, err := s.listRequests(r, uid, false)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

type createReqBody struct {
	StatementIDs    []string `json:"statement_ids"`
	PayoutAccountID string   `json:"payout_account_id"`
}

func (s *Service) handleCreateRequest(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	var b createReqBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	in := CreateRequestInput{}
	for _, v := range b.StatementIDs {
		id, err := ids.Parse(ids.Statement, v)
		if err != nil {
			return httpx.BadRequest("statement_ids 格式不对")
		}
		in.StatementIDs = append(in.StatementIDs, id)
	}
	if in.PayoutAccountID, err = ids.Parse(ids.PayoutAccount, b.PayoutAccountID); err != nil {
		return httpx.BadRequest("payout_account_id 格式不对")
	}
	out, err := s.CreateRequest(r.Context(), uid, in)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, out)
	return nil
}

type invoiceBody struct {
	InvoiceNo    string   `json:"invoice_no"`
	FileKey      string   `json:"file_key"`
	FileKeys     []string `json:"file_keys"` // 1–3 个；与 file_key 合并去重
	InvoiceDate  string   `json:"invoice_date"`
	AmountMicros int64    `json:"amount_micros"` // 价税合计，必须等于申请金额（必填）
	TaxMicros    *int64   `json:"tax_micros"`    // 税额（必填，免税填 0）
}

func (s *Service) handleInvoice(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.SettlementRequest)
	if err != nil {
		return err
	}
	var b invoiceBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	out, err := s.UploadInvoice(r.Context(), uid, id, InvoiceInput{No: b.InvoiceNo, Date: b.InvoiceDate, TotalMicros: b.AmountMicros, TaxMicros: b.TaxMicros,
		FileKeys: append([]string{b.FileKey}, b.FileKeys...)})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// handleSellerVoucher 是 GET /api/console/sell/settlement-requests/{id}/voucher：卖家下载本人结算申请的打款回单。
// 只有财务以文件上传的回单（POST /api/admin/files，purpose=payout_voucher）可下载；登记的是回单编号时 404。
func (s *Service) handleSellerVoucher(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.SettlementRequest)
	if err != nil {
		return err
	}
	ctx := r.Context()
	rq, err := s.loadReq(ctx, s.DB, id, false)
	if err != nil {
		return err
	}
	if rq.SellerID != uid {
		return httpx.NotFound("结算申请不存在")
	}
	f, ok, err := voucherFile(ctx, s.DB, rq)
	if err != nil {
		return err
	}
	if !ok {
		return httpx.NotFound("该申请没有可下载的打款回单")
	}
	if s.Storage == nil {
		return httpx.E(httpx.CodeUnavailable, "文件存储未配置")
	}
	return file.Serve(w, r, s.Storage, f)
}

func (s *Service) handleCancelRequest(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.SettlementRequest)
	if err != nil {
		return err
	}
	out, err := s.CancelRequest(r.Context(), uid, id)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// ---- 管理端：结算申请 ----

func (s *Service) handleAdminRequests(w http.ResponseWriter, r *http.Request) error {
	out, err := s.listRequests(r, 0, true)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

type adminReqBody struct {
	ManualChecked   bool   `json:"manual_checked"` // 已人工查验发票（原因写在 note）
	Note            string `json:"note"`
	Reason          string `json:"reason"`
	VoucherKey      string `json:"voucher_key"`
	BankSerial      string `json:"bank_serial"`
	PaidOn          string `json:"paid_on"`
	PayoutAccountID string `json:"payout_account_id"`
}

func (s *Service) handleAdminRequestAction(act string) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		staff, err := StaffOf(r)
		if err != nil {
			return err
		}
		id, err := httpx.PathID(r, "id", ids.SettlementRequest)
		if err != nil {
			return err
		}
		var b adminReqBody
		if r.ContentLength != 0 {
			if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
				return err
			}
		}
		a := AdminRequestAction{Note: b.Note, VoucherKey: b.VoucherKey, BankSerial: b.BankSerial, PaidOn: b.PaidOn, ManualChecked: b.ManualChecked}
		if b.PayoutAccountID != "" {
			if a.PayoutAccountID, err = ids.Parse(ids.PayoutAccount, b.PayoutAccountID); err != nil {
				return httpx.BadRequest("payout_account_id 格式不对")
			}
		}
		ctx := r.Context()
		var out *SettlementRequest
		switch act {
		case "approve":
			out, err = s.ApproveRequest(ctx, staff, id, a)
		case "reject":
			out, err = s.RejectRequest(ctx, staff, id, firstNonEmpty(b.Reason, b.Note))
		case "mark-paid":
			out, err = s.MarkPaid(ctx, staff, id, a)
		case "mark-failed":
			out, err = s.MarkFailed(ctx, staff, id, firstNonEmpty(b.Reason, b.Note))
		case "retry":
			out, err = s.RetryRequest(ctx, staff, id, a)
		case "return-invoice":
			out, err = s.ReturnInvoice(ctx, staff, id, firstNonEmpty(b.Reason, b.Note))
		}
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// ---- 管理端：收款账户核验 ----

func (s *Service) handleAdminPayouts(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	f := &where{}
	f.add("status <> ?", enum.PayoutDisabled)
	if st, err := parseEnumParam(r, "status", enum.ParsePayoutAccountStatus); err != nil {
		return err
	} else if st != 0 {
		f.add("status = ?", st)
	}
	if uid, err := ParseOptionalID(r, "user_id", ids.User); err != nil {
		return err
	} else if uid != 0 {
		f.add("user_id = ?", uid)
	}
	ctx := r.Context()
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM payout_accounts`+f.sql(), f.args...).Scan(&total); err != nil {
		return err
	}
	lim, args := f.page(p)
	rows, err := s.DB.Query(ctx, `SELECT `+payoutCols+` FROM payout_accounts`+f.sql()+` ORDER BY created_at DESC`+lim, args...)
	if err != nil {
		return err
	}
	var raw []*payoutAccount
	for rows.Next() {
		pa, err := scanPayout(rows)
		if err != nil {
			rows.Close()
			return err
		}
		raw = append(raw, pa)
	}
	rows.Close()
	var items []PayoutAccount
	for _, pa := range raw {
		d := s.payoutDTO(ctx, pa)
		name, kt, err := subject(ctx, s.DB, pa.UserID)
		if err != nil {
			return err
		}
		k := enum.KYCType(kt)
		match := normHolder(name) == normHolder(pa.Holder)
		d.SubjectName, d.KYCType, d.NameMatches = &name, &k, &match
		items = append(items, d)
	}
	httpx.OK(w, httpx.NewList(items, total, p))
	return nil
}

type verifyBody struct {
	Result            string     `json:"result"`
	Method            string     `json:"method"`
	Note              string     `json:"note"`
	ExpectedChangedAt *time.Time `json:"expected_changed_at"`
	ExpectedStatus    string     `json:"expected_status"`
}

func (s *Service) handleAdminVerifyPayout(w http.ResponseWriter, r *http.Request) error {
	staff, err := StaffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.PayoutAccount)
	if err != nil {
		return err
	}
	var b verifyBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	out, err := s.verifyPayout(r.Context(), staff, id, b)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// ---- 管理端：结算明细 ----

func (s *Service) handleAdminEntries(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	f := &where{}
	for _, it := range []struct {
		name string
		kind ids.Kind
		col  string
	}{{"seller_id", ids.User, "e.seller_id"}, {"buyer_id", ids.User, "e.buyer_id"}, {"listing_id", ids.Listing, "ur.listing_id"},
		{"statement_id", ids.Statement, "e.statement_id"}} {
		if v, err := ParseOptionalID(r, it.name, it.kind); err != nil {
			return err
		} else if v != 0 {
			f.add(it.col+" = ?", v)
		}
	}
	if v := strings.TrimSpace(q.Get("request_id")); v != "" {
		f.add("(ur.base_request_id = ? OR ur.litellm_call_id = ?)", v)
	}
	if t, err := parseEnumParam(r, "type", enum.ParseEntryType); err != nil {
		return err
	} else if t != 0 {
		f.add("e.type = ?", t)
	}
	if st, err := parseEnumParam(r, "status", enum.ParseEntryStatus); err != nil {
		return err
	} else if st != 0 {
		f.add("e.status = ?", st)
	}
	if v := q.Get("flag"); v != "" {
		bit, ok := enum.HoldFlagByName[v]
		if !ok {
			return httpx.BadRequest("flag 取值不对")
		}
		f.add("e.hold_flags & ? <> 0", bit)
	}
	if q.Get("pending_action") == "true" {
		f.conds = append(f.conds, "EXISTS (SELECT 1 FROM settlement_entry_actions a WHERE a.entry_id = e.id AND a.status = 1)")
	}
	if t, err := ParseTimeParam(r, "from"); err != nil {
		return err
	} else if t != nil {
		f.add("e.created_at >= ?", *t)
	}
	if t, err := ParseTimeParam(r, "to"); err != nil {
		return err
	} else if t != nil {
		f.add("e.created_at < ?", *t)
	}
	ctx := r.Context()
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*)`+entryListFrom+f.sql(), f.args...).Scan(&total); err != nil {
		return err
	}
	lim, args := f.page(p)
	rows, err := s.DB.Query(ctx, `SELECT `+entryListCols+entryListFrom+f.sql()+` ORDER BY e.id DESC`+lim, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []EntryDTO
	for rows.Next() {
		d, err := scanEntryDTO(rows, true)
		if err != nil {
			return err
		}
		items = append(items, d)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := fillSellerNames(ctx, s.DB, items); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, p))
	return nil
}

type entryActionBody struct {
	Flag     string `json:"flag"`
	Reason   string `json:"reason"`
	Decision string `json:"decision"`
	Note     string `json:"note"`
}

func (s *Service) handleEntryAction(action int16) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		staff, err := StaffOf(r)
		if err != nil {
			return err
		}
		id, err := httpx.PathID(r, "id", ids.SettlementEntry)
		if err != nil {
			return err
		}
		var b entryActionBody
		if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
			return err
		}
		ctx := r.Context()
		if b.Decision != "" {
			out, err := s.ReviewEntryAction(ctx, staff, id, action, Decision{Decision: b.Decision, Note: b.Note})
			if err != nil {
				return mapErr(err)
			}
			httpx.OK(w, out)
			return nil
		}
		var flag int16
		if action != ActionVoid {
			bit, ok := enum.HoldFlagByName[b.Flag]
			if !ok {
				return httpx.BadRequest("flag 必填，取 " + strings.Join(enum.HoldFlags(0xff).Names(), "、"))
			}
			flag = bit
		}
		out, err := s.RequestEntryAction(ctx, staff, id, action, flag, firstNonEmpty(b.Reason, b.Note))
		if err != nil {
			return mapErr(err)
		}
		httpx.WriteJSON(w, http.StatusAccepted, out)
		return nil
	})
}

// ---- 管理端：对账单 ----

type generateBody struct {
	Period   string `json:"period"`
	SellerID string `json:"seller_id"`
}

func (s *Service) handleGenerate(w http.ResponseWriter, r *http.Request) error {
	var b generateBody
	if r.ContentLength != 0 {
		if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
			return err
		}
	}
	p := PrevMonth(s.now())
	if b.Period != "" {
		var err error
		if p, err = ParsePeriod(b.Period); err != nil {
			return httpx.BadRequest(err.Error())
		}
	}
	if p.EndExclusive().After(s.now()) {
		return httpx.BadRequest("只能为已结束的自然月出对账单")
	}
	var seller int64
	if b.SellerID != "" {
		var err error
		if seller, err = ids.Parse(ids.User, b.SellerID); err != nil {
			return httpx.BadRequest("seller_id 格式不对")
		}
	}
	ctx := r.Context()
	if _, err := s.ReleaseDue(ctx, 0); err != nil {
		return err
	}
	res, err := s.Generate(ctx, p, seller)
	if err != nil {
		return err
	}
	created := []string{}
	for _, id := range res.Created {
		created = append(created, ids.Format(ids.Statement, id))
	}
	httpx.OK(w, map[string]any{"period": res.Period, "sellers": res.Sellers, "created": created, "created_count": len(created),
		"skipped": res.Skipped, "failures": res.Failures, "payable_total_micros": res.Payable, "held_entries": res.HeldN})
	return nil
}

func (s *Service) handleAdminStatements(w http.ResponseWriter, r *http.Request) error {
	sid, err := ParseOptionalID(r, "seller_id", ids.User)
	if err != nil {
		return err
	}
	out, err := s.listStatements(r, sid, true)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

type stmtAdminBody struct {
	Decision      string `json:"decision"`
	Note          string `json:"note"`
	Reason        string `json:"reason"`
	Conclusion    string `json:"conclusion"`
	Basis         string `json:"basis"`
	WhitelistPair *struct {
		SellerID string `json:"seller_id"`
		BuyerID  string `json:"buyer_id"`
	} `json:"whitelist_pair"`
}

type batchLockReq struct {
	IDs []string `json:"ids"`
}

// handleBatchLock 是 POST /api/admin/statements/batch-lock：逐张跑与「锁定」相同的检查，返回每张的结果（锁定 / 被拦原因）。
func (s *Service) handleBatchLock(w http.ResponseWriter, r *http.Request) error {
	staff, err := StaffOf(r)
	if err != nil {
		return err
	}
	var req batchLockReq
	if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
		return err
	}
	if len(req.IDs) == 0 || len(req.IDs) > 50 {
		return httpx.BadRequest("一次选 1～50 张对账单")
	}
	list := make([]int64, 0, len(req.IDs))
	seen := map[int64]bool{}
	for _, v := range req.IDs {
		id, err := ids.Parse(ids.Statement, v)
		if err != nil {
			return httpx.BadRequest("对账单 ID 格式不对：" + v)
		}
		if !seen[id] {
			seen[id] = true
			list = append(list, id)
		}
	}
	res := s.BatchLock(r.Context(), staff.ID, list)
	locked := 0
	for _, x := range res {
		if x.Locked {
			locked++
		}
	}
	httpx.OK(w, map[string]any{"items": res, "locked": locked, "blocked": len(res) - locked})
	return nil
}

func (s *Service) handleStatementAction(act string) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		staff, err := StaffOf(r)
		if err != nil {
			return err
		}
		id, err := httpx.PathID(r, "id", ids.Statement)
		if err != nil {
			return err
		}
		var b stmtAdminBody
		if r.ContentLength != 0 {
			if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
				return err
			}
		}
		ctx := r.Context()
		var st *Statement
		switch act {
		case "lock":
			st, err = s.Lock(ctx, staff.ID, id)
			var lb *LockBlocked
			if errors.As(err, &lb) {
				httpx.WriteJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": httpx.CodeConflict, "message": lb.Reason,
					"request_id": httpx.RequestID(ctx), "detail": lb.Detail}, "check": lb.Detail}) // check 为旧位置，保留兼容
				return nil
			}
		case "resolve-dispute":
			st, err = s.ResolveDispute(ctx, id, b.Decision, firstNonEmpty(b.Note, b.Reason))
		case "regenerate":
			st, err = s.Regenerate(ctx, id, firstNonEmpty(b.Reason, b.Note))
		case "concentration-review":
			if b.Decision != "" {
				rv, err := s.ReviewConcentration(ctx, staff, id, Decision{Decision: b.Decision, Note: b.Note})
				if err != nil {
					return err
				}
				httpx.OK(w, rv)
				return nil
			}
			var buyer int64
			if b.WhitelistPair != nil {
				if buyer, err = ids.Parse(ids.User, b.WhitelistPair.BuyerID); err != nil {
					return httpx.BadRequest("whitelist_pair.buyer_id 格式不对")
				}
				if b.WhitelistPair.SellerID != "" {
					cur, err := getStmt(ctx, s.DB, id, false)
					if err != nil {
						return err
					}
					if b.WhitelistPair.SellerID != ids.Format(ids.User, cur.SellerID) {
						return httpx.BadRequest("whitelist_pair.seller_id 必须是本对账单的卖家")
					}
				}
			}
			rv, err := s.RequestConcentrationReview(ctx, staff, id, b.Conclusion, b.Basis, buyer)
			if err != nil {
				return err
			}
			httpx.WriteJSON(w, http.StatusAccepted, rv)
			return nil
		}
		if err != nil {
			return mapErr(err)
		}
		return s.writeStatement(w, r, st, true)
	})
}

// ---- 管理端：服务费返还、保证金 ----

type rebateBody struct {
	SellerID     string `json:"seller_id"`
	Period       string `json:"period"`
	RebateMicros int64  `json:"rebate_amount_micros"`
	RuleNote     string `json:"rule_note"`
	RebateID     string `json:"rebate_id"`
	Decision     string `json:"decision"`
	Note         string `json:"note"`
}

// handleListRebates 是 GET /api/admin/fee-rebates：服务费返还列表（超管复核、财务查看发起结果）。
// 筛选 status（pending / approved / rejected）、seller_id、period（YYYY-MM）；按发起时间倒序分页。
func (s *Service) handleListRebates(w http.ResponseWriter, r *http.Request) error {
	if _, err := StaffOf(r); err != nil {
		return err
	}
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	var status int16
	if v := strings.TrimSpace(q.Get("status")); v != "" && v != "all" {
		n, err := enum.ParseApprovalStatus(v)
		if err != nil {
			return httpx.BadRequest("status 取 pending、approved、rejected")
		}
		status = n
	}
	seller, err := ParseOptionalID(r, "seller_id", ids.User)
	if err != nil {
		return err
	}
	var period *time.Time
	if v := strings.TrimSpace(q.Get("period")); v != "" {
		p, err := ParsePeriod(v)
		if err != nil {
			return httpx.BadRequest(err.Error())
		}
		d := p.FirstDay()
		period = &d
	}
	ctx := r.Context()
	where := ` WHERE ($1::smallint = 0 OR status = $1) AND ($2::bigint = 0 OR seller_id = $2) AND ($3::date IS NULL OR period = $3::date)`
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM fee_rebates`+where, status, seller, period).Scan(&total); err != nil {
		return err
	}
	rows, err := s.DB.Query(ctx, `SELECT id FROM fee_rebates`+where+` ORDER BY created_at DESC, id DESC LIMIT $4 OFFSET $5`,
		status, seller, period, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	var idList []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		idList = append(idList, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	items := []FeeRebate{}
	for _, id := range idList {
		fr, err := loadRebate(ctx, s.DB, id)
		if err != nil {
			return err
		}
		items = append(items, *fr)
	}
	httpx.OK(w, httpx.NewList(items, total, pg))
	return nil
}

func (s *Service) handleFeeRebate(w http.ResponseWriter, r *http.Request) error {
	staff, err := StaffOf(r)
	if err != nil {
		return err
	}
	var b rebateBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	ctx := r.Context()
	if b.Decision != "" {
		id, err := ids.Parse(ids.FeeRebate, b.RebateID)
		if err != nil {
			return httpx.BadRequest("rebate_id 格式不对")
		}
		out, err := s.ReviewRebate(ctx, staff, id, Decision{Decision: b.Decision, Note: b.Note})
		if err != nil {
			return mapErr(err)
		}
		httpx.OK(w, out)
		return nil
	}
	seller, err := ids.Parse(ids.User, b.SellerID)
	if err != nil {
		return httpx.BadRequest("seller_id 格式不对")
	}
	p, err := ParsePeriod(b.Period)
	if err != nil {
		return httpx.BadRequest(err.Error())
	}
	out, err := s.RequestRebate(ctx, staff, seller, p, b.RebateMicros, b.RuleNote)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusAccepted, out)
	return nil
}

type depositBody struct {
	Direction    string `json:"direction"`
	AmountMicros int64  `json:"amount_micros"`
	Note         string `json:"note"`
}

func (s *Service) handleDeposit(w http.ResponseWriter, r *http.Request) error {
	staff, err := StaffOf(r)
	if err != nil {
		return err
	}
	uid, err := httpx.PathID(r, "id", ids.User)
	if err != nil {
		return err
	}
	var b depositBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	bal, err := s.RegisterDeposit(r.Context(), staff, uid, b.Direction, b.AmountMicros, b.Note)
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"user_id": ids.Format(ids.User, uid), "balances": bal})
	return nil
}

// fillSellerNames 给管理端明细补卖家名称（企业名称 / 脱敏姓名 / 展示名 / 脱敏手机号，与运营总览同口径），每个卖家查一次。
func fillSellerNames(ctx context.Context, q db.Querier, items []EntryDTO) error {
	names := map[string]*string{}
	for i := range items {
		sid := items[i].SellerID
		if _, ok := names[sid]; !ok {
			id, err := ids.Parse(ids.User, sid)
			if err != nil {
				return err
			}
			var n *string
			if err := q.QueryRow(ctx, `SELECT `+market.AdminSellerNameSQL("$1::bigint"), id).Scan(&n); err != nil {
				return err
			}
			names[sid] = n
		}
		items[i].SellerName = names[sid]
	}
	return nil
}
