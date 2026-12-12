// Package bankfile 是银行文件导入导出。
//
//	接口（财务、超管）：
//	  GET  /api/admin/bank-files/payables                  待付款（结算申请 APPROVED、平台采购的预付 / 结清应付 / 退还保证金），带能否导出与原因
//	  GET  /api/admin/bank-files/exports；POST /api/admin/bank-files/exports {items:[{source,id}] | all:true}  生成网银批量代发文件
//	  GET  /api/admin/bank-files/exports/{id}/file         下载（写审计；文件含收款账号全号，保留 bank_export_retention_hours 小时）
//	  POST /api/admin/bank-files/exports/{id}/cancel       作废（单子可重新导出）
//	  GET  /api/admin/bank-files/imports?kind=receipt|statement；POST /api/admin/bank-files/imports（multipart：file、kind）
//	  GET  /api/admin/bank-files/imports/{id}；POST …/{id}/submit {row_ids?}（核对后一次提交）；POST …/{id}/void
//	  GET  /api/admin/bank-files/rows?state=unmatched|late|matched；POST /api/admin/bank-files/rows/{id}/handle {action, note}
//	  GET  /api/admin/bank-files/formats；GET /api/admin/bank-files/samples/{name}（内置样例文件）
//	表：bank_export_batches、bank_export_items、bank_imports、bank_import_rows（迁移 20261118000001）
//	任务：bankfile.render（worker 每 10 秒：解密账号写代发文件）、bankfile.purge（每小时：清空过了保留期的代发文件）
//
// 本包只做文件与配对，登记一律调各业务包原有的接口（settlement.MarkPaid / MarkFailed、procurement.RegisterFromBank / FailFromBank、
// payment.SubmitOfflineFromBank），双人复核、阈值、风险拦截都在那边，不在这里绕开。不直连银行、不对外付款。
package bankfile

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/payment"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/platform/storage"
	"speedtoken/server/internal/procurement"
	"speedtoken/server/internal/settlement"
)

// Service 是银行文件模块。
type Service struct {
	DB        *pgxpool.Pool
	Settings  *settings.Store
	Clock     clock.Clock
	Log       *slog.Logger
	Hasher    *crypto.Hasher
	Decrypter crypto.Decrypter // 只有 worker 有：生成代发文件时解密收款账号
	Storage   storage.Store    // api：存导入的原文件
	Settle    *settlement.Service
	Proc      *procurement.Service
	Pay       *payment.Service
}

// New 从 app.Deps 构造。
func New(d *app.Deps) *Service {
	s := &Service{DB: d.DB, Settings: d.Settings, Clock: d.Clock, Log: d.Log, Hasher: d.Hasher, Decrypter: d.Decrypter, Storage: d.Storage,
		Settle: settlement.New(d), Proc: procurement.New(d), Pay: payment.New(d)}
	if s.Clock == nil {
		s.Clock = clock.Real{}
	}
	if s.Log == nil {
		s.Log = slog.Default()
	}
	if s.Settings == nil && d.DB != nil {
		s.Settings = settings.New(d.DB)
	}
	return s
}

func (s *Service) now() time.Time { return s.Clock.Now().UTC() }

// MaxFileBytes 是导入文件的大小上限。
const MaxFileBytes = 5 << 20

