package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/redisx"
)

const kindRebuild ids.Kind = "rbd" // 一次全量重建的编号（只出现在响应与审计里）

// ---- 同步任务 ----

type syncTaskDTO struct {
	ID            string          `json:"id"`
	Kind          string          `json:"kind"`
	ObjectID      string          `json:"object_id"`
	ObjectVersion int64           `json:"object_version"`
	DependsOn     *string         `json:"depends_on"`
	Status        enum.SyncStatus `json:"status"`
	Attempts      int             `json:"attempts"`
	NextRunAt     time.Time       `json:"next_run_at"`
	LastError     *string         `json:"last_error"`
	LockedBy      *string         `json:"locked_by"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

const syncCols = `id, kind, object_id, object_version, depends_on, status, attempts, next_run_at, last_error, locked_by, created_at, updated_at`

func scanSyncTask(row pgx.Row) (syncTaskDTO, error) {
	var t syncTaskDTO
	var id int64
	var dep *int64
	var status int16
	err := row.Scan(&id, &t.Kind, &t.ObjectID, &t.ObjectVersion, &dep, &status, &t.Attempts, &t.NextRunAt, &t.LastError, &t.LockedBy,
		&t.CreatedAt, &t.UpdatedAt)
	utc(&t.NextRunAt, &t.CreatedAt, &t.UpdatedAt)
	t.ID = ids.Format(ids.SyncTask, id)
	if dep != nil {
		s := ids.Format(ids.SyncTask, *dep)
		t.DependsOn = &s
	}
	t.Status = enum.SyncStatus(status)
	if t.LastError != nil && len(*t.LastError) > 500 {
		s := (*t.LastError)[:500] + "…"
		t.LastError = &s
	}
	return t, err
}

// GET /api/admin/engine/sync-tasks?status=&kind=&object_id=&page=&page_size=
func (h *handler) listSyncTasks(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	var a sqlArgs
	if v, ok, err := parseEnumQuery(r, "status", enum.ParseSyncStatus); err != nil {
		return err
	} else if ok {
		a.add(`status = ?`, v)
	}
	if v := strings.TrimSpace(r.URL.Query().Get("kind")); v != "" {
		a.add(`kind = ?`, v)
	}
	if v := strings.TrimSpace(r.URL.Query().Get("object_id")); v != "" {
		a.add(`object_id = ?`, v)
	}
	ctx := r.Context()
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM engine_sync_tasks`+a.where(), a.args...).Scan(&total); err != nil {
		return err
	}
	lim, off := a.next(p.PageSize), a.next(p.Offset())
	rows, err := h.d.DB.Query(ctx, `SELECT `+syncCols+` FROM engine_sync_tasks`+a.where()+` ORDER BY id DESC LIMIT `+lim+` OFFSET `+off, a.args...)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (syncTaskDTO, error) { return scanSyncTask(row) })
	if err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(list, total, p))
	return nil
}

// POST /api/admin/engine/sync-tasks/{id}/retry：失败或放弃的任务重新置为待执行（outbox.Retry），写审计。
func (h *handler) retrySyncTask(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.SyncTask)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var out syncTaskDTO
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		before, err := scanSyncTask(tx.QueryRow(ctx, `SELECT `+syncCols+` FROM engine_sync_tasks WHERE id = $1 FOR UPDATE`, id))
		if db.IsNoRows(err) {
			return httpx.NotFound("同步任务不存在")
		}
		if err != nil {
			return err
		}
		if before.Status != enum.SyncStatus(enum.SyncFailed) && before.Status != enum.SyncStatus(enum.SyncAbandoned) {
			return httpx.Conflict("只有失败或放弃的任务可以重试（当前：" + before.Status.Code() + "）")
		}
		if err := outbox.Retry(ctx, tx, id); err != nil {
			return err
		}
		out, err = scanSyncTask(tx.QueryRow(ctx, `SELECT `+syncCols+` FROM engine_sync_tasks WHERE id = $1`, id))
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "engine.sync_retry", ObjectType: "engine_sync_task", ObjectID: out.ID,
			Before: map[string]any{"status": before.Status.Code(), "attempts": before.Attempts, "last_error": before.LastError},
			After:  map[string]any{"status": out.Status.Code(), "kind": out.Kind, "object_id": out.ObjectID}})
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// ---- 引擎状态 ----

