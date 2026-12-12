package bankfile

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/bankfile/guard"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/procurement"
	"speedtoken/server/internal/settlement"
)

// 网银批量代发文件：
//
//	财务在「待付款」里勾选（或全选）结算申请、平台采购付款批次（预付、结清应付、退还保证金）→ 生成批次（生成中）；
//	worker 解密收款账号、逐笔核对尾号、算账号哈希、再查一遍还在待付款，写出 CSV（末尾「合计」行写笔数与金额）→ 可下载。
//	api 进程解不开账号，所以文件由 worker 生成；生产 worker 没有对象存储，文件内容暂存数据库，bank_export_retention_hours（24）小时后清空。
//	同一张单子同时只能在一个有效批次里（作废批次后才能重新导出），防止同一笔付两次。下载写审计。
//	系统不直连银行、不对外付款：财务拿文件到网银上传、由网银里的复核流程放款（二清风险，docs/01、05）。

// 来源类型（bank_export_items.source_type）。
const (
	SourceSettlement int16 = 1
	SourcePOPayment  int16 = 2
)

var sourceCodes = map[int16]string{SourceSettlement: "settlement_request", SourcePOPayment: "po_payment"}

// 批次状态。
const (
	BatchGenerating int16 = 1
	BatchReady      int16 = 2
	BatchCanceled   int16 = 3
	BatchFailed     int16 = 4
)

var batchCodes = map[int16]string{BatchGenerating: "generating", BatchReady: "ready", BatchCanceled: "canceled", BatchFailed: "failed"}

// Payable 是一笔可以进代发文件的待付款。
type Payable struct {
	Source      string  `json:"source"` // settlement_request / po_payment
	ID          string  `json:"id"`
	RefNo       string  `json:"ref_no"` // 写进「用途」的单号
	Label       string  `json:"label"`
	Amount      int64   `json:"amount_micros"`
	PayeeName   string  `json:"payee_name"`
	BankName    string  `json:"bank_name"`
	AccountTail string  `json:"account_no_tail"`
	AccountKind string  `json:"account_kind"`
	Exportable  bool    `json:"exportable"`
	Blocked     *string `json:"blocked_reason"`
	InBatch     *string `json:"in_batch"` // 已在哪个有效批次里
	// PrevDownloaded：这笔曾在一个已下载、后来作废的批次里，之后没有付款失败的登记。
	// 那个文件可能已经交给网银，重新导出前必须在网银核对没付过，创建批次时要带 ack_prev_downloaded。
	PrevDownloaded *string `json:"prev_downloaded_batch"`
	SystemAudit    bool    `json:"system_reviewed"` // 系统初审通过的结算申请（付款页标「系统初审」）
	srcType        int16
	srcID          int64
	payoutID       int64
	kind           int16
	stateBlock     *string // 单子本身不能付的原因（不含「已在批次里」）
}

var outKindLabels = map[int16]string{enum.POPayPrepay: "采购预付", enum.POPayPayableSettle: "采购结清应付", enum.POPayDepositRefund: "退还履约保证金"}

