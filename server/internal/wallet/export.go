package wallet

import (
	"context"
	"net/http"
	"strconv"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/csvx"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 资金流水 CSV 导出（报销、对账）。
// GET /api/console/wallet/transactions/export：筛选参数与 GET /api/console/wallet/transactions 相同（account、type、from、to），不分页。
// 先 count(*)，超过 10 万行返回 400；否则按时间倒序流式写出（UTF-8 带 BOM）。金额按元保留 6 位（流水是微元原值，不舍入）。

// txTypeLabel 与前端 views/user/Wallet/helpers.ts TX_TYPE_LABEL 同口径（调账在 CSV 里分出调增、调减，便于对账）。
var txTypeLabel = map[string]string{
	"recharge": "充值", "consume": "消费", "refund": "退款", "gift": "赠送", "income_transfer": "收入转入",
	"adjust_up": "调账（调增）", "adjust_down": "调账（调减）", "freeze": "退款冻结", "unfreeze": "退款解冻",
	"dispute_return": "争议退款", "void_return": "关联交易退回",
	"deal_posting": "卖出入账", "release": "观察期届满转可用", "transfer": "转入余额", "request_hold": "结算申请占用",
	"request_release": "结算申请退回", "payout": "结算打款", "reversal": "冲正", "compensation": "补偿",
	"deposit_in": "保证金转入", "deposit_out": "保证金退回", "adjustment": "调账",
}

// TxAccountLabel 是「科目」中文（与前端 accountLabel 同口径）。
func TxAccountLabel(book, account string) string {
	if book == "income" {
		switch account {
		case "pending":
			return "卖出收入·待结算"
		case "payable":
			return "卖出收入·可用"
		}
		return "卖出收入"
	}
	switch account {
	case "cash_refundable":
		return "充值余额"
	case "cash_transferred":
		return "充值余额·收入转入"
	case "gift":
		return "赠送余额"
	case "frozen":
		return "退款处理中"
	}
	return account
}

var txCSVHeader = []string{"流水号", "时间", "科目", "类型", "金额（元）", "变动后余额（元）", "关联单号", "备注"}

func (h *handlers) exportTransactions(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	f, err := parseTxFilter(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var n int64
	if err := h.d.DB.QueryRow(ctx, txUnionSQL+` SELECT count(*) FROM u`, f.args(uid)...).Scan(&n); err != nil {
		return err
	}
	if err := csvx.CheckCap(n); err != nil {
		return err
	}
	rows, err := h.d.DB.Query(ctx, txUnionSQL+`
		SELECT id, created_at, book, acct, type, amount, balance_after, ref_type, ref_id, remark, no
		  FROM u ORDER BY created_at DESC, id DESC LIMIT `+strconv.Itoa(csvx.MaxRows), f.args(uid)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	stamp := csvx.FileStamp(h.d.Clock.Now())
	cw := csvx.Start(w, "wallet-transactions-"+stamp+".csv", "资金流水_"+stamp+".csv", txCSVHeader)
	for rows.Next() {
		v, err := scanTx(rows)
		if err != nil {
			cw.Fail()
			return nil
		}
		typ := txTypeLabel[v.Type]
		if typ == "" {
			typ = v.Type
		}
		if err := cw.Row(v.ID, csvx.Time(v.CreatedAt), TxAccountLabel(v.Book, v.Account), typ,
			csvx.Yuan(v.AmountMicros, 6), csvx.Yuan(v.BalanceAfter, 6), csvx.Text(v.RefNo), csvx.TextP(v.Remark)); err != nil {
			return nil
		}
	}
	if rows.Err() != nil {
		cw.Fail()
		return nil
	}
	_ = cw.Close()
	return nil
}

// ---- 管理端：某用户的资金流水导出 ----
//
// GET /api/admin/users/{id}/wallet-transactions/export?account=&type=&from=&to=：筛选与买家端资金流水相同（钱包流水与卖出收入台账合并），
// 管理端没有全站流水列表，按用户导出（用户详情抽屉「钱包」一节）。角色同调账、收入转入审核（财务、超管；运营只看金额量级，不能导出）。
// 先 count(*)（超 10 万行 400），再写审计 wallet_transaction.export（用户、筛选、预计行数），审计写不进去就不导出；
// 写完再记 wallet_transaction.export_done（实际行数、是否完整）。资金流水只按账号记，不分项目（充值、退款不属于任何项目）。

func (h *handlers) adminExportUserTransactions(w http.ResponseWriter, r *http.Request) error {
	uid, err := httpx.PathID(r, "id", ids.User)
	if err != nil {
		return err
	}
	f, err := parseTxFilter(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var exists bool
	if err := h.d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, uid).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return httpx.NotFound("用户不存在")
	}
	var n int64
	if err := h.d.DB.QueryRow(ctx, txUnionSQL+` SELECT count(*) FROM u`, f.args(uid)...).Scan(&n); err != nil {
		return err
	}
	if err := csvx.CheckCap(n); err != nil {
		return err
	}
	filters := map[string]any{}
	for k, v := range r.URL.Query() {
		if len(v) > 0 && v[0] != "" {
			filters[k] = v[0]
		}
	}
	uidText := ids.Format(ids.User, uid)
	if err := audit.Write(ctx, h.d.DB, audit.Entry{Action: "wallet_transaction.export", ObjectType: "user", ObjectID: uidText,
		After: map[string]any{"filters": filters, "expected_rows": n}}); err != nil {
		return err
	}
	rows, err := h.d.DB.Query(ctx, txUnionSQL+`
		SELECT id, created_at, book, acct, type, amount, balance_after, ref_type, ref_id, remark, no
		  FROM u ORDER BY created_at DESC, id DESC LIMIT `+strconv.Itoa(csvx.MaxRows), f.args(uid)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	stamp := csvx.FileStamp(h.d.Clock.Now())
	cw := csvx.Start(w, "admin-wallet-transactions-"+uidText+"-"+stamp+".csv", "资金流水_"+uidText+"_"+stamp+".csv", txCSVHeader)
	complete := true
	for rows.Next() {
		v, err := scanTx(rows)
		if err != nil {
			complete = false
			cw.Fail()
			break
		}
		typ := txTypeLabel[v.Type]
		if typ == "" {
			typ = v.Type
		}
		if err := cw.Row(v.ID, csvx.Time(v.CreatedAt), TxAccountLabel(v.Book, v.Account), typ,
			csvx.Yuan(v.AmountMicros, 6), csvx.Yuan(v.BalanceAfter, 6), csvx.Text(v.RefNo), csvx.TextP(v.Remark)); err != nil {
			complete = false
			break
		}
	}
	if complete && rows.Err() != nil {
		complete = false
		cw.Fail()
	}
	_ = cw.Close()
	_ = audit.Write(context.WithoutCancel(ctx), h.d.DB, audit.Entry{Action: "wallet_transaction.export_done", ObjectType: "user", ObjectID: uidText,
		After: map[string]any{"rows": cw.Rows(), "complete": complete}})
	return nil
}