type engineInstance struct {
	Name      string    `json:"name"`
	Healthy   bool      `json:"healthy"`
	LatencyMs int64     `json:"latency_ms"`
	Error     *string   `json:"error"` // 固定文案，不含内部地址
	CheckedAt time.Time `json:"checked_at"`
}

type kindCount struct {
	Kind  string `json:"kind"`
	Count int64  `json:"count"`
}

type syncStats struct {
	Pending         int64       `json:"pending"`
	Running         int64       `json:"running"`
	Succeeded       int64       `json:"succeeded"`
	Failed          int64       `json:"failed"`
	Abandoned       int64       `json:"abandoned"`
	Backlog         int64       `json:"backlog"` // 待执行 + 执行中 + 失败（失败会挡住同对象后续任务）
	OldestPendingAt *time.Time  `json:"oldest_pending_at"`
	LastSucceededAt *time.Time  `json:"last_succeeded_at"`
	FailedByKind    []kindCount `json:"failed_by_kind"`
}

type engineStatusDTO struct {
	CheckedAt time.Time        `json:"checked_at"`
	Healthy   bool             `json:"healthy"`
	Instances []engineInstance `json:"instances"`
	Sync      syncStats        `json:"sync"`
	// SyncBacklog 与 sync.backlog 相同（前端 EngineStatus.sync_backlog）
	SyncBacklog int64 `json:"sync_backlog"`
	Deployments struct {
		Expected int64 `json:"expected"` // LISTED + PAUSED 的挂牌（引擎里应有 deployment）
		Synced   int64 `json:"synced"`   // engine_synced_version 已追上 version 的
	} `json:"deployments"`
	Buyers struct {
		Total       int64 `json:"total"`        // 未注销的用户
		EngineReady int64 `json:"engine_ready"` // 引擎 Key 已注册并回读（engine_user_keys.state = registered）
	} `json:"buyers"`
	UsageCallback struct {
		Last5m         int64      `json:"last_5m"`
		LastReceivedAt *time.Time `json:"last_received_at"`
	} `json:"usage_callback"`
	Reconcile struct {
		Watermark      *time.Time `json:"watermark"`       // 增量对账已对到的时刻
		DailyWatermark *time.Time `json:"daily_watermark"` // 日对账已对到的时刻
		LastRunAt      *time.Time `json:"last_run_at"`
		LastMismatched *int       `json:"last_mismatched"`
	} `json:"reconcile"`
	// ReconcileWatermark 与 reconcile.watermark 相同（前端 EngineStatus.reconcile_watermark）
	ReconcileWatermark *time.Time `json:"reconcile_watermark"`
	Egress             struct {
		ProxyConfigured bool       `json:"proxy_configured"`
		Denied1h        int64      `json:"denied_1h"`
		LastDeniedAt    *time.Time `json:"last_denied_at"`
		// 出站代理实例数从健康检查得出——代理地址的主机名解析出的每个地址各探一次 /healthz（不经任何代理，2 秒超时）
		Instances        int `json:"instances"`
		InstancesHealthy int `json:"instances_healthy"`
	} `json:"egress"`
	EgressProxyHealthy bool        `json:"egress_proxy_healthy"` // 配置了代理且至少一个实例健康检查通过
	LastRebuild        *rebuildRef `json:"last_rebuild"`
}

type rebuildRef struct {
	At     time.Time `json:"at"`
	By     *string   `json:"by"`
	Reason *string   `json:"reason"`
}

// engineProbeTTL：引擎探活结果的复用时长。工作台、系统状态页、引擎页反复打开时不必每次都等最长 2 秒的探活；
// 带 ?fresh=1（页面上的「刷新」）时重新探。
const engineProbeTTL = 15 * time.Second

// probeCache 缓存最近一次引擎探活结果（进程内，按 handler 实例）。
type probeCache struct {
	mu   sync.Mutex
	at   time.Time
	inst engineInstance
	ok   bool
}