// Register 注册接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	s := New(d)
	h := httpx.Handle
	r.Admin("GET /api/admin/bank-files/payables", app.Finance, h(s.handlePayables))
	r.Admin("GET /api/admin/bank-files/exports", app.Finance, h(s.handleExports))
	r.Admin("POST /api/admin/bank-files/exports", app.Finance, h(s.handleCreateExport))
	r.Admin("GET /api/admin/bank-files/exports/{id}/file", app.Finance, h(s.handleDownload))
	r.Admin("POST /api/admin/bank-files/exports/{id}/cancel", app.Finance, h(s.handleCancelExport))
	r.Admin("GET /api/admin/bank-files/imports", app.Finance, h(s.handleImports))
	r.Admin("POST /api/admin/bank-files/imports", app.Finance, h(s.handleUpload))
	r.Admin("GET /api/admin/bank-files/imports/{id}", app.Finance, h(s.handleImport))
	r.Admin("POST /api/admin/bank-files/imports/{id}/submit", app.Finance, h(s.handleSubmit))
	r.Admin("POST /api/admin/bank-files/imports/{id}/void", app.Finance, h(s.handleVoid))
	r.Admin("GET /api/admin/bank-files/rows", app.Finance, h(s.handleRows))
	r.Admin("POST /api/admin/bank-files/rows/{id}/handle", app.Finance, h(s.handleRow))
	r.Admin("GET /api/admin/bank-files/formats", app.Finance, h(s.handleFormats))
	r.Admin("GET /api/admin/bank-files/samples/{name}", app.Finance, h(s.handleSample))
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job {
	s := New(d)
	return []app.Job{
		{Name: "bankfile.render", Proc: app.ProcWorker, Every: 10 * time.Second,
			Doc: "D59 Z14：给「生成中」的网银代发批次解密收款账号、核对尾号与待付款状态、写出 CSV（带笔数与合计）",
			Run: func(ctx context.Context) error { _, err := s.RunRender(ctx); return err }},
		{Name: "bankfile.purge", Proc: app.ProcWorker, Every: time.Hour,
			Doc: "D59 Z14：清空过了 bank_export_retention_hours（24）小时的代发文件内容（含收款账号全号，不长期保存）",
			Run: func(ctx context.Context) error { _, err := s.RunPurge(ctx); return err }},
	}
}

// SyncHandlers 本模块不碰引擎。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }

func staffOf(r *http.Request) (int64, int16, error) {
	ss := auth.StaffSession(r.Context())
	if ss == nil {
		return 0, 0, httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	return ss.SubjectID, ss.Role, nil
}

// ---- DTO ----

// BatchDTO 是一个代发批次。
type BatchDTO struct {
	ID            string     `json:"id"`
	BatchNo       string     `json:"batch_no"`
	Status        string     `json:"status"` // generating / ready / canceled / failed
	ItemCount     int        `json:"item_count"`
	TotalMicros   int64      `json:"total_micros"`
	FormatName    string     `json:"format_name"`
	CreatedBy     *string    `json:"created_by_name"`
	CreatedAt     time.Time  `json:"created_at"`
	ReadyAt       *time.Time `json:"ready_at"`
	Error         *string    `json:"error"`
	Downloadable  bool       `json:"downloadable"`
	PurgedAt      *time.Time `json:"purged_at"`
	DownloadCount int        `json:"download_count"`
	CancelReason  *string    `json:"cancel_reason"`
	// 已下载批次的作废申请：要另一名财务或超管确认后才作废
	CancelRequestedBy     *string     `json:"cancel_requested_by_name"`
	CancelRequestedByID   *string     `json:"cancel_requested_by"`
	CancelRequestedAt     *time.Time  `json:"cancel_requested_at"`
	CancelRequestReason   *string     `json:"cancel_request_reason"`
	CancelNeedsTwoPersons bool        `json:"cancel_needs_two_persons"`
	SHA256                *string     `json:"sha256"`
	Paid                  int         `json:"paid_count"` // 批次里已登记付款的笔数
	Items                 []BatchItem `json:"items,omitempty"`
}

// BatchItem 是批次里的一笔。
type BatchItem struct {
	Seq         int    `json:"seq"`
	Source      string `json:"source"`
	SourceID    string `json:"source_id"`
	RefNo       string `json:"ref_no"`
	Amount      int64  `json:"amount_micros"`
	PayeeName   string `json:"payee_name"`
	BankName    string `json:"bank_name"`
	AccountTail string `json:"account_no_tail"`
	Active      bool   `json:"active"`
}

func staffName(col string) string {
	return `(SELECT COALESCE(NULLIF(st.display_name, ''), st.username) FROM staff st WHERE st.id = ` + col + `)`
}

var batchCols = `b.id, b.batch_no, b.status, b.item_count, b.total_amount, b.format_name, b.created_at, b.ready_at, b.error,
	b.content IS NOT NULL, b.purged_at, b.download_count, b.cancel_reason, b.content_sha256,
	b.cancel_requested_by, b.cancel_requested_at, b.cancel_request_reason, ` + staffName("b.cancel_requested_by") + `,
	(b.status = 2 AND b.download_count > 0 AND ` + unpaidActiveSQL("b.id") + ` > 0)`

func scanBatch(row interface{ Scan(...any) error }) (*BatchDTO, int64, error) {
	var x BatchDTO
	var id int64
	var st int16
	var has bool
	var reqBy *int64
	if err := row.Scan(&id, &x.BatchNo, &st, &x.ItemCount, &x.TotalMicros, &x.FormatName, &x.CreatedAt, &x.ReadyAt, &x.Error, &has, &x.PurgedAt,
		&x.DownloadCount, &x.CancelReason, &x.SHA256, &reqBy, &x.CancelRequestedAt, &x.CancelRequestReason, &x.CancelRequestedBy, &x.CancelNeedsTwoPersons,
		&x.CreatedBy, &x.Paid); err != nil {
		return nil, 0, err
	}
	if reqBy != nil {
		v := ids.Format(ids.Staff, *reqBy)
		x.CancelRequestedByID = &v
	}
	x.ID, x.Status, x.Downloadable = ids.Format(ids.BankExport, id), batchCodes[st], st == BatchReady && has
	return &x, id, nil
}

// unpaidActiveSQL 是批次里还在有效批次中、还没登记付款的笔数（还可能被付两次的；作废要不要两人按它判断）。
func unpaidActiveSQL(batch string) string {
	return `(SELECT count(*) FROM bank_export_items i WHERE i.batch_id = ` + batch + ` AND i.active AND NOT (
		(i.source_type = 1 AND EXISTS (SELECT 1 FROM settlement_requests r WHERE r.id = i.source_id AND r.status = 4))
		OR (i.source_type = 2 AND EXISTS (SELECT 1 FROM po_payments x WHERE x.id = i.source_id AND x.status IN (3, 4)))))`
}

func paidCountSQL() string {
	return `(SELECT count(*) FROM bank_export_items i WHERE i.batch_id = b.id AND (
		(i.source_type = 1 AND EXISTS (SELECT 1 FROM settlement_requests r WHERE r.id = i.source_id AND r.status = 4))
		OR (i.source_type = 2 AND EXISTS (SELECT 1 FROM po_payments x WHERE x.id = i.source_id AND x.status IN (3, 4)))))`
}

func (s *Service) batchDTO(ctx context.Context, q db.Querier, id int64) (*BatchDTO, error) {
	x, _, err := scanBatch(q.QueryRow(ctx, `SELECT `+batchCols+`, `+staffName("b.created_by")+`, `+paidCountSQL()+` FROM bank_export_batches b WHERE b.id = $1`, id))
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("代发批次不存在")
	}
	if err != nil {
		return nil, err
	}
	items, err := loadItems(ctx, q, id)
	if err != nil {
		return nil, err
	}
	for _, it := range items {
		sid := ids.Format(ids.SettlementRequest, it.srcID)
		if it.srcType == SourcePOPayment {
			sid = ids.Format(ids.POPayment, it.srcID)
		}
		x.Items = append(x.Items, BatchItem{Seq: it.seq, Source: sourceCodes[it.srcType], SourceID: sid, RefNo: it.ref, Amount: it.amount,
			PayeeName: it.holder, BankName: it.bank, AccountTail: it.tail, Active: it.active})
	}
	return x, nil
}

// ImportDTO 是一份导入。
type ImportDTO struct {
	ID            string         `json:"id"`
	ImportNo      string         `json:"import_no"`
	Kind          string         `json:"kind"` // receipt / statement
	FileName      string         `json:"file_name"`
	FormatName    string         `json:"format_name"`
	RowCount      int            `json:"row_count"`
	TotalMicros   int64          `json:"total_micros"`
	DeclaredCount *int           `json:"declared_count"`
	DeclaredTotal *int64         `json:"declared_total_micros"`
	Status        string         `json:"status"` // pending / submitted / voided
	UploadedBy    *string        `json:"uploaded_by_name"`
	SubmittedBy   *string        `json:"submitted_by_name"`
	SubmittedAt   *time.Time     `json:"submitted_at"`
	CreatedAt     time.Time      `json:"created_at"`
	Counts        map[string]int `json:"counts"` // 各状态的行数
	Batches       []BatchCheck   `json:"batches,omitempty"`
	Rows          []RowDTO       `json:"rows,omitempty"`
	uploadedByID  int64
}

