// Package billing 是用量入账：收回调、定时对账、幂等、计量交叉校验、扣款、生成结算明细。
//
// 本包负责：
//
//	接口（「我的买入」「我的卖出」、「运营总览」「用户管理」）：
//	  POST /internal/litellm/usage（本机 LiteLLM 配置实际回调的路径），校验共享密钥头 x-st-callback-secret；落库失败返回 5xx
//	       （旧文档路径 /internal/engine/usage 已弃用，不再注册）
//	  GET  /api/console/buy/logs、/api/console/buy/logs/{request_id}
//	  GET  /api/console/buy/logs/export（用量明细 CSV 导出）
//	  GET  /api/console/buy/lookup?request_id=（按请求 ID 查原因：用量记录 → 网关拒绝日志）、GET /api/console/buy/rejections（近 7 天鉴权阶段被拒）
//	  GET  /api/console/sell/logs（不含买家身份和内容）
//	  GET  /api/admin/logs（全局调用日志元数据）
//	  GET  /api/admin/logs/export（同一套筛选的 CSV 导出，先写审计 usage_log.export）
//	  GET  /api/admin/reconcile；POST /api/admin/reconcile/{id}/resolve（{id} = 对账差异 reconcile_diffs，rcd_…）
//	表：usage_events_raw、usage_ingest_keys、usage_records、reconcile_runs；本模块迁移新增 usage_pending、reconcile_diffs；
//	  入账时写 settlement_entries（deal、probe、自买兜底的冲正）、platform_ledgers、listing_stats_5m 累加、wallet 扣款（wallet.Book，同一事务）
//	任务：billing.ingest（处理回调事件与待补录）、billing.reconcile_incremental（按 litellm_call_id 读 SpendLogs 补录与比对）、
//	  billing.reconcile_daily（北京时间 03:00 后执行前一日）、billing.cleanup（usage_events_raw 7 天、usage_ingest_keys ≥ 67 天）
//	给网关的入口：Service.SubmitMeters（gateway.meter_flush 调用；入账的权威来源）
//
// 回调载荷带 messages、response 正文，接收时立即丢弃，只存白名单字段；
// SpendLogs 会静默丢行，计量权威是网关的 request_meters 与网关读到的 usage，SpendLogs 只作交叉核对。
// 金额计算一律 money.Cost / money.Split；引擎成本用 money.FromEngine 只算 drift。
package billing

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/billing/buyerbill"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/settlement"
	"speedtoken/server/internal/wallet"
)

// DiffKind 是对账差异 ID 的前缀（rcd_…）。
const DiffKind ids.Kind = "rcd"