// cachedProbeEngine 返回 engineProbeTTL 内的上次结果，否则重新探活并记下。
func (h *handler) cachedProbeEngine(ctx context.Context, fresh bool) engineInstance {
	c := h.probe
	if c == nil {
		return h.probeEngine(ctx)
	}
	now := h.now()
	c.mu.Lock()
	if !fresh && c.ok && now.Sub(c.at) >= 0 && now.Sub(c.at) < engineProbeTTL {
		inst := c.inst
		c.mu.Unlock()
		return inst
	}
	c.mu.Unlock()
	inst := h.probeEngine(ctx)
	if ctx.Err() != nil { // 请求已取消导致的失败不记，免得把「检查失败」缓存 15 秒
		return inst
	}
	c.mu.Lock()
	c.at, c.inst, c.ok = now, inst, true
	c.mu.Unlock()
	return inst
}

func (h *handler) probeEngine(ctx context.Context) engineInstance {
	inst := engineInstance{Name: "模型引擎", CheckedAt: h.now().UTC()}
	if h.d.Engine == nil {
		msg := "未配置引擎地址"
		inst.Error = &msg
		return inst
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	start := time.Now()
	err := h.d.Engine.Liveliness(cctx)
	inst.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		if h.d.Log != nil {
			h.d.Log.Warn("admin: engine liveliness failed", "err", err)
		}
		msg := "模型引擎连接检查失败"
		inst.Error = &msg
		return inst
	}
	inst.Healthy = true
	return inst
}

// maxEgressProbe 是一次最多探活的出站代理实例数（防止解析出异常多的地址拖慢状态页）。
const maxEgressProbe = 16

// probeEgress 探活上游出站代理：解析代理地址的主机名，每个地址并发 GET /healthz（egress 对非代理形式的
// 请求只回健康检查 {"ok":true,...}），返回实例数与健康数。直连、不读 HTTPS_PROXY 环境变量；地址与错误只打日志，不进响应。
func probeEgress(ctx context.Context, raw string) (total, healthy int) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return 0, 0
	}
	port := u.Port()
	if port == "" {
		port = "80"
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	addrs := []string{u.Hostname()}
	if net.ParseIP(u.Hostname()) == nil {
		if addrs, err = net.DefaultResolver.LookupHost(cctx, u.Hostname()); err != nil {
			return 0, 0
		}
	}
	if len(addrs) > maxEgressProbe {
		addrs = addrs[:maxEgressProbe]
	}
	cl := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 2 * time.Second}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, a := range addrs {
		wg.Add(1)
		go func(a string) {
			defer wg.Done()
			req, err := http.NewRequestWithContext(cctx, http.MethodGet, "http://"+net.JoinHostPort(a, port)+"/healthz", nil)
			if err != nil {
				return
			}
			resp, err := cl.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			var b struct {
				OK bool `json:"ok"`
			}
			if resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&b) == nil && b.OK {
				mu.Lock()
				healthy++
				mu.Unlock()
			}
		}(a)
	}
	wg.Wait()
	return len(addrs), healthy
}