// BatchCheck 是回单里配上的行与对应代发批次的笔数、金额核对。
type BatchCheck struct {
	BatchNo      string `json:"batch_no"`
	BatchCount   int    `json:"batch_count"`
	BatchTotal   int64  `json:"batch_total_micros"`
	MatchedCount int    `json:"matched_count"`
	MatchedTotal int64  `json:"matched_total_micros"`
	Complete     bool   `json:"complete"`
}

// RowDTO 是导入文件里的一行。
type RowDTO struct {
	ID          string     `json:"id"`
	ImportID    string     `json:"import_id"`
	ImportNo    string     `json:"import_no"`
	Kind        string     `json:"kind"`
	Line        int        `json:"line"`
	Serial      string     `json:"serial"`
	Date        *string    `json:"date"`
	Amount      int64      `json:"amount_micros"`
	AccountTail string     `json:"account_no_tail"`
	CounterName string     `json:"counter_name"`
	Memo        string     `json:"memo"`
	ResultOK    bool       `json:"result_ok"`
	FailReason  *string    `json:"fail_reason"`
	RefType     *string    `json:"ref_type"`
	RefID       *string    `json:"ref_id"`
	RefNo       *string    `json:"ref_no"`
	State       string     `json:"state"`
	Reason      *string    `json:"reason"`
	Error       *string    `json:"error"`
	HandleNote  *string    `json:"handle_note"`
	HandledAt   *time.Time `json:"handled_at"`
	CreatedAt   time.Time  `json:"created_at"`
	// BlocksManual：收款账号全号或户名确实不符，这张单子在原页面也登记不了已付；只有超管能标不处理
	BlocksManual bool `json:"blocks_manual"`
}

func rowDTO(x *row) RowDTO {
	d := RowDTO{ID: ids.Format(ids.BankRow, x.ID), ImportID: ids.Format(ids.BankImport, x.ImportID), ImportNo: x.ImportNo, Kind: kindCodes[x.Kind],
		Line: x.Line, Serial: x.Serial, Amount: x.Amount, AccountTail: x.Tail, CounterName: x.Name, Memo: x.Memo, ResultOK: x.OK,
		FailReason: x.FailReason, RefType: x.RefType, RefNo: x.RefNo, State: rowCodes[x.State], Reason: x.Reason, Error: x.Error,
		HandleNote: x.HandleNote, HandledAt: x.HandledAt, CreatedAt: x.CreatedAt, BlocksManual: x.BlocksManual}
	if x.Date != nil {
		v := x.Date.Format(time.DateOnly)
		d.Date = &v
	}
	if x.RefID != nil && x.RefType != nil {
		k := map[string]ids.Kind{"settlement_request": ids.SettlementRequest, "po_payment": ids.POPayment, "recharge_order": ids.RechargeOrder}[*x.RefType]
		v := ids.Format(k, *x.RefID)
		if *x.RefType == "recharge_order" && x.RefNo != nil {
			v = *x.RefNo // 充值订单对外用订单号
		}
		d.RefID = &v
	}
	return d
}

var importStatus = map[int16]string{1: "pending", 2: "submitted", 3: "voided"}

const importCols = `i.id, i.import_no, i.kind, i.file_name, i.format_name, i.row_count, i.total_amount, i.declared_count, i.declared_total, i.status,
	i.uploaded_by, i.submitted_at, i.created_at`

func scanImport(row interface{ Scan(...any) error }) (*ImportDTO, int64, error) {
	var x ImportDTO
	var id int64
	var kind, st int16
	if err := row.Scan(&id, &x.ImportNo, &kind, &x.FileName, &x.FormatName, &x.RowCount, &x.TotalMicros, &x.DeclaredCount, &x.DeclaredTotal, &st,
		&x.uploadedByID, &x.SubmittedAt, &x.CreatedAt, &x.UploadedBy, &x.SubmittedBy); err != nil {
		return nil, 0, err
	}
	x.ID, x.Kind, x.Status = ids.Format(ids.BankImport, id), kindCodes[kind], importStatus[st]
	return &x, id, nil
}

