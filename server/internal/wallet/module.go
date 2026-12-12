// Package wallet 是钱包三科目、流水、调账、收入转余额与熔断额度同步。
//
// 本包负责：
//
//	接口（「钱包」、「用户管理」「结算申请审核」）：
//	  GET /api/console/wallet（三个科目；卖出收入读 settlement 导出的 seller_balances 视图）
//	  GET /api/console/wallet/transactions（钱包流水与卖出收入台账按时间合并）
//	  PUT /api/console/wallet/alert
//	  GET、POST /api/console/wallet/income-transfers（Idempotency-Key 必填；随时转 / 整单转）
//	  GET、PUT /api/console/wallet/income-auto-transfer（余额不足时自动转入的规则；任务 wallet.income_auto_transfer）
//	  GET  /api/admin/income-transfers
//	  POST /api/admin/income-transfers/{id}/approve、/reject
//	  POST /api/admin/adjustments（财务发起，必填原因）
//	  POST /api/admin/adjustments/{id}/review（超管复核）
//	  GET  /api/admin/adjustments（底座未登记，复核队列需要；财务、超管）
//	  GET  /api/admin/users/{id}/wallet-transactions/export（按用户导出资金流水 CSV，先写审计；财务、超管）
//	表：wallets、wallet_transactions（只追加）、income_transfers、adjustments
//	引擎同步：user.budget（max_budget = (可用额 + 已入账请求的引擎成本累计) ÷ 1,000,000，写绝对值，绝不写 spend）
//	任务：wallet.invariants（每日核对：各子余额 = 对应流水之和，不一致告警并冻结相关出账，5.1）
//
// 扣费顺序：自营挂牌 gift → cash_transferred → cash_refundable；第三方挂牌 cash_transferred → cash_refundable。
// 余额变更一律在 db.InTx 里对 wallets 行加锁（或 version 乐观锁），流水与余额同一事务，调账写审计。
// 给 billing、payment 用的记账入口见 ledger.go（Open / Post / Charge / Refund / Commit）。
package wallet

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/settings"
)

// Deps 是本包需要的依赖（从 app.Deps 取；测试直接构造）。
type Deps struct {
	DB            *pgxpool.Pool
	Redis         *redis.Client
	Settings      *settings.Store
	Clock         clock.Clock
	SyncThreshold int64 // ST_BUDGET_SYNC_THRESHOLD
}