// GET /api/admin/engine/status：引擎健康、同步任务积压、对账水位、用量回调、出站代理拒绝。
func (h *handler) engineStatus(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	var out engineStatusDTO
	out.CheckedAt = h.now().UTC()
	// 引擎、出站代理探活（各最长 2 秒）与下面的统计查询并行，不再串在前面阻塞；引擎探活结果 15 秒内复用
	fresh := r.URL.Query().Get("fresh") == "1"
	probeDone := make(chan engineInstance, 1)
	go func() { probeDone <- h.cachedProbeEngine(ctx, fresh) }()
	out.Egress.ProxyConfigured = h.d.Config != nil && h.d.Config.EgressUpstreamProxy != ""
	type egressResult struct{ total, healthy int }
	egressDone := make(chan egressResult, 1)
	if out.Egress.ProxyConfigured {
		go func() {
			t, ok := probeEgress(ctx, h.d.Config.EgressUpstreamProxy)
			egressDone <- egressResult{t, ok}
		}()
	} else {
		egressDone <- egressResult{}
	}
	// 出错提前返回时不等探活协程：它们只写各自的带缓冲通道，请求结束后 ctx 取消，随即退出

	stats, err := outbox.Stats(ctx, h.d.DB)
	if err != nil {
		return err
	}
	s := &out.Sync
	s.Pending, s.Running, s.Succeeded = stats[enum.SyncPending], stats[enum.SyncRunning], stats[enum.SyncSucceeded]
	s.Failed, s.Abandoned = stats[enum.SyncFailed], stats[enum.SyncAbandoned]
	s.Backlog = s.Pending + s.Running + s.Failed
	out.SyncBacklog = s.Backlog
	if err := h.d.DB.QueryRow(ctx, `SELECT
			(SELECT min(created_at) FROM engine_sync_tasks WHERE status = $1),
			(SELECT max(updated_at) FROM engine_sync_tasks WHERE status = $2)`,
		enum.SyncPending, enum.SyncSucceeded).Scan(&s.OldestPendingAt, &s.LastSucceededAt); err != nil {
		return err
	}
	rows, err := h.d.DB.Query(ctx, `SELECT kind, count(*) FROM engine_sync_tasks WHERE status = $1 GROUP BY kind ORDER BY kind`, enum.SyncFailed)
	if err != nil {
		return err
	}
	s.FailedByKind, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (kindCount, error) {
		var k kindCount
		return k, row.Scan(&k.Kind, &k.Count)
	})
	if err != nil {
		return err
	}
	if s.FailedByKind == nil {
		s.FailedByKind = []kindCount{}
	}

	if err := h.d.DB.QueryRow(ctx, `SELECT
			count(*) FILTER (WHERE status IN ($1, $2)),
			count(*) FILTER (WHERE status IN ($1, $2) AND engine_synced_version >= version)
		FROM listings`, enum.ListingListed, enum.ListingPaused).Scan(&out.Deployments.Expected, &out.Deployments.Synced); err != nil {
		return err
	}
	if err := h.d.DB.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM users WHERE status <> $1),
			(SELECT count(*) FROM engine_user_keys k JOIN users u ON u.id = k.user_id WHERE u.status <> $1 AND k.state = $2)`,
		enum.UserClosed, enum.EngineKeyRegistered).Scan(&out.Buyers.Total, &out.Buyers.EngineReady); err != nil {
		return err
	}
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FILTER (WHERE received_at > now() - interval '5 minutes'), max(received_at)
		FROM usage_events_raw WHERE source = 1`).Scan(&out.UsageCallback.Last5m, &out.UsageCallback.LastReceivedAt); err != nil {
		return err
	}
	rc := &out.Reconcile
	if err := h.d.DB.QueryRow(ctx, `SELECT
			(SELECT max(window_end) FROM reconcile_runs WHERE kind = 1 AND finished_at IS NOT NULL),
			(SELECT max(window_end) FROM reconcile_runs WHERE kind = 2 AND finished_at IS NOT NULL),
			(SELECT max(started_at) FROM reconcile_runs)`).Scan(&rc.Watermark, &rc.DailyWatermark, &rc.LastRunAt); err != nil {
		return err
	}
	var mm int
	err = h.d.DB.QueryRow(ctx, `SELECT mismatched FROM reconcile_runs WHERE finished_at IS NOT NULL ORDER BY finished_at DESC LIMIT 1`).Scan(&mm)
	if err == nil {
		rc.LastMismatched = &mm
	} else if !db.IsNoRows(err) {
		return err
	}
	utcp(&s.OldestPendingAt, &s.LastSucceededAt, &out.UsageCallback.LastReceivedAt, &rc.Watermark, &rc.DailyWatermark, &rc.LastRunAt)
	out.ReconcileWatermark = rc.Watermark

	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FILTER (WHERE created_at > now() - interval '1 hour'), max(created_at) FROM egress_denied_logs`).
		Scan(&out.Egress.Denied1h, &out.Egress.LastDeniedAt); err != nil {
		return err
	}
	utcp(&out.Egress.LastDeniedAt)
	eg := <-egressDone
	out.Egress.Instances, out.Egress.InstancesHealthy = eg.total, eg.healthy
	out.EgressProxyHealthy = out.Egress.ProxyConfigured && out.Egress.InstancesHealthy > 0

	var rb rebuildRef
	var by *int64
	err = h.d.DB.QueryRow(ctx, `SELECT created_at, actor_id, after->>'reason' FROM audit_logs WHERE action = 'engine.rebuild'
		ORDER BY created_at DESC LIMIT 1`).Scan(&rb.At, &by, &rb.Reason)
	if err == nil {
		utc(&rb.At)
		if by != nil {
			rb.By = staffRef(*by)
		}
		out.LastRebuild = &rb
	} else if !db.IsNoRows(err) {
		return err
	}
	inst := <-probeDone
	out.Instances = []engineInstance{inst}
	out.Healthy = inst.Healthy
	httpx.OK(w, out)
	return nil
}

// ---- 全量重建 ----
//
// 重建 = 按业务库当前状态，把每个应在引擎里存在的对象的同步任务重新入队，由 worker 执行（处理函数写绝对值、幂等）。
// outbox 按「kind 前缀 + 对象」串行，并且「同对象更新版本已成功」时放弃旧任务，所以重放必须用该对象当前最高的版本号，
// 否则会被自己的历史任务放弃或挡住：
//   - 挂牌：一条 deployment.upsert，版本 = max(listings.version, 该挂牌已有 deployment.* 任务的最高版本)。
//     暂停中的挂牌也只发 upsert，由 asset 的 upsert 处理函数按挂牌当前状态投影（含屏蔽），见 README「跨模块需求」。
//   - 买家：user.create 固定版本 1，排在 user.budget 之后无法重放（会被已成功的高版本 budget 判为过期），
//     因此本包认领 rebuild.buyer（对象 rebuild/usr_…，版本 = 本次重建序号，新一次重建自然取代旧的），
//     处理函数直接调 engine.ProvisionBuyer（与 user.create 相同、幂等）；再重放 user.budget（版本 = max(wallets.version, 已有 user.* 最高版本)），
//     依赖本次 rebuild.buyer。
//   - 同对象更旧版本、或同版本其他 kind 的失败任务会挡住串行队列，标为放弃（被本次重放取代）。

// KindRebuildBuyer 是本包认领的同步任务：全量重建时重新注册买家的引擎 user 与引擎 Key（engine.ProvisionBuyer）。
const KindRebuildBuyer = "rebuild.buyer"

// rebuildTask 是重建计划里的一条：已有同 (kind, 对象, 版本) 的任务且已结束 → 重置为待执行；正在执行 → 不动；没有 → 入队。
type rebuildTask struct {
	Kind      string
	ObjectID  string
	Version   int64
	DependsOn int // 依赖计划里第几条（下标），-1 表示无
}

// RebuildSource 给出一类引擎对象的重建计划。默认实现在本包按表契约只读业务表；
// 对应模块导出自己的计划函数后替换（README「跨模块需求」：asset 的 deployment.*、wallet 的 user.budget）。
type RebuildSource struct {
	Name string
	Plan func(ctx context.Context, q db.Querier, seq int64) ([]rebuildTask, error)
}

func defaultRebuildSources() []RebuildSource {
	return []RebuildSource{
		{Name: "buyers", Plan: planBuyers},
		{Name: "deployments", Plan: planDeployments},
	}
}

// maxVersions 返回每个对象在给定 kind 前缀下已有任务的最高版本。
func maxVersions(ctx context.Context, q db.Querier, prefix string) (map[string]int64, error) {
	rows, err := q.Query(ctx, `SELECT object_id, max(object_version) FROM engine_sync_tasks WHERE split_part(kind, '.', 1) = $1 GROUP BY object_id`, prefix)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	_, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (struct{}, error) {
		var o string
		var v int64
		err := row.Scan(&o, &v)
		out[o] = v
		return struct{}{}, err
	})
	return out, err
}

// planBuyers：每个未注销的用户一条 rebuild.buyer（版本 = 重建序号）；有钱包的再重放 user.budget，依赖前者。
func planBuyers(ctx context.Context, q db.Querier, seq int64) ([]rebuildTask, error) {
	return planBuyerSet(ctx, q, seq, nil, nil)
}

// planBuyerSet 是 planBuyers 的实现；only 非空时只给这些用户出计划（每小时引擎核对的自动对齐用），
// budgetOnly 里的用户只重放 user.budget（引擎 user 与 Key 都在、只是 max_budget 不对）。
func planBuyerSet(ctx context.Context, q db.Querier, seq int64, only []int64, budgetOnly map[int64]bool) ([]rebuildTask, error) {
	maxUser, err := maxVersions(ctx, q, outbox.ObjectPrefix(outbox.KindUserBudget))
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT u.id, w.version FROM users u LEFT JOIN wallets w ON w.user_id = u.id
		WHERE u.status <> $1 AND ($2::bigint[] IS NULL OR u.id = ANY($2)) ORDER BY u.id`, enum.UserClosed, only)
	if err != nil {
		return nil, err
	}
	type uw struct {
		id  int64
		ver *int64
	}
	us, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (uw, error) {
		var x uw
		return x, row.Scan(&x.id, &x.ver)
	})
	if err != nil {
		return nil, err
	}
	var out []rebuildTask
	for _, u := range us {
		obj := ids.Format(ids.User, u.id)
		if budgetOnly[u.id] {
			if u.ver != nil {
				out = append(out, rebuildTask{Kind: outbox.KindUserBudget, ObjectID: obj, Version: max(*u.ver, maxUser[obj]), DependsOn: -1})
			}
			continue
		}
		out = append(out, rebuildTask{Kind: KindRebuildBuyer, ObjectID: obj, Version: seq, DependsOn: -1})
		if u.ver != nil {
			out = append(out, rebuildTask{Kind: outbox.KindUserBudget, ObjectID: obj, Version: max(*u.ver, maxUser[obj]), DependsOn: len(out) - 1})
		}
	}
	return out, nil
}