func (s *Service) payables(ctx context.Context, q db.Querier, settleIDs, poIDs []int64, all bool) ([]*Payable, error) {
	var out []*Payable
	if all || len(settleIDs) > 0 {
		where, args := "r.status = $1", []any{enum.SettleApproved}
		if !all {
			where, args = "r.id = ANY($1)", []any{settleIDs}
		}
		list, err := settlement.LoadBankRequests(ctx, q, where, args...)
		if err != nil {
			return nil, err
		}
		for _, b := range list {
			p := &Payable{Source: "settlement_request", ID: ids.Format(ids.SettlementRequest, b.ID), RefNo: b.No, Label: "卖家结算款",
				Amount: b.Amount, PayeeName: b.Holder, BankName: b.Bank, AccountTail: b.AccountTail, AccountKind: enum.PayoutAccountKind(b.AccountKind).Code(),
				SystemAudit: b.AutoApproved, srcType: SourceSettlement, srcID: b.ID, payoutID: b.PayoutAccountID, kind: b.AccountKind}
			switch {
			case b.Status != enum.SettleApproved:
				p.block("结算申请不在待付款状态")
			case b.PayoutAccountID == 0 || len(b.AccountEnc) == 0:
				p.block("结算申请里没有收款账户快照")
			}
			out = append(out, p)
		}
	}
	if all || len(poIDs) > 0 {
		where, args := "x.kind = ANY($1) AND x.status IN ($2, $3)", []any{procurement.BankOutKinds, enum.POPayDue, enum.POPayFailed}
		if !all {
			where, args = "x.id = ANY($1)", []any{poIDs}
		}
		list, err := procurement.LoadBankPayments(ctx, q, where, args...)
		if err != nil {
			return nil, err
		}
		for _, b := range list {
			p := &Payable{Source: "po_payment", ID: ids.Format(ids.POPayment, b.ID), RefNo: b.Ref, Label: outKindLabels[b.Kind],
				Amount: b.Amount, PayeeName: b.Holder, BankName: b.Bank, AccountTail: b.AccountTail, AccountKind: enum.PayoutAccountKind(b.AccountKind).Code(),
				srcType: SourcePOPayment, srcID: b.ID, kind: b.AccountKind}
			if b.PayoutAccountID != nil {
				p.payoutID = *b.PayoutAccountID
			}
			switch {
			case !b.Outgoing():
				p.block("这是供应商付给平台的批次，不进代发文件")
			case b.Blocked != "":
				p.block(b.Blocked)
			}
			out = append(out, p)
		}
	}
	// 已在有效批次里的
	for _, p := range out {
		p.stateBlock = p.Blocked
		var no *string
		if err := q.QueryRow(ctx, `SELECT b.batch_no FROM bank_export_items i JOIN bank_export_batches b ON b.id = i.batch_id
			WHERE i.source_type = $1 AND i.source_id = $2 AND i.active`, p.srcType, p.srcID).Scan(&no); err != nil && !db.IsNoRows(err) {
			return nil, err
		}
		if no != nil {
			p.InBatch = no
			if p.Blocked == nil {
				p.block("已在代发批次 " + *no + " 里（作废该批次后才能重新导出）")
			}
		}
		var prev *string
		if err := q.QueryRow(ctx, `SELECT b.batch_no FROM bank_export_items i JOIN bank_export_batches b ON b.id = i.batch_id
			WHERE i.source_type = $1 AND i.source_id = $2 AND i.canceled_after_download ORDER BY i.created_at DESC LIMIT 1`, p.srcType, p.srcID).Scan(&prev); err != nil && !db.IsNoRows(err) {
			return nil, err
		}
		p.PrevDownloaded = prev
		p.Exportable = p.Blocked == nil
	}
	return out, nil
}

func (p *Payable) block(why string) {
	if p.Blocked == nil {
		p.Blocked = &why
	}
}

// ExportItem 是创建批次时选中的一笔。
type ExportItem struct {
	Source string `json:"source"`
	ID     string `json:"id"`
}