// FromApp 从 app.Deps 构造。
func FromApp(d *app.Deps) Deps {
	w := Deps{DB: d.DB, Redis: d.Redis, Settings: d.Settings, Clock: d.Clock, SyncThreshold: DefaultSyncThreshold}
	if d.Config != nil && d.Config.BudgetSyncThreshold > 0 {
		w.SyncThreshold = d.Config.BudgetSyncThreshold
	}
	if w.Clock == nil {
		w.Clock = clock.Real{}
	}
	return w
}

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	h := &handlers{d: FromApp(d)}

	r.Console("GET /api/console/wallet", httpx.Handle(h.getWallet))
	r.Console("GET /api/console/wallet/transactions", httpx.Handle(h.listTransactions))
	r.Console("GET /api/console/wallet/transactions/export", httpx.Handle(h.exportTransactions)) // 资金流水 CSV 导出
	r.Console("PUT /api/console/wallet/alert", httpx.Handle(h.putAlert))
	r.Console("GET /api/console/wallet/income-transfers", httpx.Handle(h.listMyTransfers))
	r.Console("POST /api/console/wallet/income-transfers", httpx.Handle(h.createTransfer))
	// 余额不足时自动转入卖出收入（规则设置）
	r.Console("GET /api/console/wallet/income-auto-transfer", httpx.Handle(h.getAutoTransfer))
	r.Console("PUT /api/console/wallet/income-auto-transfer", httpx.Handle(h.putAutoTransfer))

	r.Admin("GET /api/admin/income-transfers", app.Finance, httpx.Handle(h.adminListTransfers))
	r.Admin("POST /api/admin/income-transfers/{id}/approve", app.Finance, httpx.Handle(h.adminReviewTransfer(true)))
	r.Admin("POST /api/admin/income-transfers/{id}/reject", app.Finance, httpx.Handle(h.adminReviewTransfer(false)))
	r.Admin("GET /api/admin/adjustments", app.Finance, httpx.Handle(h.adminListAdjustments))
	r.Admin("GET /api/admin/users/{id}/wallet-transactions/export", app.Finance, httpx.Handle(h.adminExportUserTransactions)) // 按用户导出资金流水（先写审计）
	r.Admin("POST /api/admin/adjustments", app.Finance, httpx.Handle(h.adminCreateAdjustment))
	r.Admin("POST /api/admin/adjustments/{id}/review", app.SuperOnly, httpx.Handle(h.adminReviewAdjustment))
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job {
	return []app.Job{
		{Name: "wallet.invariants", Proc: app.ProcWorker, Every: 24 * time.Hour, Doc: "每日核对钱包各子余额 = 流水之和（5.1 不变量）；引擎 spend 与累计消费 + D 低频核对（8.5，只告警）",
			Run: func(ctx context.Context) error {
				res, err := CheckInvariants(ctx, d.DB, d.Log)
				if err != nil {
					return err
				}
				if d.Log != nil {
					d.Log.Info("wallet.invariants", "checked", res.Checked, "mismatched", len(res.Mismatched))
				}
				if d.Engine != nil && d.Engine.HasMasterKey() {
					_, err = CheckEngineSpend(ctx, d.DB, d.Engine, d.Log)
				}
				return err
			}},
		// 余额不足时自动转入卖出收入（平台总开关 income_auto_transfer_enabled 关着时直接返回）
		{Name: "wallet.income_auto_transfer", Proc: app.ProcWorker, Every: time.Minute, Doc: "充值余额低于本人设置的阈值时，按随时转规则把可用卖出收入自动转入余额",
			Run: func(ctx context.Context) error {
				st, err := RunAutoTransfers(ctx, FromApp(d), d.Log)
				if err == nil && d.Log != nil && st.Checked > 0 {
					d.Log.Info("wallet.income_auto_transfer", "checked", st.Checked, "done", st.Done, "review", st.Review,
						"skipped", st.Skipped, "blocked", st.Blocked, "failed", st.Failed)
				}
				return err
			}},
	}
}

// SyncHandlers 返回本模块负责的引擎同步任务处理函数。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler {
	return map[string]outbox.Handler{
		outbox.KindUserBudget: BudgetHandler(d.DB, d.Engine, d.Log),
	}
}

type handlers struct{ d Deps }

func staffID(r *http.Request) int64 {
	if s := auth.StaffSession(r.Context()); s != nil {
		return s.SubjectID
	}
	return 0
}

func userID(r *http.Request) (int64, error) {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return uid, nil
}

// ---- GET /api/console/wallet ----

type incomeView struct {
	IncomeBalances
	Transferable Transferable `json:"transfer"`
	HoldDays     int          `json:"hold_days"`
}

type walletView struct {
	CashMicros            int64       `json:"cash_micros"`             // 充值余额（合称）
	CashRefundableMicros  int64       `json:"cash_refundable_micros"`  // 其中充值所得（可为负 = 欠款）
	CashTransferredMicros int64       `json:"cash_transferred_micros"` // 其中收入转入
	RefundableMicros      int64       `json:"refundable_micros"`       // 可申请退款的部分（充值所得的正数部分）
	GiftMicros            int64       `json:"gift_micros"`
	FrozenMicros          int64       `json:"frozen_micros"` // 退款处理中
	DebtMicros            int64       `json:"debt_micros"`   // 欠款
	AlertThresholdMicros  *int64      `json:"alert_threshold_micros"`
	AlertAuto             bool        `json:"alert_auto"`       // 预警线是首次充值时系统自动设的，买家改过或关过为 false
	RefundSettling        bool        `json:"refund_settling"`  // 有退款在等待在途结算（Key 暂停）
	RefundingMicros       int64       `json:"refunding_micros"` // 进行中退款（等待结算 / 复核中 / 处理中）的申请额合计；等待结算阶段尚未冻结，frozen_micros 为 0
	OutflowFrozen         bool        `json:"outflow_frozen"`
	EngineBudgetSynced    bool        `json:"engine_budget_synced"` // 引擎额度是否已同步到当前账本
	Income                *incomeView `json:"income"`               // 未开通卖出能力为 null
	// LowBalanceModels：近 30 天调用过、低余额阈值高于可用余额的模型，按调用次数降序；没有为空数组
	LowBalanceModels []LowBalanceModel `json:"low_balance_models"`
	UpdatedAt        time.Time         `json:"updated_at"`
}