// planDeployments：LISTED、PAUSED 挂牌各一条 deployment.upsert。验真用的临时 deployment 属于 verification，不在重建范围。
func planDeployments(ctx context.Context, q db.Querier, seq int64) ([]rebuildTask, error) {
	return planDeploymentSet(ctx, q, nil)
}

// planDeploymentSet 是 planDeployments 的实现；only 非空时只给这些挂牌出计划、不限状态（每小时引擎核对的自动对齐用，
// 引擎里多出来的 deployment 也发 upsert，由 asset 的处理函数按挂牌当前状态删除；业务库里已没有的挂牌版本取 1，处理函数直接删）。
func planDeploymentSet(ctx context.Context, q db.Querier, only []int64) ([]rebuildTask, error) {
	maxDep, err := maxVersions(ctx, q, outbox.ObjectPrefix(outbox.KindDeploymentUpsert))
	if err != nil {
		return nil, err
	}
	var rows pgx.Rows
	if only == nil {
		rows, err = q.Query(ctx, `SELECT id, version FROM listings WHERE status IN ($1, $2) ORDER BY id`, enum.ListingListed, enum.ListingPaused)
	} else {
		rows, err = q.Query(ctx, `SELECT id, version FROM listings WHERE id = ANY($1) ORDER BY id`, only)
	}
	if err != nil {
		return nil, err
	}
	type lv struct {
		id      int64
		version int64
	}
	ls, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (lv, error) {
		var x lv
		return x, row.Scan(&x.id, &x.version)
	})
	if err != nil {
		return nil, err
	}
	out := make([]rebuildTask, 0, len(ls))
	seen := map[int64]bool{}
	for _, l := range ls {
		obj := ids.Format(ids.Listing, l.id)
		seen[l.id] = true
		out = append(out, rebuildTask{Kind: outbox.KindDeploymentUpsert, ObjectID: obj, Version: max(l.version, maxDep[obj]), DependsOn: -1})
	}
	for _, id := range only {
		if !seen[id] {
			obj := ids.Format(ids.Listing, id)
			out = append(out, rebuildTask{Kind: outbox.KindDeploymentUpsert, ObjectID: obj, Version: max(1, maxDep[obj]), DependsOn: -1})
		}
	}
	return out, nil
}