// CreateExport 生成一个代发批次（生成中，等 worker 写文件）。all = 全部可导出的待付款。
// ackPrev = 财务确认「曾在已下载、后来作废的批次里」的单子已在网银核对没付过；没确认时：
// 勾选导出的直接拦下并列出；全选导出的跳过这些单子。
func (s *Service) CreateExport(ctx context.Context, staffID int64, items []ExportItem, all, ackPrev bool) (*BatchDTO, error) {
	var settleIDs, poIDs []int64
	if !all {
		if len(items) == 0 || len(items) > 500 {
			return nil, httpx.BadRequest("一次选 1～500 笔")
		}
		for _, it := range items {
			switch it.Source {
			case "settlement_request":
				id, err := ids.Parse(ids.SettlementRequest, it.ID)
				if err != nil {
					return nil, httpx.BadRequest("结算申请 ID 格式不对：" + it.ID)
				}
				settleIDs = append(settleIDs, id)
			case "po_payment":
				id, err := ids.Parse(ids.POPayment, it.ID)
				if err != nil {
					return nil, httpx.BadRequest("付款批次 ID 格式不对：" + it.ID)
				}
				poIDs = append(poIDs, id)
			default:
				return nil, httpx.BadRequest("source 取 settlement_request 或 po_payment")
			}
		}
	}
	f := LoadExportFormat(ctx, s.Settings)
	var out *BatchDTO
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		list, err := s.payables(ctx, tx, settleIDs, poIDs, all)
		if err != nil {
			return err
		}
		var pick []*Payable
		var bad, prev []string
		var acked []map[string]any
		for _, p := range list {
			switch {
			case !p.Exportable:
				if !all {
					bad = append(bad, p.RefNo+"："+*p.Blocked)
				}
			case p.PrevDownloaded != nil && !ackPrev:
				if !all {
					prev = append(prev, p.RefNo+"（批次 "+*p.PrevDownloaded+"）")
				}
			default:
				if p.PrevDownloaded != nil {
					acked = append(acked, map[string]any{"ref_no": p.RefNo, "prev_batch": *p.PrevDownloaded})
				}
				pick = append(pick, p)
			}
		}
		if len(bad) == 0 && len(prev) > 0 {
			return httpx.Conflict("这些单子曾在已下载、后来作废的代发批次里，文件可能已经交给网银：" + strings.Join(prev, "；") +
				"。请先在网银核对这几笔没有付过，再勾选「已在网银核对没付过」重新导出")
		}
		if !all && len(list) != len(settleIDs)+len(poIDs) {
			return httpx.BadRequest("有单子不存在")
		}
		if len(bad) > 0 {
			return httpx.Conflict("这些单子不能导出：" + strings.Join(bad, "；"))
		}
		if len(pick) == 0 {
			return httpx.Conflict("没有可以导出的待付款")
		}
		var total int64
		for _, p := range pick {
			total += p.Amount
		}
		bid, now := ids.New(), s.now()
		no := ids.NewNo("BX")
		if _, err := tx.Exec(ctx, `INSERT INTO bank_export_batches (id, batch_no, status, item_count, total_amount, format_name, created_by, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, bid, no, BatchGenerating, len(pick), total, f.Name, staffID, now); err != nil {
			return err
		}
		for i, p := range pick {
			_, err := tx.Exec(ctx, `INSERT INTO bank_export_items (id, batch_id, seq, source_type, source_id, ref_no, amount, holder_name, bank_name,
				account_kind, account_tail, payout_account_id, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
				ids.New(), bid, i+1, p.srcType, p.srcID, p.RefNo, p.Amount, p.PayeeName, p.BankName, p.kind, p.AccountTail, p.payoutID, now)
			if db.IsUniqueViolation(err, "bank_export_items_active_uq") {
				return httpx.Conflict(p.RefNo + " 刚被另一个批次导出了，请刷新")
			}
			if err != nil {
				return err
			}
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "bank_export.create", ObjectType: "bank_export", ObjectID: ids.Format(ids.BankExport, bid),
			After: map[string]any{"batch_no": no, "item_count": len(pick), "total_micros": total, "format": f.Name, "ack_prev_downloaded": acked}}); err != nil {
			return err
		}
		out, err = s.batchDTO(ctx, tx, bid)
		return err
	})
	return out, err
}

// RunRender 是任务 bankfile.render（worker）：给「生成中」的批次解密账号、核对、写文件。
func (s *Service) RunRender(ctx context.Context) (int, error) {
	if s.Decrypter == nil {
		return 0, nil // 只在 worker 跑
	}
	rows, err := s.DB.Query(ctx, `SELECT id FROM bank_export_batches WHERE status = $1 ORDER BY created_at LIMIT 20`, BatchGenerating)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range list {
		if err := s.renderOne(ctx, id); err != nil {
			s.Log.Warn("bankfile.render", "batch", id, "err", err)
			continue
		}
		n++
	}
	return n, nil
}