func (h *handlers) getWallet(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	wl, err := Get(ctx, h.d.DB, uid)
	if err != nil {
		return err
	}
	settling, err := RefundSettling(ctx, h.d.DB, uid)
	if err != nil {
		return err
	}
	target, err := BudgetFor(ctx, h.d.DB, wl)
	if err != nil {
		return err
	}
	var refunding int64
	if err := h.d.DB.QueryRow(ctx, `SELECT COALESCE(sum(COALESCE(refundable_amount, requested_amount)), 0)::bigint FROM recharge_refunds
		WHERE user_id = $1 AND status IN ($2, $3, $4)`, uid, enum.RefundSettling, enum.RefundReviewing, enum.RefundProcessing).Scan(&refunding); err != nil {
		return err
	}
	var alertAuto *bool
	if err := h.d.DB.QueryRow(ctx, `SELECT alert_auto FROM wallets WHERE user_id = $1`, uid).Scan(&alertAuto); err != nil && !db.IsNoRows(err) {
		return err
	}
	v := walletView{
		AlertAuto:  alertAuto != nil && *alertAuto && wl.AlertThreshold != nil,
		CashMicros: wl.Cash(), CashRefundableMicros: wl.CashRefundable, CashTransferredMicros: wl.CashTransferred,
		RefundableMicros: max(0, wl.CashRefundable), GiftMicros: wl.Gift, FrozenMicros: wl.Frozen, DebtMicros: wl.Debt(),
		AlertThresholdMicros: wl.AlertThreshold, RefundSettling: settling, RefundingMicros: refunding, OutflowFrozen: wl.OutflowFrozenAt != nil,
		EngineBudgetSynced: target == wl.EngineBudget, UpdatedAt: wl.UpdatedAt,
	}
	if v.LowBalanceModels, err = LowBalanceModels(ctx, h.d.DB, wl); err != nil {
		return err
	}
	var sellerStatus int16
	var holdDays int
	err = h.d.DB.QueryRow(ctx, `SELECT status, hold_days FROM seller_profiles WHERE user_id = $1`, uid).Scan(&sellerStatus, &holdDays)
	if err != nil && !db.IsNoRows(err) {
		return err
	}
	if err == nil && sellerStatus != enum.SellerNone && sellerStatus != enum.SellerReviewing && sellerStatus != enum.SellerRejected {
		inc, err := Income.Balances(ctx, h.d.DB, uid)
		if err != nil {
			return err
		}
		tr, err := TransferableFor(ctx, h.d, uid)
		if err != nil {
			return err
		}
		v.Income = &incomeView{IncomeBalances: inc, Transferable: tr, HoldDays: holdDays}
	}
	httpx.OK(w, UTC(v))
	return nil
}

// ---- GET /api/console/wallet/transactions ----

type txView struct {
	ID           string    `json:"id"`
	CreatedAt    time.Time `json:"created_at"`
	Book         string    `json:"book"`    // wallet 钱包 | income 卖出收入
	Account      string    `json:"account"` // 钱包：cash_refundable / cash_transferred / gift / frozen；卖出收入：pending / payable / …
	Type         string    `json:"type"`    // 钱包：enum.WalletTxType；卖出收入：enum.SellerLedgerType
	AmountMicros int64     `json:"amount_micros"`
	BalanceAfter int64     `json:"balance_after_micros"`
	RefType      string    `json:"ref_type"`
	RefNo        string    `json:"ref_no"`
	Remark       *string   `json:"remark"`
}