type rebuildSourceResult struct {
	Name     string `json:"name"`
	Planned  int    `json:"planned"`
	Enqueued int    `json:"enqueued"`  // 新入队
	Replayed int    `json:"replayed"`  // 已结束的同版本任务重置为待执行
	InFlight int    `json:"in_flight"` // 同版本任务本来就在待执行 / 执行中，不动
}

type rebuildResult struct {
	RebuildID        string                `json:"rebuild_id"`
	StartedAt        time.Time             `json:"started_at"`
	FinishedAt       time.Time             `json:"finished_at"`
	Sources          []rebuildSourceResult `json:"sources"`
	Total            int                   `json:"total"`
	SupersededFailed int                   `json:"superseded_failed"` // 同对象更旧版本的失败任务被标为放弃（它们会挡住重放）
}

// applyRebuild 在一个事务里执行重建计划。engine_sync_tasks 的「重放已成功任务」outbox 没有导出函数，
// 这里按表契约直接写（README「跨模块需求」请底座补 outbox.Replay 后改为调用）。
func applyRebuild(ctx context.Context, tx pgx.Tx, rebuildID string, seq int64, sources []RebuildSource) ([]rebuildSourceResult, int, error) {
	payload, _ := json.Marshal(map[string]string{"rebuild_id": rebuildID})
	var results []rebuildSourceResult
	superseded := 0
	for _, src := range sources {
		plan, err := src.Plan(ctx, tx, seq)
		if err != nil {
			return nil, 0, err
		}
		res := rebuildSourceResult{Name: src.Name, Planned: len(plan)}
		taskIDs := make([]int64, len(plan))
		for i, t := range plan {
			var dep any
			if t.DependsOn >= 0 {
				dep = taskIDs[t.DependsOn]
			}
			var id int64
			var inserted bool
			err := tx.QueryRow(ctx, `
				INSERT INTO engine_sync_tasks (id, kind, object_id, object_version, depends_on, payload, status, attempts, next_run_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, 0, now())
				ON CONFLICT (kind, object_id, object_version) DO UPDATE
				SET status = $7, attempts = 0, next_run_at = now(), last_error = NULL, locked_by = NULL, updated_at = now(),
				    depends_on = COALESCE(EXCLUDED.depends_on, engine_sync_tasks.depends_on)
				WHERE engine_sync_tasks.status IN ($8, $9, $10)
				RETURNING id, (xmax = 0)`,
				ids.New(), t.Kind, t.ObjectID, t.Version, dep, payload, enum.SyncPending,
				enum.SyncSucceeded, enum.SyncFailed, enum.SyncAbandoned).Scan(&id, &inserted)
			switch {
			case db.IsNoRows(err):
				// 同版本任务正在待执行或执行中
				if err := tx.QueryRow(ctx, `SELECT id FROM engine_sync_tasks WHERE kind = $1 AND object_id = $2 AND object_version = $3`,
					t.Kind, t.ObjectID, t.Version).Scan(&id); err != nil {
					return nil, 0, err
				}
				res.InFlight++
			case err != nil:
				return nil, 0, err
			case inserted:
				res.Enqueued++
			default:
				res.Replayed++
			}
			taskIDs[i] = id
			// 同对象更旧版本、或同版本其他 kind 的失败任务会挡住串行队列，重放当前版本后它们已无意义：标为放弃
			tag, err := tx.Exec(ctx, `UPDATE engine_sync_tasks SET status = $1, last_error = $2, updated_at = now()
				WHERE status = $3 AND split_part(kind, '.', 1) = split_part($4, '.', 1) AND object_id = $5
				  AND (object_version < $6 OR (object_version = $6 AND kind <> $4))`,
				enum.SyncAbandoned, "superseded by rebuild "+rebuildID, enum.SyncFailed, t.Kind, t.ObjectID, t.Version)
			if err != nil {
				return nil, 0, err
			}
			superseded += int(tag.RowsAffected())
		}
		results = append(results, res)
	}
	return results, superseded, nil
}