func (s *Service) importDTO(ctx context.Context, id int64, withRows bool) (*ImportDTO, error) {
	x, _, err := scanImport(s.DB.QueryRow(ctx, `SELECT `+importCols+`, `+staffName("i.uploaded_by")+`, `+staffName("i.submitted_by")+` FROM bank_imports i WHERE i.id = $1`, id))
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("导入记录不存在")
	}
	if err != nil {
		return nil, err
	}
	if err := s.fillCounts(ctx, x, id); err != nil {
		return nil, err
	}
	if !withRows {
		return x, nil
	}
	rows, err := s.loadRows(ctx, s.DB, "r.import_id = $1", id)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		x.Rows = append(x.Rows, rowDTO(r))
	}
	// 回单：配上的行按代发批次核对笔数与金额
	bs, err := s.DB.Query(ctx, `SELECT b.batch_no, b.item_count, b.total_amount, count(r.id), COALESCE(sum(r.amount), 0)::bigint
		FROM bank_import_rows r
		JOIN bank_export_items it ON it.source_id = r.ref_id AND it.source_type = CASE r.ref_type WHEN 'settlement_request' THEN 1 ELSE 2 END
		JOIN bank_export_batches b ON b.id = it.batch_id AND b.status <> 3
		WHERE r.import_id = $1 AND r.kind = 1 AND r.state IN (1, 5) GROUP BY b.batch_no, b.item_count, b.total_amount ORDER BY b.batch_no`, id)
	if err != nil {
		return nil, err
	}
	defer bs.Close()
	for bs.Next() {
		var c BatchCheck
		if err := bs.Scan(&c.BatchNo, &c.BatchCount, &c.BatchTotal, &c.MatchedCount, &c.MatchedTotal); err != nil {
			return nil, err
		}
		c.Complete = c.BatchCount == c.MatchedCount && c.BatchTotal == c.MatchedTotal
		x.Batches = append(x.Batches, c)
	}
	return x, bs.Err()
}

func (s *Service) fillCounts(ctx context.Context, x *ImportDTO, id int64) error {
	rs, err := s.DB.Query(ctx, `SELECT state, count(*) FROM bank_import_rows WHERE import_id = $1 GROUP BY state`, id)
	if err != nil {
		return err
	}
	defer rs.Close()
	x.Counts = map[string]int{}
	for rs.Next() {
		var st int16
		var n int
		if err := rs.Scan(&st, &n); err != nil {
			return err
		}
		x.Counts[rowCodes[st]] = n
	}
	return rs.Err()
}

// ---- handlers ----

func (s *Service) handlePayables(w http.ResponseWriter, r *http.Request) error {
	list, err := s.payables(r.Context(), s.DB, nil, nil, true)
	if err != nil {
		return err
	}
	var total, exportable int64
	n := 0
	for _, p := range list {
		total += p.Amount
		if p.Exportable {
			exportable += p.Amount
			n++
		}
	}
	if list == nil {
		list = []*Payable{}
	}
	httpx.OK(w, map[string]any{"items": list, "total_micros": total, "exportable_count": n, "exportable_micros": exportable})
	return nil
}