// New 从 app.Deps 构造计费服务（gateway 用它调用 SubmitMeters）。
func New(d *app.Deps) *Service {
	s := &Service{DB: d.DB, Redis: d.Redis, Settings: d.Settings, Clock: d.Clock, Log: d.Log, SyncThreshold: wallet.DefaultSyncThreshold,
		Settle: settlement.New(d)}
	if s.Clock == nil {
		s.Clock = clock.Real{}
	}
	if d.SpendLogs != nil {
		s.Spend = d.SpendLogs
	}
	// 同时入账的买家组数（压测调参用；默认 4，见 verify/loadtest-report.md）
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("ST_BILLING_INGEST_PARALLEL"))); err == nil && v > 0 {
		s.Parallel = v
	}
	if d.Config != nil {
		if d.Config.GatewayTMax > 0 {
			// 增量窗口 = T_MAX + 落库退避 30 秒 + 余量，默认 600 + 30 + 270 = 15 分钟
			s.Window = d.Config.GatewayTMax + 5*time.Minute
		}
		if d.Config.BudgetSyncThreshold > 0 {
			s.SyncThreshold = d.Config.BudgetSyncThreshold
		}
	}
	return s
}

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	s := New(d)

	r.InternalSecret("POST /internal/litellm/usage", httpx.Handle(s.handleUsageCallback))

	r.Console("GET /api/console/buy/logs", httpx.Handle(s.handleBuyerLogs))
	r.Console("GET /api/console/buy/logs/{request_id}", httpx.Handle(s.handleBuyerLogDetail))
	r.Console("GET /api/console/buy/logs/export", httpx.Handle(s.handleBuyerLogsExport)) // 用量明细 CSV 导出
	r.Console("GET /api/console/buy/lookup", httpx.Handle(s.handleBuyerLookup))          // 按请求 ID 查原因
	r.Console("GET /api/console/buy/rejections", httpx.Handle(s.handleBuyerRejections))  // 近 7 天 Key 不可用被拒
	r.Console("GET /api/console/sell/logs", httpx.Handle(s.handleSellerLogs))

	r.Admin("GET /api/admin/logs", app.OperatorFinance, httpx.Handle(s.handleAdminLogs))
	r.Admin("GET /api/admin/logs/export", app.OperatorFinance, httpx.Handle(s.handleAdminLogsExport)) // 全局调用日志 CSV 导出（先写审计）
	r.Admin("GET /api/admin/reconcile", app.OperatorFinance, httpx.Handle(s.handleReconcileList))
	r.Admin("POST /api/admin/reconcile/{id}/resolve", app.Finance, httpx.Handle(s.handleResolve))

	buyerbill.Register(mux, d) // 买家月度账单与开票（只读用量与钱包流水，不进入账热路径）
}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job {
	s := New(d)
	var mu sync.Mutex
	var lastPending, lastProbe, lastTidy time.Time
	every := func(last *time.Time, d time.Duration) bool {
		mu.Lock()
		defer mu.Unlock()
		if time.Since(*last) < d {
			return false
		}
		*last = time.Now()
		return true
	}
	return append([]app.Job{
		{Name: "billing.ingest", Proc: app.ProcWorker, Every: time.Second,
			Doc: "入账：读 request_meters（网关记录，权威）、处理回调事件与待补录、探针结算；幂等、计量交叉校验、扣款、结算明细（4.3、9.2、5.4）",
			Run: func(ctx context.Context) error {
				// 有积压时一轮连续读几批（每批 1000 行），不必等下一秒
				for i := 0; i < 10; i++ {
					n, err := s.PollMeters(ctx, 1000)
					if err != nil {
						return err
					}
					if n < 1000 {
						break
					}
				}
				if every(&lastPending, 15*time.Second) {
					if _, err := s.ProcessPending(ctx, 500); err != nil {
						return err
					}
				}
				if every(&lastProbe, 30*time.Second) {
					if _, err := s.PollProbes(ctx, 500); err != nil {
						return err
					}
				}
				if every(&lastTidy, 10*time.Minute) {
					if _, err := s.TidyMeters(ctx); err != nil {
						return err
					}
				}
				return nil
			}},
		{Name: "billing.callbacks", Proc: app.ProcWorker, Every: time.Second,
			Doc: "处理引擎用量回调：已入账的比对、待补录的补录、超过宽限仍无网关记录的按回调补录（4.3、9.2）。与网关记录入账分开跑，互不拖慢",
			Run: func(ctx context.Context) error {
				for i := 0; i < 10; i++ {
					n, err := s.ProcessEvents(ctx, 500)
					if err != nil || n < 500 {
						return err
					}
				}
				return nil
			}},
		{Name: "billing.reconcile_incremental", Proc: app.ProcWorker, Every: time.Minute, Doc: "读 SpendLogs 按 litellm_call_id 补录与比对（9.4）",
			Run: func(ctx context.Context) error { _, err := s.ReconcileIncremental(ctx); return err }},
		{Name: "billing.reconcile_daily", Proc: app.ProcWorker, Every: 10 * time.Minute, Doc: "日对账：北京时间 03:00 后执行前一自然日 + 当日前 15 分钟（9.4）",
			Run: func(ctx context.Context) error { _, err := s.ReconcileDaily(ctx, false); return err }},
		{Name: "billing.diff_autoclose", Proc: app.ProcWorker, Every: 5 * time.Minute,
			Doc: "Z27 对账差异：之后已补录入账的自动关闭；单条金额差 ≤ 1 分且 token 差 ≤ 1 的容差关闭；当天容差关闭合计超 1 元其余转人工（D57，D84 内置）",
			Run: func(ctx context.Context) error {
				res, err := s.AutoCloseDiffs(ctx)
				if res != (DiffAutoResult{}) {
					s.log().Info("billing.diff_autoclose", "result", res)
				}
				return err
			}},
		{Name: "billing.cleanup", Proc: app.ProcWorker, Every: 24 * time.Hour, Doc: "清理 usage_events_raw（7 天）、usage_ingest_keys（≥ 67 天）",
			Run: s.Cleanup},
	}, buyerbill.Jobs(d)...)
}

// SyncHandlers 返回本模块负责的引擎同步任务处理函数。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }

// ---- POST /internal/litellm/usage ----

func (s *Service) handleUsageCallback(w http.ResponseWriter, r *http.Request) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, engine.MaxUsagePushBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return httpx.E(httpx.CodeRequestTooLarge, "回调载荷过大")
		}
		return httpx.Wrap(httpx.CodeInternal, "读取回调载荷失败", err)
	}
	evs, err := engine.ParseUsagePush(body)
	body = nil //nolint:ineffassign // 正文在解码时已丢弃，原始字节尽快释放
	if err != nil {
		return httpx.Wrap(httpx.CodeInvalidRequest, "回调载荷格式不对", err)
	}
	if err := s.StoreCallback(r.Context(), evs); err != nil {
		// 落库失败一律 5xx（引擎只对 5xx 重试）
		return httpx.Wrap(httpx.CodeUnavailable, "回调落库失败", err)
	}
	httpx.OK(w, map[string]int{"accepted": len(evs)})
	return nil
}