func (s *Service) renderOne(ctx context.Context, id int64) error {
	f := LoadExportFormat(ctx, s.Settings)
	return db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var st int16
		if err := tx.QueryRow(ctx, `SELECT status FROM bank_export_batches WHERE id = $1 FOR UPDATE`, id).Scan(&st); err != nil {
			return err
		}
		if st != BatchGenerating {
			return nil
		}
		fail := func(msg string) error {
			_, err := tx.Exec(ctx, `UPDATE bank_export_batches SET status = $2, error = $3 WHERE id = $1`, id, BatchFailed, msg)
			if err == nil {
				_, err = tx.Exec(ctx, `UPDATE bank_export_items SET active = false WHERE batch_id = $1`, id)
			}
			return err
		}
		items, err := loadItems(ctx, tx, id)
		if err != nil {
			return err
		}
		var settleIDs, poIDs []int64
		for _, it := range items {
			if it.srcType == SourceSettlement {
				settleIDs = append(settleIDs, it.srcID)
			} else {
				poIDs = append(poIDs, it.srcID)
			}
		}
		// 再查一遍：还在待付款（导出到生成之间付掉、退回审核的不能进文件）
		cur, err := s.payables(ctx, tx, settleIDs, poIDs, false)
		if err != nil {
			return err
		}
		curBy := map[string]*Payable{}
		for _, p := range cur {
			curBy[fmt.Sprintf("%d:%d", p.srcType, p.srcID)] = p
		}
		reqs := map[int64]*settlement.BankRequest{}
		if len(settleIDs) > 0 {
			list, err := settlement.LoadBankRequests(ctx, tx, "r.id = ANY($1)", settleIDs)
			if err != nil {
				return err
			}
			for _, r := range list {
				reqs[r.ID] = r
			}
		}
		var lines []ExportLine
		for _, it := range items {
			p := curBy[fmt.Sprintf("%d:%d", it.srcType, it.srcID)]
			if p == nil || p.Amount != it.amount || p.AccountTail != it.tail {
				return fail(fmt.Sprintf("第 %d 笔（%s）的金额或收款账户已变，请作废后重新导出", it.seq, it.ref))
			}
			if p.stateBlock != nil {
				return fail(fmt.Sprintf("第 %d 笔（%s）已不能付款：%s", it.seq, it.ref, *p.stateBlock))
			}
			var enc []byte
			if it.srcType == SourceSettlement {
				r := reqs[it.srcID]
				if r == nil || r.Status != enum.SettleApproved {
					return fail(fmt.Sprintf("第 %d 笔（%s）已不在待付款状态", it.seq, it.ref))
				}
				enc = r.AccountEnc
			} else if err := tx.QueryRow(ctx, `SELECT account_no_enc FROM payout_accounts WHERE id = $1`, it.payoutID).Scan(&enc); err != nil {
				return err
			}
			no, err := s.openAccount(ctx, enc, it.payoutID)
			if err != nil {
				return fail(fmt.Sprintf("第 %d 笔（%s）收款账号解不开，请作废后重新导出", it.seq, it.ref))
			}
			if crypto.Tail(no, 4) != it.tail {
				return fail(fmt.Sprintf("第 %d 笔（%s）收款账号尾号与记录不一致", it.seq, it.ref))
			}
			if _, err := tx.Exec(ctx, `UPDATE bank_export_items SET account_hash = $2 WHERE id = $1`, it.id, s.Hasher.Hash(settlement.HashKindAccountNo, no)); err != nil {
				return err
			}
			kind := "对私"
			if it.kind == enum.AccountCorporate {
				kind = "对公"
			}
			lines = append(lines, ExportLine{Seq: it.seq, Name: it.holder, Account: no, Bank: it.bank, Kind: kind, Amount: it.amount, Memo: it.ref})
		}
		data, err := Render(f, lines)
		for i := range lines {
			lines[i].Account = ""
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE bank_export_batches SET status = $2, content = $3, content_sha256 = $4, ready_at = $5, format_name = $6 WHERE id = $1`,
			id, BatchReady, data, sha256Hex(data), s.now(), f.Name)
		crypto.Zero(data)
		return err
	})
}

func (s *Service) openAccount(ctx context.Context, enc []byte, payoutID int64) (string, error) {
	sealed, err := crypto.Unpack(enc)
	if err != nil {
		return "", err
	}
	b, err := s.Decrypter.OpenFor(ctx, crypto.PurposeAccountNo, sealed, settlement.AccountAAD(payoutID))
	if err != nil {
		return "", err
	}
	no := NormAccount(string(b))
	crypto.Zero(b)
	return no, nil
}

type itemRow struct {
	id, srcID, payoutID, amount int64
	seq                         int
	srcType, kind               int16
	ref, holder, bank, tail     string
	hash                        *string
	active                      bool
}

func loadItems(ctx context.Context, q db.Querier, batchID int64) ([]itemRow, error) {
	rows, err := q.Query(ctx, `SELECT id, seq, source_type, source_id, ref_no, amount, holder_name, bank_name, account_kind, account_tail, payout_account_id,
		account_hash, active FROM bank_export_items WHERE batch_id = $1 ORDER BY seq`, batchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []itemRow
	for rows.Next() {
		var x itemRow
		if err := rows.Scan(&x.id, &x.seq, &x.srcType, &x.srcID, &x.ref, &x.amount, &x.holder, &x.bank, &x.kind, &x.tail, &x.payoutID, &x.hash, &x.active); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// Download 返回可下载批次的文件内容（写审计）。
func (s *Service) Download(ctx context.Context, staffID, id int64) (name string, data []byte, err error) {
	err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var st int16
		var no string
		var purged *time.Time
		if err := tx.QueryRow(ctx, `SELECT status, batch_no, content, purged_at FROM bank_export_batches WHERE id = $1 FOR UPDATE`, id).Scan(&st, &no, &data, &purged); err != nil {
			if db.IsNoRows(err) {
				return httpx.NotFound("代发批次不存在")
			}
			return err
		}
		switch {
		case st == BatchGenerating:
			return httpx.Conflict("文件还在生成，请稍等几秒再下载")
		case st != BatchReady:
			return httpx.Conflict("批次已作废或生成失败，不能下载")
		case purged != nil || len(data) == 0:
			return httpx.Conflict("文件已过保留期被清空（含收款账号全号，不长期保存）。这个批次已经下载过：如果已经在网银提交，等银行出代发结果后导入回单即可，" +
				"不要作废重导；确实没提交、要重新导出的，作废需要另一名财务或超管确认")
		}
		name = no + ".csv"
		if _, err := tx.Exec(ctx, `UPDATE bank_export_batches SET download_count = download_count + 1, last_downloaded_at = $2 WHERE id = $1`, id, s.now()); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "bank_export.download", ObjectType: "bank_export", ObjectID: ids.Format(ids.BankExport, id),
			After: map[string]any{"batch_no": no, "sha256": sha256Hex(data), "staff_id": ids.Format(ids.Staff, staffID)}})
	})
	return
}

// CancelExport 作废批次（还没在网银提交、要改单子或文件丢了时）：批次里的单子可以重新导出。
//
// 审查修正：已下载、批次里还有没登记付款的单子时，一个人作废不了——第一人提出作废（写原因，批次照旧），
// 另一名财务或超管再点作废才生效（确认人不能是提出人）。没下载过、生成失败、或单子都已登记付款 / 失败的，一人即可作废。
// 下载后被作废时还在批次里的单子记 canceled_after_download，重新导出要确认已在网银核对没付过。
func (s *Service) CancelExport(ctx context.Context, staffID, id int64, reason string) (*BatchDTO, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, httpx.BadRequest("请写作废原因（例如：还没在网银提交、文件丢了要重导）")
	}
	var out *BatchDTO
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var st int16
		var downloads, active int
		var reqBy *int64
		var reqReason *string
		if err := tx.QueryRow(ctx, `SELECT status, download_count, cancel_requested_by, cancel_request_reason,
			`+unpaidActiveSQL("b.id")+` FROM bank_export_batches b WHERE id = $1 FOR UPDATE`,
			id).Scan(&st, &downloads, &reqBy, &reqReason, &active); err != nil {
			if db.IsNoRows(err) {
				return httpx.NotFound("代发批次不存在")
			}
			return err
		}
		if st == BatchCanceled {
			return httpx.Conflict("批次已作废")
		}
		oid := ids.Format(ids.BankExport, id)
		twoPerson := st == BatchReady && downloads > 0 && active > 0
		// 单管理员模式：已下载批次也由提出人一步作废（没有待确认的作废申请时），审计记 single_admin
		singleAdmin := false
		if twoPerson && reqBy == nil && approval.SingleAdmin(ctx, tx) {
			twoPerson, singleAdmin = false, true
		}
		if twoPerson && reqBy == nil {
			if _, err := tx.Exec(ctx, `UPDATE bank_export_batches SET cancel_requested_by = $2, cancel_requested_at = $3, cancel_request_reason = $4 WHERE id = $1`,
				id, staffID, s.now(), reason); err != nil {
				return err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Action: "bank_export.cancel_request", ObjectType: "bank_export", ObjectID: oid,
				After: map[string]any{"reason": reason, "download_count": downloads, "active_items": active}}); err != nil {
				return err
			}
			var err error
			out, err = s.batchDTO(ctx, tx, id)
			return err
		}
		if twoPerson && *reqBy == staffID {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "这个批次已经下载过，作废要另一名财务或超管确认（确认人不能是提出作废的人）"),
				"bank_export.cancel_confirm", "bank_export", oid); err != nil {
				return err
			}
			singleAdmin = true
		}
		final := reason
		if twoPerson {
			final = deref(reqReason) + "（确认人：" + reason + "）"
		}
		if _, err := tx.Exec(ctx, `UPDATE bank_export_batches SET status = $2, content = NULL, canceled_by = $3, canceled_at = $4, cancel_reason = $5 WHERE id = $1`,
			id, BatchCanceled, staffID, s.now(), final); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE bank_export_items SET active = false, canceled_after_download = $2 WHERE batch_id = $1 AND active`, id, downloads > 0); err != nil {
			return err
		}
		after := map[string]any{"status": "canceled", "reason": final, "download_count": downloads}
		if singleAdmin {
			after["single_admin"] = true
		}
		if twoPerson {
			after["requested_by"], after["confirmed_by"] = ids.Format(ids.Staff, *reqBy), ids.Format(ids.Staff, staffID)
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "bank_export.cancel", ObjectType: "bank_export", ObjectID: oid,
			Before: map[string]any{"status": batchCodes[st]}, After: after}); err != nil {
			return err
		}
		var err error
		out, err = s.batchDTO(ctx, tx, id)
		return err
	})
	return out, err
}