func (s *Service) handleExports(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM bank_export_batches`).Scan(&total); err != nil {
		return err
	}
	rows, err := s.DB.Query(ctx, `SELECT `+batchCols+`, `+staffName("b.created_by")+`, `+paidCountSQL()+` FROM bank_export_batches b
		ORDER BY b.created_at DESC, b.id DESC LIMIT $1 OFFSET $2`, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []BatchDTO{}
	for rows.Next() {
		x, _, err := scanBatch(rows)
		if err != nil {
			return err
		}
		out = append(out, *x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(out, total, pg))
	return nil
}

func (s *Service) handleCreateExport(w http.ResponseWriter, r *http.Request) error {
	sid, _, err := staffOf(r)
	if err != nil {
		return err
	}
	var b struct {
		Items   []ExportItem `json:"items"`
		All     bool         `json:"all"`
		AckPrev bool         `json:"ack_prev_downloaded"` // 已在网银核对：曾在已下载、后来作废的批次里的单子没付过
	}
	if err := httpx.ReadJSON(w, r, &b, 64<<10); err != nil {
		return err
	}
	out, err := s.CreateExport(r.Context(), sid, b.Items, b.All, b.AckPrev)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, out)
	return nil
}

func (s *Service) handleDownload(w http.ResponseWriter, r *http.Request) error {
	sid, _, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.BankExport)
	if err != nil {
		return err
	}
	if r.URL.Query().Get("meta") == "1" {
		x, err := s.batchDTO(r.Context(), s.DB, id)
		if err != nil {
			return err
		}
		httpx.OK(w, x)
		return nil
	}
	name, data, err := s.Download(r.Context(), sid, id)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name))
	w.Header().Set("Cache-Control", "no-store")
	_, err = w.Write(data)
	crypto.Zero(data)
	return err
}

func (s *Service) handleCancelExport(w http.ResponseWriter, r *http.Request) error {
	sid, _, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.BankExport)
	if err != nil {
		return err
	}
	var b struct {
		Reason string `json:"reason"`
	}
	if err := httpx.ReadJSON(w, r, &b, 8<<10); err != nil {
		return err
	}
	out, err := s.CancelExport(r.Context(), sid, id, b.Reason)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

func parseKind(v string) (int16, error) {
	switch v {
	case "receipt":
		return KindReceipt, nil
	case "statement":
		return KindStatement, nil
	}
	return 0, httpx.BadRequest("kind 取 receipt（回单 / 代发结果）或 statement（网银流水）")
}

func (s *Service) handleImports(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	where, args := "true", []any{}
	if v := r.URL.Query().Get("kind"); v != "" {
		k, err := parseKind(v)
		if err != nil {
			return err
		}
		where, args = "i.kind = $1", append(args, k)
	}
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM bank_imports i WHERE `+where, args...).Scan(&total); err != nil {
		return err
	}
	n := len(args)
	args = append(args, pg.PageSize, pg.Offset())
	rows, err := s.DB.Query(ctx, `SELECT `+importCols+`, `+staffName("i.uploaded_by")+`, `+staffName("i.submitted_by")+` FROM bank_imports i WHERE `+where+
		` ORDER BY i.created_at DESC, i.id DESC LIMIT $`+itoa(n+1)+` OFFSET $`+itoa(n+2), args...)
	if err != nil {
		return err
	}
	var list []*ImportDTO
	var idsList []int64
	for rows.Next() {
		x, id, err := scanImport(rows)
		if err != nil {
			rows.Close()
			return err
		}
		list = append(list, x)
		idsList = append(idsList, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	out := []ImportDTO{}
	for i, x := range list {
		if err := s.fillCounts(ctx, x, idsList[i]); err != nil {
			return err
		}
		out = append(out, *x)
	}
	httpx.OK(w, httpx.NewList(out, total, pg))
	return nil
}

func itoa(n int) string { return strconv.Itoa(n) }

func (s *Service) handleUpload(w http.ResponseWriter, r *http.Request) error {
	sid, _, err := staffOf(r)
	if err != nil {
		return err
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxFileBytes+256<<10)
	if err := r.ParseMultipartForm(2 << 20); err != nil {
		return httpx.BadRequest("请用 multipart/form-data 上传，字段 file、kind（文件不超过 5 MB）")
	}
	defer func() { _ = r.MultipartForm.RemoveAll() }()
	kind, err := parseKind(r.FormValue("kind"))
	if err != nil {
		return err
	}
	fh := r.MultipartForm.File["file"]
	if len(fh) != 1 {
		return httpx.BadRequest("一次导入一个文件（字段 file）")
	}
	if fh[0].Size > MaxFileBytes {
		return httpx.E(httpx.CodeRequestTooLarge, "文件不能超过 5 MB")
	}
	f, err := fh[0].Open()
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if err != nil {
		return err
	}
	out, err := s.Import(r.Context(), sid, kind, fh[0].Filename, data)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, out)
	return nil
}