var refKinds = map[int16]ids.Kind{
	enum.RefIncomeTransfer: ids.IncomeTransfer, enum.RefAdjustment: ids.Adjustment, enum.RefDispute: ids.Dispute,
	enum.RefSettlementEntry: ids.SettlementEntry, enum.RefStatement: ids.Statement, enum.RefSettlementRequest: ids.SettlementRequest,
}

func refNo(refType int16, refID int64, no *string) string {
	if no != nil && *no != "" {
		return *no
	}
	switch refType {
	case enum.RefUsageBatch:
		return "UB" + ids.Encode(refID)
	case enum.RefPostBatch:
		return "PB" + ids.Encode(refID)
	}
	if k, ok := refKinds[refType]; ok {
		return ids.Format(k, refID)
	}
	return ids.Encode(refID)
}

func parseTimeQ(r *http.Request, key string) (*time.Time, error) {
	s := r.URL.Query().Get(key)
	if s == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		if d, err2 := time.ParseInLocation("2006-01-02", s, clock.Shanghai); err2 == nil {
			if key == "to" {
				d = d.Add(24 * time.Hour)
			}
			u := d.UTC()
			return &u, nil
		}
		return nil, httpx.BadRequest(key + " 必须是 RFC3339 时间或日期")
	}
	t = t.UTC()
	return &t, nil
}

// txFilter 是流水列表与导出共用的筛选（导出与列表同一套参数）。
type txFilter struct {
	from, to     *time.Time
	ledgers      []int16
	wType, sType *int16
	inclIncome   bool
}

func parseTxFilter(r *http.Request) (txFilter, error) {
	var f txFilter
	q := r.URL.Query()
	var err error
	if f.from, err = parseTimeQ(r, "from"); err != nil {
		return f, err
	}
	if f.to, err = parseTimeQ(r, "to"); err != nil {
		return f, err
	}
	// book：cash（充值余额）| gift | frozen | income（卖出收入）| wallet（买家端：充值、赠送、退款处理中，不含卖出收入）；为空时全部
	f.inclIncome = true
	switch q.Get("account") {
	case "":
		f.ledgers = []int16{1, 2, 3, 4}
	case "wallet":
		f.ledgers, f.inclIncome = []int16{1, 2, 3, 4}, false
	case "cash":
		f.ledgers, f.inclIncome = []int16{enum.LedgerCashRefundable, enum.LedgerCashTransferred}, false
	case "gift":
		f.ledgers, f.inclIncome = []int16{enum.LedgerGift}, false
	case "frozen":
		f.ledgers, f.inclIncome = []int16{enum.LedgerFrozen}, false
	case "income":
		f.ledgers = []int16{}
	default:
		return f, httpx.BadRequest("account 取 cash、gift、frozen、income、wallet")
	}
	if t := q.Get("type"); t != "" {
		if v, err := enum.ParseWalletTxType(t); err == nil {
			f.wType = &v
		} else if v, err := enum.ParseSellerLedgerType(t); err == nil {
			f.sType = &v
		} else {
			return f, httpx.BadRequest("type 不是已知的流水类型")
		}
		if f.wType != nil {
			f.inclIncome = false
		} else {
			f.ledgers = []int16{}
		}
	}
	return f, nil
}

// txUnionSQL 是钱包流水与卖出收入台账合并的 CTE（参数 $1–$7：uid、ledgers、wType、sType、from、to、inclIncome）。
const txUnionSQL = `
		WITH u AS (
		  SELECT t.id, t.created_at, 'wallet' AS book, t.ledger AS acct, t.type, t.amount, t.balance_after, t.ref_type, t.ref_id, t.remark,
		         CASE t.ref_type WHEN 2 THEN (SELECT order_no FROM recharge_orders o WHERE o.id = t.ref_id)
		                         WHEN 3 THEN COALESCE((SELECT refund_no FROM recharge_refunds f WHERE f.id = t.ref_id),
		                                             (SELECT refund_no FROM recharge_refunds f WHERE f.hold_ref_id = t.ref_id))
		                         WHEN 4 THEN (SELECT transfer_no FROM income_transfers i WHERE i.id = t.ref_id) END AS no
		    FROM wallet_transactions t
		   WHERE t.user_id = $1 AND t.ledger = ANY($2) AND ($3::smallint IS NULL OR t.type = $3)
		     AND ($5::timestamptz IS NULL OR t.created_at >= $5) AND ($6::timestamptz IS NULL OR t.created_at < $6)
		  UNION ALL
		  SELECT l.id, l.created_at, 'income', l.account, l.type, l.amount, l.balance_after, l.ref_type, l.ref_id, NULL,
		         CASE l.ref_type WHEN 4 THEN (SELECT transfer_no FROM income_transfers i WHERE i.id = l.ref_id) END
		    FROM seller_ledgers l
		   WHERE $7 AND l.seller_id = $1 AND l.account IN (1, 2) AND ($4::smallint IS NULL OR l.type = $4)
		     AND ($5::timestamptz IS NULL OR l.created_at >= $5) AND ($6::timestamptz IS NULL OR l.created_at < $6))`