// POST /api/admin/engine/rebuild {reason, confirm: true}（超管；二次确认；可带 Idempotency-Key）
// 按业务库当前状态把全部引擎对象的同步任务重新入队（worker 执行，处理函数写绝对值、幂等）。
func (h *handler) rebuild(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Reason  string `json:"reason"`
		Confirm bool   `json:"confirm"`
	}
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	reason, err := cleanReason(req.Reason, "重建原因")
	if err != nil {
		return err
	}
	if !req.Confirm {
		return httpx.BadRequest("全量重建需要二次确认（confirm: true）")
	}
	idem, err := httpx.IdempotencyKey(r, false)
	if err != nil {
		return err
	}
	ctx := r.Context()
	me := staffOf(r)

	var idemKey, idemTag string
	if idem != "" {
		idemKey = redisx.Key("admin", "idem", "rebuild", ids.Encode(me.SubjectID), hashKey(idem))
		bodyHash := sha256.Sum256([]byte(reason))
		tag := hex.EncodeToString(bodyHash[:8])
		idemTag = tag
		prev, err := h.d.Redis.Get(ctx, idemKey).Result()
		switch {
		case errors.Is(err, redis.Nil):
			ok, err := h.d.Redis.SetNX(ctx, idemKey, "pending:"+tag, 15*time.Minute).Result()
			if err != nil {
				return httpx.Wrap(httpx.CodeUnavailable, "服务暂不可用", err)
			}
			if !ok {
				return httpx.E(httpx.CodeIdempotencyConflict, "同一请求正在处理")
			}
		case err != nil:
			return httpx.Wrap(httpx.CodeUnavailable, "服务暂不可用", err)
		case strings.HasPrefix(prev, "pending:"):
			return httpx.E(httpx.CodeIdempotencyConflict, "同一请求正在处理")
		default:
			gotTag, body, _ := strings.Cut(prev, "|")
			if gotTag != tag {
				return httpx.E(httpx.CodeIdempotencyConflict, "同一 Idempotency-Key 的请求体不同")
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Idempotent-Replayed", "true")
			_, _ = w.Write([]byte(body))
			return nil
		}
		defer func() {
			// 失败时释放幂等键，允许重试
			if v, _ := h.d.Redis.Get(context.WithoutCancel(ctx), idemKey).Result(); strings.HasPrefix(v, "pending:") {
				h.d.Redis.Del(context.WithoutCancel(ctx), idemKey)
			}
		}()
	}

	lock, err := redisx.TryLock(ctx, h.d.Redis, "admin:engine_rebuild", 10*time.Minute)
	if errors.Is(err, redisx.ErrLockHeld) {
		return httpx.Conflict("已有全量重建在进行，请稍后")
	}
	if err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "服务暂不可用", err)
	}
	defer lock.Unlock(context.WithoutCancel(ctx)) //nolint:errcheck

	res := rebuildResult{StartedAt: h.now().UTC()}
	seq, rid := ids.NewString(kindRebuild)
	res.RebuildID = rid
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		srcs, sup, err := applyRebuild(ctx, tx, res.RebuildID, seq, defaultRebuildSources())
		if err != nil {
			return err
		}
		res.Sources, res.SupersededFailed, res.Total = srcs, sup, 0
		for _, s := range srcs {
			res.Total += s.Planned
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "engine.rebuild", ObjectType: "engine", ObjectID: res.RebuildID,
			After: map[string]any{"reason": reason, "sources": srcs, "total": res.Total, "superseded_failed": sup}})
	})
	if err != nil {
		return err
	}
	res.FinishedAt = h.now().UTC()
	body, _ := json.Marshal(res)
	if idemKey != "" {
		h.d.Redis.Set(context.WithoutCancel(ctx), idemKey, idemTag+"|"+string(body), 24*time.Hour)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(append(body, '\n'))
	return nil
}