func (s *Service) handleImport(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.BankImport)
	if err != nil {
		return err
	}
	out, err := s.importDTO(r.Context(), id, true)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

func (s *Service) handleSubmit(w http.ResponseWriter, r *http.Request) error {
	sid, role, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.BankImport)
	if err != nil {
		return err
	}
	var b struct {
		RowIDs []string `json:"row_ids"`
	}
	if r.ContentLength != 0 {
		if err := httpx.ReadJSON(w, r, &b, 64<<10); err != nil {
			return err
		}
	}
	var rowIDs []int64
	for _, v := range b.RowIDs {
		x, err := ids.Parse(ids.BankRow, v)
		if err != nil {
			return httpx.BadRequest("行 ID 格式不对：" + v)
		}
		rowIDs = append(rowIDs, x)
	}
	res, err := s.Submit(r.Context(), sid, role, id, rowIDs)
	if err != nil {
		return err
	}
	httpx.OK(w, res)
	return nil
}

func (s *Service) handleVoid(w http.ResponseWriter, r *http.Request) error {
	sid, _, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.BankImport)
	if err != nil {
		return err
	}
	if err := s.VoidImport(r.Context(), sid, id); err != nil {
		return err
	}
	out, err := s.importDTO(r.Context(), id, false)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

var stateQuery = map[string][]int16{"unmatched": {RowUnmatched, RowMismatch}, "late": {RowLate}, "matched": {RowMatched}, "entry_created": {RowEntry}}

func (s *Service) handleRows(w http.ResponseWriter, r *http.Request) error {
	sts, ok := stateQuery[r.URL.Query().Get("state")]
	if !ok {
		return httpx.BadRequest("state 取 unmatched、late、matched 或 entry_created")
	}
	list, err := s.loadRows(r.Context(), s.DB, "r.state = ANY($1) AND i.status <> 3", sts)
	if err != nil {
		return err
	}
	out := []RowDTO{}
	for _, x := range list {
		out = append(out, rowDTO(x))
	}
	httpx.OK(w, map[string]any{"items": out, "total": len(out)})
	return nil
}

func (s *Service) handleRow(w http.ResponseWriter, r *http.Request) error {
	sid, role, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.BankRow)
	if err != nil {
		return err
	}
	var b struct {
		Action string `json:"action"`
		Note   string `json:"note"`
	}
	if err := httpx.ReadJSON(w, r, &b, 8<<10); err != nil {
		return err
	}
	if err := s.HandleRow(r.Context(), sid, role, id, b.Action, b.Note); err != nil {
		return err
	}
	list, err := s.loadRows(r.Context(), s.DB, "r.id = $1", id)
	if err != nil || len(list) == 0 {
		return err
	}
	httpx.OK(w, rowDTO(list[0]))
	return nil
}

func (s *Service) handleFormats(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	httpx.OK(w, map[string]any{
		"payout":    LoadExportFormat(ctx, s.Settings),
		"receipt":   LoadImportFormat(ctx, s.Settings, KindReceipt),
		"statement": LoadImportFormat(ctx, s.Settings, KindStatement),
		"samples": []map[string]string{
			{"name": "receipt.csv", "label": "回单 / 代发结果样例", "url": "/api/admin/bank-files/samples/receipt.csv"},
			{"name": "statement.csv", "label": "网银流水样例", "url": "/api/admin/bank-files/samples/statement.csv"},
		},
		"setting_keys":    []string{keyFormatPayout, keyFormatReceipt, keyFormatStatement},
		"retention_hours": s.retentionHours(ctx),
	})
	return nil
}

func (s *Service) retentionHours(ctx context.Context) int64 {
	if s.Settings != nil {
		if v, err := s.Settings.Int64(ctx, "bank_export_retention_hours"); err == nil && v >= 1 {
			return v
		}
	}
	return 24
}

func (s *Service) handleSample(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("name")
	if name != "receipt.csv" && name != "statement.csv" {
		return httpx.NotFound("样例文件不存在")
	}
	b, err := samplesFS.ReadFile("samples/" + name)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename="+name)
	_, err = w.Write(b)
	return err
}