func (f txFilter) args(uid int64) []any {
	return []any{uid, f.ledgers, f.wType, f.sType, f.from, f.to, f.inclIncome}
}

// scanTx 扫描 txUnionSQL 的一行（extra 接在末尾，如 count(*) OVER ()）。
func scanTx(row pgx.Row, extra ...any) (txView, error) {
	var v txView
	var id, refID int64
	var acct, typ, refType int16
	var no *string
	if err := row.Scan(append([]any{&id, &v.CreatedAt, &v.Book, &acct, &typ, &v.AmountMicros, &v.BalanceAfter, &refType, &refID, &v.Remark, &no}, extra...)...); err != nil {
		return v, err
	}
	if v.Book == "wallet" {
		v.ID = ids.Format(ids.WalletTx, id)
		v.Account = enum.WalletLedger(acct).Code()
		v.Type = enum.WalletTxType(typ).Code()
	} else {
		v.ID = ids.Format(ids.SellerLedger, id)
		v.Account = enum.SellerAccount(acct).Code()
		v.Type = enum.SellerLedgerType(typ).Code()
	}
	v.RefType = enum.RefType(refType).Code()
	v.RefNo = refNo(refType, refID, no)
	return v, nil
}

func (h *handlers) listTransactions(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	f, err := parseTxFilter(r)
	if err != nil {
		return err
	}
	rows, err := h.d.DB.Query(r.Context(), txUnionSQL+`
		SELECT id, created_at, book, acct, type, amount, balance_after, ref_type, ref_id, remark, no, count(*) OVER ()
		  FROM u ORDER BY created_at DESC, id DESC LIMIT $8 OFFSET $9`, append(f.args(uid), p.PageSize, p.Offset())...)
	if err != nil {
		return err
	}
	var total int64
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (txView, error) { return scanTx(row, &total) })
	if err != nil {
		return err
	}
	httpx.OK(w, UTC(httpx.NewList(items, total, p)))
	return nil
}

// ---- PUT /api/console/wallet/alert ----

func (h *handlers) putAlert(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	var body struct {
		AlertThresholdMicros *int64 `json:"alert_threshold_micros"`
	}
	if err := httpx.ReadJSON(w, r, &body, 0); err != nil {
		return err
	}
	if body.AlertThresholdMicros != nil && (*body.AlertThresholdMicros < 0 || *body.AlertThresholdMicros%10_000 != 0) {
		return httpx.BadRequest("预警线必须非负且到分")
	}
	ctx := r.Context()
	if err := Ensure(ctx, h.d.DB, uid); err != nil {
		return err
	}
	if _, err := h.d.DB.Exec(ctx, `UPDATE wallets SET alert_threshold = $2, alert_notified_at = NULL, alert_configured_at = now(), alert_auto = false WHERE user_id = $1`, uid, body.AlertThresholdMicros); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"alert_threshold_micros": body.AlertThresholdMicros})
	return nil
}

// ---- 收入转入 ----