// syncRebuildBuyer 处理 rebuild.buyer（worker）：重新注册买家的引擎 user 与引擎 Key。用户已注销则什么都不做。
func syncRebuildBuyer(d *app.Deps) outbox.Handler {
	return func(ctx context.Context, t outbox.Task) error {
		uid, err := ids.Parse(ids.User, t.ObjectID)
		if err != nil {
			return outbox.Permanent(err)
		}
		var status int16
		err = d.DB.QueryRow(ctx, `SELECT status FROM users WHERE id = $1`, uid).Scan(&status)
		if db.IsNoRows(err) {
			return outbox.Permanent(errors.New("admin: rebuild.buyer: 用户不存在"))
		}
		if err != nil {
			return err
		}
		if status == enum.UserClosed {
			return nil
		}
		if d.Engine == nil || !d.Engine.HasMasterKey() || d.Decrypter == nil {
			return outbox.Permanent(errors.New("admin: rebuild.buyer 只能在 worker 执行（需要 master key 与解密权限）"))
		}
		if err := engine.ProvisionBuyer(ctx, d.Engine, d.DB, d.Decrypter, uid); err != nil {
			return err
		}
		// 与 user.create 一致：开户成功记 engine_synced_at（user.create 一直失败、由重建或每小时核对补开户的买家，
		// 否则会一直被当成「未开户」，引擎 spend 低频核对也不覆盖它）
		_, err = d.DB.Exec(ctx, `UPDATE users SET engine_synced_at = COALESCE(engine_synced_at, now()) WHERE id = $1`, uid)
		return err
	}
}