// ---- 对账结果与差异 ----

var diffKindCodes = map[int16]string{1: "token_mismatch", 2: "amount_mismatch", 3: "unpriced", 4: "listing_sum"}
var diffStatusCodes = map[int16]string{1: "open", 2: "resolved"}

type diffView struct {
	ID            string          `json:"id"`
	Kind          string          `json:"kind"`
	RequestID     string          `json:"request_id"`
	UsageRecordID *string         `json:"usage_record_id"`
	ListingID     *string         `json:"listing_id"`
	Detail        json.RawMessage `json:"detail"`
	Status        string          `json:"status"`
	Resolution    *string         `json:"resolution"`
	ResolveAction *string         `json:"resolve_action"`
	ResolvedBy    *string         `json:"resolved_by"`
	ResolvedAt    *time.Time      `json:"resolved_at"`
	AutoRule      *string         `json:"auto_rule"` // 系统自动关闭（管理端显示「系统自动」）
	CreatedAt     time.Time       `json:"created_at"`
}

type runView struct {
	ID           string             `json:"id"`
	Kind         enum.ReconcileKind `json:"kind"`
	WindowStart  time.Time          `json:"window_start"`
	WindowEnd    time.Time          `json:"window_end"`
	Scanned      int                `json:"scanned"`
	Backfilled   int                `json:"backfilled"`
	Mismatched   int                `json:"mismatched"`
	CallbackOnly int                `json:"callback_only"`
	AmountDiff   int64              `json:"amount_diff_micros"`
	StartedAt    time.Time          `json:"started_at"`
	FinishedAt   *time.Time         `json:"finished_at"`
}

type reconcileResp struct {
	httpx.List[diffView]
	Watermark       *time.Time `json:"watermark"`         // 增量对账已对到的时刻（「对账水位」）
	CallbacksLast5m int64      `json:"callbacks_last_5m"` // 近 5 分钟回调条数（「用量回调」）
	PendingBackfill int64      `json:"pending_backfill"`  // 待补录条数
	OpenDiffs       int64      `json:"open_diffs"`
	Runs            []runView  `json:"runs"` // 最近 20 次对账
}