type transferView struct {
	ID                    string              `json:"id"`
	TransferNo            string              `json:"transfer_no"`
	UserID                string              `json:"user_id"`
	Mode                  enum.TransferMode   `json:"mode"`
	StatementID           *string             `json:"statement_id"`
	AmountMicros          int64               `json:"amount_micros"`
	Status                enum.TransferStatus `json:"status"`
	AvailableBeforeMicros *int64              `json:"available_before_micros"`
	CashAfterMicros       *int64              `json:"cash_after_micros"`
	ReviewReason          *string             `json:"review_reason"`
	RejectReason          *string             `json:"reject_reason"`
	CreatedAt             time.Time           `json:"created_at"`
	CompletedAt           *time.Time          `json:"completed_at"`
	Auto                  bool                `json:"auto"` // 余额不足时自动转入
}

func viewTransfer(t *Transfer) transferView {
	v := transferView{ID: ids.Format(ids.IncomeTransfer, t.ID), TransferNo: t.TransferNo, UserID: ids.Format(ids.User, t.UserID),
		Mode: enum.TransferMode(t.Mode), AmountMicros: t.Amount, Status: enum.TransferStatus(t.Status), AvailableBeforeMicros: t.AvailableBefore,
		CashAfterMicros: t.BalanceAfter, ReviewReason: t.ReviewReason, RejectReason: t.RejectReason, CreatedAt: t.CreatedAt, CompletedAt: t.CompletedAt,
		Auto: t.Auto}
	if t.StatementID != nil {
		s := ids.Format(ids.Statement, *t.StatementID)
		v.StatementID = &s
	}
	return v
}

func (h *handlers) createTransfer(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	key, err := httpx.IdempotencyKey(r, true)
	if err != nil {
		return err
	}
	var body struct {
		Mode         enum.TransferMode `json:"mode"`
		AmountMicros int64             `json:"amount_micros"`
		StatementID  string            `json:"statement_id"`
	}
	if err := httpx.ReadJSON(w, r, &body, 0); err != nil {
		return err
	}
	req := TransferRequest{UserID: uid, Mode: int16(body.Mode), Amount: body.AmountMicros, IdempotencyKey: key}
	if body.Mode == enum.TransferMode(enum.TransferStatement) {
		sid, err := ids.Parse(ids.Statement, body.StatementID)
		if err != nil {
			return httpx.NotFound("对账单不存在")
		}
		req.StatementID = sid
		req.Amount = 0
	} else if body.Mode != enum.TransferMode(enum.TransferAnytime) {
		return httpx.BadRequest("mode 取 anytime 或 statement")
	}
	t, err := CreateTransfer(r.Context(), h.d, req)
	if err != nil {
		return err
	}
	httpx.OK(w, UTC(viewTransfer(t)))
	return nil
}

func (h *handlers) listTransfers(r *http.Request, userFilter *int64, status *int16) (httpx.List[transferView], error) {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return httpx.List[transferView]{}, err
	}
	rows, err := h.d.DB.Query(r.Context(), `SELECT `+transferCols+`, count(*) OVER () FROM income_transfers
		WHERE ($1::bigint IS NULL OR user_id = $1) AND ($2::smallint IS NULL OR status = $2)
		ORDER BY created_at DESC, id DESC LIMIT $3 OFFSET $4`, userFilter, status, p.PageSize, p.Offset())
	if err != nil {
		return httpx.List[transferView]{}, err
	}
	var total int64
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (transferView, error) {
		var t Transfer
		err := row.Scan(&t.ID, &t.TransferNo, &t.UserID, &t.Mode, &t.StatementID, &t.Amount, &t.Status, &t.IdempotencyKey,
			&t.SellerLedgerID, &t.WalletTxID, &t.ReviewerID, &t.AvailableBefore, &t.BalanceAfter, &t.ReviewReason, &t.RejectReason,
			&t.CreatedAt, &t.CompletedAt, &t.Auto, &total)
		return viewTransfer(&t), err
	})
	return httpx.NewList(items, total, p), err
}

func (h *handlers) listMyTransfers(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	l, err := h.listTransfers(r, &uid, nil)
	if err != nil {
		return err
	}
	httpx.OK(w, UTC(l))
	return nil
}

func parseStatusQ[T any](r *http.Request, parse func(string) (int16, error)) (*int16, error) {
	s := r.URL.Query().Get("status")
	if s == "" {
		return nil, nil
	}
	v, err := parse(s)
	if err != nil {
		return nil, httpx.BadRequest("status 取值不对")
	}
	return &v, nil
}