// RunPurge 是任务 bankfile.purge：清空过了保留期的代发文件内容。
func (s *Service) RunPurge(ctx context.Context) (int, error) {
	hours := int64(24)
	if s.Settings != nil {
		if v, err := s.Settings.Int64(ctx, "bank_export_retention_hours"); err == nil && v >= 1 && v <= 24*30 {
			hours = v
		}
	}
	tag, err := s.DB.Exec(ctx, `UPDATE bank_export_batches SET content = NULL, purged_at = $1 WHERE content IS NOT NULL AND status = $2 AND ready_at < $3`,
		s.now(), BatchReady, s.now().Add(-time.Duration(hours)*time.Hour))
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// deactivateSource 把一张单子从有效批次里拿出来（付款失败、要重新导出时）。
func deactivateSource(ctx context.Context, q db.Querier, srcType int16, srcID int64) error {
	return guard.Deactivate(ctx, q, srcType, srcID)
}

// exportedHash 返回这张单子最近一次导出时 worker 算的账号哈希（没导出过返回空）。
func exportedHash(ctx context.Context, q db.Querier, srcType int16, srcID int64) (string, error) {
	var h *string
	err := q.QueryRow(ctx, `SELECT account_hash FROM bank_export_items WHERE source_type = $1 AND source_id = $2 AND account_hash IS NOT NULL
		ORDER BY active DESC, created_at DESC LIMIT 1`, srcType, srcID).Scan(&h)
	if db.IsNoRows(err) || h == nil {
		return "", nil
	}
	return *h, err
}