func (s *Service) handleReconcileList(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	q := r.URL.Query()
	var status *int16
	if v := q.Get("status"); v != "" {
		for k, c := range diffStatusCodes {
			if c == v {
				kk := k
				status = &kk
			}
		}
		if status == nil {
			return httpx.BadRequest("status 取 open 或 resolved")
		}
	}
	var kind *int16
	if v := q.Get("kind"); v != "" {
		for k, c := range diffKindCodes {
			if c == v {
				kk := k
				kind = &kk
			}
		}
		if kind == nil {
			return httpx.BadRequest("kind 取值不对")
		}
	}
	rows, err := s.DB.Query(ctx, `SELECT id, kind, litellm_call_id, usage_record_id, listing_id, detail, status, resolution, resolve_action,
		resolved_by, resolved_at, created_at, auto_rule, count(*) OVER () FROM reconcile_diffs
		WHERE ($1::smallint IS NULL OR status = $1) AND ($2::smallint IS NULL OR kind = $2)
		ORDER BY created_at DESC, id DESC LIMIT $3 OFFSET $4`, status, kind, p.PageSize, p.Offset())
	if err != nil {
		return err
	}
	var total int64
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (diffView, error) {
		var v diffView
		var id int64
		var k, st int16
		var rec, lst, by *int64
		var detail []byte
		if err := row.Scan(&id, &k, &v.RequestID, &rec, &lst, &detail, &st, &v.Resolution, &v.ResolveAction, &by, &v.ResolvedAt, &v.CreatedAt, &v.AutoRule, &total); err != nil {
			return v, err
		}
		v.ID, v.Kind, v.Status, v.Detail = ids.Format(DiffKind, id), diffKindCodes[k], diffStatusCodes[st], detail
		v.UsageRecordID, v.ListingID, v.ResolvedBy = fmtID(ids.UsageRecord, rec), fmtID(ids.Listing, lst), fmtID(ids.Staff, by)
		return v, nil
	})
	if err != nil {
		return err
	}
	resp := reconcileResp{List: httpx.NewList(items, total, p), Runs: []runView{}}
	if wm, err := Watermark(ctx, s.DB); err != nil {
		return err
	} else if !wm.IsZero() {
		resp.Watermark = &wm
	}
	if err := s.DB.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM usage_events_raw WHERE source = 1 AND received_at > now() - interval '5 minutes'),
		(SELECT count(*) FROM usage_pending),
		(SELECT count(*) FROM reconcile_diffs WHERE status = 1)`).Scan(&resp.CallbacksLast5m, &resp.PendingBackfill, &resp.OpenDiffs); err != nil {
		return err
	}
	rrows, err := s.DB.Query(ctx, `SELECT id, kind, window_start, window_end, scanned, backfilled, mismatched, callback_only, amount_diff,
		started_at, finished_at FROM reconcile_runs ORDER BY started_at DESC LIMIT 20`)
	if err != nil {
		return err
	}
	runs, err := pgx.CollectRows(rrows, func(row pgx.CollectableRow) (runView, error) {
		var v runView
		var id int64
		var k int16
		err := row.Scan(&id, &k, &v.WindowStart, &v.WindowEnd, &v.Scanned, &v.Backfilled, &v.Mismatched, &v.CallbackOnly, &v.AmountDiff,
			&v.StartedAt, &v.FinishedAt)
		v.ID, v.Kind = ids.Format(ids.ReconcileRun, id), enum.ReconcileKind(k)
		return v, err
	})
	if err != nil {
		return err
	}
	if runs != nil {
		resp.Runs = runs
	}
	httpx.OK(w, wallet.UTC(resp))
	return nil
}

// handleResolve 处理一条对账差异（差异表「处理」，财务；处理结论必填，写审计）。
//
//	action = release_hold：确认以已入账记录为准，解除该笔结算明细的 mismatch 暂挂
//	action = keep_hold：维持暂挂（转认定程序等），只记结论
//	action = note：只记结论（金额差、汇总差、无法入账等不涉及暂挂的差异）
func (s *Service) handleResolve(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", DiffKind)
	if err != nil {
		return err
	}
	var body struct {
		Action     string `json:"action"`
		Resolution string `json:"resolution"`
	}
	if err := httpx.ReadJSON(w, r, &body, 0); err != nil {
		return err
	}
	body.Resolution = strings.TrimSpace(body.Resolution)
	if body.Resolution == "" {
		return httpx.BadRequest("处理结论必填")
	}
	switch body.Action {
	case "release_hold", "keep_hold", "note":
	default:
		return httpx.BadRequest("action 取 release_hold、keep_hold、note")
	}
	var staff int64
	if ss := auth.StaffSession(r.Context()); ss != nil {
		staff = ss.SubjectID
	}
	ctx := r.Context()
	var out diffView
	err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var kind, status int16
		var callID string
		var rec *int64
		if err := tx.QueryRow(ctx, `SELECT kind, status, litellm_call_id, usage_record_id FROM reconcile_diffs WHERE id = $1 FOR UPDATE`, id).
			Scan(&kind, &status, &callID, &rec); err != nil {
			if db.IsNoRows(err) {
				return httpx.NotFound("差异不存在")
			}
			return err
		}
		if status != 1 {
			return httpx.Conflict("该差异已处理")
		}
		if body.Action == "release_hold" {
			if kind != 1 || rec == nil {
				return httpx.BadRequest("只有 token 不一致的差异可以解除暂挂")
			}
			if _, err := tx.Exec(ctx, `UPDATE settlement_entries SET hold_flags = hold_flags & ~$2::smallint WHERE usage_record_id = $1 AND type IN (1, 2)`,
				*rec, enum.HoldMismatch); err != nil {
				return err
			}
		}
		now := s.now()
		if _, err := tx.Exec(ctx, `UPDATE reconcile_diffs SET status = 2, resolution = $2, resolve_action = $3, resolved_by = $4, resolved_at = $5 WHERE id = $1`,
			id, body.Resolution, body.Action, staff, now); err != nil {
			return err
		}
		out = diffView{ID: ids.Format(DiffKind, id), Kind: diffKindCodes[kind], RequestID: callID, UsageRecordID: fmtID(ids.UsageRecord, rec),
			Status: "resolved", Resolution: &body.Resolution, ResolveAction: &body.Action, ResolvedBy: fmtID(ids.Staff, &staff), ResolvedAt: &now,
			Detail: json.RawMessage(`{}`)}
		return audit.Write(ctx, tx, audit.Entry{Action: "reconcile.resolve", ObjectType: "reconcile_diff", ObjectID: out.ID,
			Before: map[string]any{"status": "open", "kind": diffKindCodes[kind]}, After: map[string]any{"action": body.Action, "resolution": body.Resolution}})
	})
	if err != nil {
		return err
	}
	httpx.OK(w, wallet.UTC(out))
	return nil
}