func parseUserQ(r *http.Request) (*int64, error) {
	s := r.URL.Query().Get("user_id")
	if s == "" {
		return nil, nil
	}
	v, err := ids.Parse(ids.User, s)
	if err != nil {
		return nil, httpx.BadRequest("user_id 格式不对")
	}
	return &v, nil
}

func (h *handlers) adminListTransfers(w http.ResponseWriter, r *http.Request) error {
	st, err := parseStatusQ[enum.TransferStatus](r, enum.ParseTransferStatus)
	if err != nil {
		return err
	}
	u, err := parseUserQ(r)
	if err != nil {
		return err
	}
	l, err := h.listTransfers(r, u, st)
	if err != nil {
		return err
	}
	httpx.OK(w, UTC(l))
	return nil
}

func (h *handlers) adminReviewTransfer(approve bool) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		id, err := httpx.PathID(r, "id", ids.IncomeTransfer)
		if err != nil {
			return err
		}
		var body struct {
			Reason string `json:"reason"`
		}
		if r.ContentLength != 0 {
			if err := httpx.ReadJSON(w, r, &body, 0); err != nil {
				return err
			}
		}
		t, err := ReviewTransfer(r.Context(), h.d, id, staffID(r), approve, strings.TrimSpace(body.Reason))
		if err != nil {
			return err
		}
		httpx.OK(w, UTC(viewTransfer(t)))
		return nil
	}
}

// ---- 调账 ----

type adjustmentView struct {
	ID           string            `json:"id"`
	TargetType   enum.AdjustTarget `json:"target_type"`
	TargetID     string            `json:"target_id"`
	Ledger       string            `json:"ledger"`
	AmountMicros int64             `json:"amount_micros"`
	Reason       string            `json:"reason"`
	ApplicantID  string            `json:"applicant_id"`
	ReviewerID   *string           `json:"reviewer_id"`
	// ApplicantName、ReviewerName 是后台账号显示名（display_name，未设时 username）
	ApplicantName *string             `json:"applicant_name"`
	ReviewerName  *string             `json:"reviewer_name"`
	Status        enum.ApprovalStatus `json:"status"`
	ReviewNote    *string             `json:"review_note"`
	CreatedAt     time.Time           `json:"created_at"`
	DecidedAt     *time.Time          `json:"decided_at"`
	VoucherKeys   []string            `json:"voucher_keys"` // 调账凭证（后台上传的文件对象键，预览走 /api/admin/files/{id}）
}

func viewAdjustment(a *Adjustment) adjustmentView {
	v := adjustmentView{ID: ids.Format(ids.Adjustment, a.ID), TargetType: enum.AdjustTarget(a.TargetType), TargetID: ids.Format(ids.User, a.TargetID),
		AmountMicros: a.Amount, Reason: a.Reason, ApplicantID: ids.Format(ids.Staff, a.ApplicantID), Status: enum.ApprovalStatus(a.Status),
		ReviewNote: a.ReviewNote, CreatedAt: a.CreatedAt, DecidedAt: a.DecidedAt, VoucherKeys: a.VoucherKeys}
	if v.VoucherKeys == nil {
		v.VoucherKeys = []string{}
	}
	if a.TargetType == enum.AdjustWallet {
		v.Ledger = enum.WalletLedger(a.Ledger).Code()
	} else {
		v.Ledger = enum.SellerAccount(a.Ledger).Code()
	}
	if a.ReviewerID != nil {
		s := ids.Format(ids.Staff, *a.ReviewerID)
		v.ReviewerID = &s
	}
	return v
}

// staffNameSQL 是后台账号显示名子查询（与 settlement.StaffNameSQL 同口径），col 要带表名或是参数。
func staffNameSQL(col string) string {
	return `(SELECT COALESCE(NULLIF(st.display_name, ''), st.username) FROM staff st WHERE st.id = ` + col + `)`
}

// withNames 给单条调账单视图补发起人、复核人显示名（查名失败只少名字）。
func (h *handlers) withNames(r *http.Request, a *Adjustment) adjustmentView {
	v := viewAdjustment(a)
	_ = h.d.DB.QueryRow(r.Context(), `SELECT `+staffNameSQL("$1::bigint")+`, `+staffNameSQL("$2::bigint"), a.ApplicantID, a.ReviewerID).
		Scan(&v.ApplicantName, &v.ReviewerName)
	return v
}

func (h *handlers) adminCreateAdjustment(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		TargetType   enum.AdjustTarget `json:"target_type"`
		TargetID     string            `json:"target_id"`
		Ledger       string            `json:"ledger"`
		AmountMicros int64             `json:"amount_micros"`
		Reason       string            `json:"reason"`
		VoucherKeys  []string          `json:"voucher_keys"` // 可选，0–3 个，POST /api/admin/files 返回的 key
	}
	if err := httpx.ReadJSON(w, r, &body, 0); err != nil {
		return err
	}
	uid, err := ids.Parse(ids.User, body.TargetID)
	if err != nil {
		return httpx.BadRequest("target_id 格式不对")
	}
	a := Adjustment{TargetType: int16(body.TargetType), TargetID: uid, Amount: body.AmountMicros, Reason: body.Reason, ApplicantID: staffID(r),
		VoucherKeys: body.VoucherKeys}
	var lerr error
	if a.TargetType == enum.AdjustWallet {
		a.Ledger, lerr = enum.ParseWalletLedger(body.Ledger)
	} else {
		a.Ledger, lerr = enum.ParseSellerAccount(body.Ledger)
	}
	if lerr != nil {
		return httpx.BadRequest("ledger 取值不对")
	}
	out, err := CreateAdjustment(r.Context(), h.d, a)
	if err != nil {
		return err
	}
	httpx.OK(w, UTC(h.withNames(r, out)))
	return nil
}

func (h *handlers) adminReviewAdjustment(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.Adjustment)
	if err != nil {
		return err
	}
	var body struct {
		Decision string `json:"decision"` // approve | reject
		Note     string `json:"note"`
	}
	if err := httpx.ReadJSON(w, r, &body, 0); err != nil {
		return err
	}
	if body.Decision != "approve" && body.Decision != "reject" {
		return httpx.BadRequest("decision 取 approve 或 reject")
	}
	if body.Decision == "reject" && strings.TrimSpace(body.Note) == "" {
		return httpx.BadRequest("驳回必须填写意见")
	}
	out, err := ReviewAdjustment(r.Context(), h.d, id, staffID(r), body.Decision == "approve", strings.TrimSpace(body.Note))
	if err != nil {
		return err
	}
	httpx.OK(w, UTC(h.withNames(r, out)))
	return nil
}

func (h *handlers) adminListAdjustments(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	st, err := parseStatusQ[enum.ApprovalStatus](r, enum.ParseApprovalStatus)
	if err != nil {
		return err
	}
	u, err := parseUserQ(r)
	if err != nil {
		return err
	}
	rows, err := h.d.DB.Query(r.Context(), `SELECT `+adjCols+`, count(*) OVER (), `+staffNameSQL("adjustments.applicant_id")+`, `+
		staffNameSQL("adjustments.reviewer_id")+` FROM adjustments
		WHERE ($1::smallint IS NULL OR status = $1) AND ($2::bigint IS NULL OR target_id = $2)
		ORDER BY created_at DESC, id DESC LIMIT $3 OFFSET $4`, st, u, p.PageSize, p.Offset())
	if err != nil {
		return err
	}
	var total int64
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (adjustmentView, error) {
		var a Adjustment
		var an, rn *string
		err := row.Scan(&a.ID, &a.TargetType, &a.TargetID, &a.Ledger, &a.Amount, &a.Reason, &a.ApplicantID, &a.ReviewerID, &a.Status,
			&a.ReviewNote, &a.CreatedAt, &a.DecidedAt, &a.VoucherKeys, &total, &an, &rn)
		v := viewAdjustment(&a)
		v.ApplicantName, v.ReviewerName = an, rn
		return v, err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, UTC(httpx.NewList(items, total, p)))
	return nil
}
