package admin

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

// ---- 每小时引擎核对----
//
// LiteLLM 里镜像了挂牌（deployment）、买家（引擎 user 与引擎 Key）、预算（max_budget）三类状态，平时只靠 outbox 事件同步。
// 这里每小时只读比对一次「引擎里实际有的」与「业务库应有的」，不一致时复用全量重建的入队逻辑（applyRebuild +
// planDeploymentSet / planBuyerSet）只给不一致的对象重新入队，由 worker 的既有处理函数（asset 的 deployment.upsert、
// rebuild.buyer、wallet 的 user.budget）写绝对值对齐，不另写一套同步。
//
//	挂牌    LISTED / PAUSED 的挂牌：引擎里没有 → missing；参数与 asset.ExpectedDeployment 不一致（engine.VerifyDeployment，
//	        不比 api_key、不解密上游 Key）→ drift；引擎回了 model_info.blocked 且与暂停状态不符 → block。
//	        引擎里多出来的 lst_…（业务库里已下架、驳回、撤回或不存在）→ orphan，发 upsert 由处理函数删除。
//	        验真 deployment（v_lst_…）归 verification 管，不比；配置文件里的其他模型不比。
//	买家    未注销、引擎 Key 没注册的（user.create 失败、重试用完）→ not_provisioned；
//	        引擎 Key 已注册的按 id 轮转抽查（每轮 ReconcileBuyerBatch 个）：引擎里没有该 user → missing；
//	        /user/info 回了 keys 而没有本地 engine_key_hash → key_missing。都发 rebuild.buyer（+ user.budget）。
//	预算    上面抽查到的买家：引擎 max_budget 为空，或与业务库最后写入的 wallets.engine_budget 相差超过 1 微元 → budget，
//	        只重放 user.budget（按当前账本重算目标值写入）。
//
// 同一对象有待执行 / 执行中的同步任务时跳过（正在同步，暂时不一致是正常的）；正在上架生效的（PENDING_REVIEW 且已审核通过）、
// 刚下架还在等轮询周期删除的也跳过。
//
// 防雪崩：一轮最多自动对齐 ReconcileMaxFix 个对象（挂牌优先，其次买家、预算），多出来的只计数告警（st_engine_reconcile_capped），
// 由超管在「网关同步」页评估是否全量重建。每轮都把 st_engine_reconcile_mismatch 设为本轮数（没有就归零），Prometheus 规则 EngineReconcileMismatch（连续两轮都 > 0）/
// EngineReconcileCapped 经 Alertmanager → 后台铃铛与值班群通知员工。有自动对齐时写一条审计 engine.auto_reconcile。

// 可调参数（测试改小）。
var (
	ReconcileEvery       = time.Hour
	ReconcileMaxFix      = 50
	ReconcileBuyerBatch  = 500
	reconcileDelistGrace = 2 * asset.PollInterval
)

// 指标（worker）。object：deployment / buyer / budget。
var (
	reconcileMismatch = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "st_engine_reconcile_mismatch",
		Help: "最近一次每小时引擎核对发现的不一致对象数（按 deployment / buyer / budget）。",
	}, []string{"object"})
	reconcileFixedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "st_engine_reconcile_fixed_total",
		Help: "每小时引擎核对自动重新入队对齐的对象数（按 deployment / buyer / budget）。",
	}, []string{"object"})
	reconcileCapped = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "st_engine_reconcile_capped",
		Help: "最近一次引擎核对因超过单轮自动对齐上限而没有处理的不一致对象数。",
	})
)

var reconcileObjects = []string{"deployment", "buyer", "budget"}

func init() {
	for _, o := range reconcileObjects { // 预建 0 值序列
		reconcileMismatch.WithLabelValues(o)
		reconcileFixedTotal.WithLabelValues(o)
	}
}

// WorkerCollectors 返回本包在 worker 进程产出的指标。
func WorkerCollectors() []prometheus.Collector {
	return []prometheus.Collector{reconcileMismatch, reconcileFixedTotal, reconcileCapped}
}

// driftItem 是一个不一致的对象。
type driftItem struct {
	Object string `json:"object"` // deployment / buyer / budget
	ID     int64  `json:"-"`
	Ext    string `json:"id"`
	Reason string `json:"reason"`
}

type reconcileReport struct {
	Items         []driftItem
	BuyersChecked int
	Fixed         []driftItem
	Capped        int
	RebuildID     string
}

func (r *reconcileReport) count(object string) int {
	n := 0
	for _, it := range r.Items {
		if it.Object == object {
			n++
		}
	}
	return n
}

// engineReconciler 保存买家抽查的轮转游标（进程内；worker 重启从头开始）。
type engineReconciler struct {
	d      *app.Deps
	mu     sync.Mutex
	cursor int64
}

func reconcileJobs(d *app.Deps) []app.Job {
	r := &engineReconciler{d: d}
	return []app.Job{{Name: "admin.engine_reconcile", Proc: app.ProcWorker, Every: ReconcileEvery,
		Doc: "每小时核对 LiteLLM 与业务库：挂牌 deployment、买家引擎 user 与 Key、max_budget 不一致时复用全量重建入队自动对齐（单轮有上限），并出指标告警",
		Run: func(ctx context.Context) error { _, err := r.run(ctx); return err }}}
}

func (r *engineReconciler) run(ctx context.Context) (*reconcileReport, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.d
	if d.Engine == nil || !d.Engine.HasMasterKey() {
		return nil, errors.New("admin: 引擎核对需要 LiteLLM master key（只在 worker 执行）")
	}
	inflight, err := inflightObjects(ctx, d.DB)
	if err != nil {
		return nil, err
	}
	rep := &reconcileReport{}
	if err := r.checkDeployments(ctx, inflight, rep); err != nil {
		return nil, err
	}
	if err := r.checkBuyers(ctx, inflight, rep); err != nil {
		return nil, err
	}
	if err := r.fix(ctx, rep); err != nil {
		return nil, err
	}
	for _, o := range reconcileObjects {
		reconcileMismatch.WithLabelValues(o).Set(float64(rep.count(o)))
	}
	reconcileCapped.Set(float64(rep.Capped))
	for _, it := range rep.Fixed {
		reconcileFixedTotal.WithLabelValues(it.Object).Inc()
	}
	if len(rep.Items) > 0 {
		d.Log.Warn("admin: 引擎核对发现不一致，已自动重新入队", "mismatched", len(rep.Items), "fixed", len(rep.Fixed),
			"capped", rep.Capped, "rebuild_id", rep.RebuildID, "sample", sampleItems(rep.Items, 10))
	}
	if rep.Capped > 0 {
		d.Log.Error("admin: alert: 引擎核对的不一致超过单轮自动对齐上限，剩余未处理（评估是否全量重建）",
			"capped", rep.Capped, "max_fix", ReconcileMaxFix)
	}
	return rep, nil
}

func sampleItems(items []driftItem, n int) string {
	var b []string
	for i, it := range items {
		if i >= n {
			b = append(b, fmt.Sprintf("…共 %d 个", len(items)))
			break
		}
		b = append(b, it.Object+":"+it.Ext+":"+it.Reason)
	}
	return strings.Join(b, ", ")
}

// inflightObjects 返回有待执行 / 执行中同步任务的对象 ID（不分 kind）。
func inflightObjects(ctx context.Context, q db.Querier) (map[string]bool, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT object_id FROM engine_sync_tasks WHERE status IN ($1, $2)`, enum.SyncPending, enum.SyncRunning)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(list))
	for _, o := range list {
		out[o] = true
	}
	return out, nil
}

func (r *engineReconciler) checkDeployments(ctx context.Context, inflight map[string]bool, rep *reconcileReport) error {
	d := r.d
	deps, err := d.Engine.ModelList(ctx)
	if err != nil {
		return fmt.Errorf("admin: 读引擎 deployment 列表: %w", err)
	}
	inEngine := map[string]*engine.DeploymentInfo{}
	for i := range deps {
		id := fmt.Sprint(deps[i].ModelInfo["id"])
		if _, err := ids.Parse(ids.Listing, id); err != nil {
			continue // 验真 deployment（v_lst_…）与配置文件里的其他模型不在核对范围
		}
		inEngine[id] = &deps[i]
	}
	rows, err := d.DB.Query(ctx, `SELECT id FROM listings WHERE status IN ($1, $2) ORDER BY id`, enum.ListingListed, enum.ListingPaused)
	if err != nil {
		return err
	}
	want, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	expected := map[string]bool{}
	for _, lid := range want {
		ext := ids.Format(ids.Listing, lid)
		expected[ext] = true
		if inflight[ext] {
			continue
		}
		got := inEngine[ext]
		if got == nil {
			rep.Items = append(rep.Items, driftItem{Object: "deployment", ID: lid, Ext: ext, Reason: "missing"})
			continue
		}
		l, err := asset.GetListing(ctx, d.DB, lid, false)
		if errors.Is(err, asset.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		dep, err := asset.ExpectedDeployment(ctx, d, l)
		if err != nil {
			d.Log.Warn("admin: 引擎核对组装不出挂牌的 deployment，跳过", "listing", ext, "err", err)
			continue
		}
		var mm *engine.MismatchError
		if err := engine.VerifyDeployment(dep, got); errors.As(err, &mm) {
			rep.Items = append(rep.Items, driftItem{Object: "deployment", ID: lid, Ext: ext, Reason: "drift"})
			continue
		}
		if blocked, known := got.Blocked(); known && blocked != (l.Status == enum.ListingPaused) {
			rep.Items = append(rep.Items, driftItem{Object: "deployment", ID: lid, Ext: ext, Reason: "block"})
		}
	}
	// 引擎里多出来的
	for ext := range inEngine {
		if expected[ext] || inflight[ext] {
			continue
		}
		lid, _ := ids.Parse(ids.Listing, ext)
		l, err := asset.GetListing(ctx, d.DB, lid, false)
		switch {
		case errors.Is(err, asset.ErrNotFound):
		case err != nil:
			return err
		case l.Status == enum.ListingPendingReview && l.ActivationRequestedAt != nil:
			continue // 上架生效中（注册 → 屏蔽 → 回读 → 解除屏蔽），由同步任务管
		case l.Status == enum.ListingDelisted && l.DelistedAt != nil && nowOf(d).Sub(*l.DelistedAt) < reconcileDelistGrace:
			continue // 下架后等一个轮询周期再删
		}
		rep.Items = append(rep.Items, driftItem{Object: "deployment", ID: lid, Ext: ext, Reason: "orphan"})
	}
	return nil
}

func (r *engineReconciler) checkBuyers(ctx context.Context, inflight map[string]bool, rep *reconcileReport) error {
	d := r.d
	// 引擎 Key 没注册的（不需要调引擎）
	rows, err := d.DB.Query(ctx, `SELECT u.id FROM users u LEFT JOIN engine_user_keys k ON k.user_id = u.id
		WHERE u.status <> $1 AND (k.user_id IS NULL OR k.state <> $2) ORDER BY u.id`, enum.UserClosed, enum.EngineKeyRegistered)
	if err != nil {
		return err
	}
	pending, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, uid := range pending {
		ext := ids.Format(ids.User, uid)
		if !inflight[ext] {
			rep.Items = append(rep.Items, driftItem{Object: "buyer", ID: uid, Ext: ext, Reason: "not_provisioned"})
		}
	}

	// 已注册的按 id 轮转抽查
	type buyer struct {
		id         int64
		keyHash    string
		budget     *int64
		budgetSync *time.Time
	}
	loadBuyers := func(after int64) ([]buyer, error) {
		rows, err := d.DB.Query(ctx, `SELECT u.id, k.engine_key_hash, w.engine_budget, w.budget_synced_at
			FROM users u JOIN engine_user_keys k ON k.user_id = u.id LEFT JOIN wallets w ON w.user_id = u.id
			WHERE u.status <> $1 AND k.state = $2 AND u.id > $3 ORDER BY u.id LIMIT $4`,
			enum.UserClosed, enum.EngineKeyRegistered, after, ReconcileBuyerBatch)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, func(row pgx.CollectableRow) (buyer, error) {
			var b buyer
			var h *string
			err := row.Scan(&b.id, &h, &b.budget, &b.budgetSync)
			if h != nil {
				b.keyHash = *h
			}
			return b, err
		})
	}
	bs, err := loadBuyers(r.cursor)
	if err != nil {
		return err
	}
	if len(bs) == 0 && r.cursor > 0 {
		// 上一页恰好满 ReconcileBuyerBatch 条、游标停在最后一个之后：本轮直接从头抽，不空跑一轮
		if bs, err = loadBuyers(0); err != nil {
			return err
		}
	}
	if len(bs) < ReconcileBuyerBatch {
		r.cursor = 0 // 一圈抽完，下轮从头
	} else {
		r.cursor = bs[len(bs)-1].id
	}
	readFailed := 0
	for _, b := range bs {
		ext := ids.Format(ids.User, b.id)
		if inflight[ext] {
			continue
		}
		rep.BuyersChecked++
		info, err := d.Engine.UserInfo(ctx, ext)
		if errors.Is(err, engine.ErrNotFound) {
			rep.Items = append(rep.Items, driftItem{Object: "buyer", ID: b.id, Ext: ext, Reason: "missing"})
			continue
		}
		if err != nil {
			readFailed++
			continue
		}
		if info.KeysKnown && b.keyHash != "" && !containsStr(info.KeyHashes, b.keyHash) {
			rep.Items = append(rep.Items, driftItem{Object: "buyer", ID: b.id, Ext: ext, Reason: "key_missing"})
			continue
		}
		if b.budget != nil && b.budgetSync != nil {
			want := money.EngineBudget(money.Micros(*b.budget))
			if info.MaxBudget == nil || math.Abs(*info.MaxBudget-want) > 1e-6 {
				rep.Items = append(rep.Items, driftItem{Object: "budget", ID: b.id, Ext: ext, Reason: "max_budget"})
			}
		}
	}
	if readFailed > 0 {
		d.Log.Warn("admin: 引擎核对读引擎用户失败，这些买家本轮未核对", "failed", readFailed, "checked", rep.BuyersChecked)
	}
	return nil
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// fix 把不一致的对象（最多 ReconcileMaxFix 个）交给全量重建的入队逻辑，写一条审计。
func (r *engineReconciler) fix(ctx context.Context, rep *reconcileReport) error {
	if len(rep.Items) == 0 {
		return nil
	}
	n := min(len(rep.Items), max(ReconcileMaxFix, 0))
	rep.Fixed, rep.Capped = rep.Items[:n], len(rep.Items)-n
	if n == 0 {
		return nil
	}
	var listings, buyers []int64
	budgetOnly := map[int64]bool{}
	for _, it := range rep.Fixed {
		switch it.Object {
		case "deployment":
			listings = append(listings, it.ID)
		case "buyer":
			buyers = append(buyers, it.ID)
		case "budget":
			buyers = append(buyers, it.ID)
			budgetOnly[it.ID] = true
		}
	}
	var srcs []RebuildSource
	if len(listings) > 0 {
		srcs = append(srcs, RebuildSource{Name: "deployments", Plan: func(ctx context.Context, q db.Querier, _ int64) ([]rebuildTask, error) {
			return planDeploymentSet(ctx, q, listings)
		}})
	}
	if len(buyers) > 0 {
		srcs = append(srcs, RebuildSource{Name: "buyers", Plan: func(ctx context.Context, q db.Querier, seq int64) ([]rebuildTask, error) {
			return planBuyerSet(ctx, q, seq, buyers, budgetOnly)
		}})
	}
	seq, rid := ids.NewString(kindRebuild)
	rep.RebuildID = rid
	return db.InTx(ctx, r.d.DB, func(tx pgx.Tx) error {
		res, sup, err := applyRebuild(ctx, tx, rid, seq, srcs)
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "engine.auto_reconcile", ObjectType: "engine", ObjectID: rid,
			After: map[string]any{"mismatched": len(rep.Items), "fixed": len(rep.Fixed), "capped": rep.Capped,
				"items": rep.Fixed, "sources": res, "superseded_failed": sup}})
	})
}

func nowOf(d *app.Deps) time.Time {
	if d.Clock != nil {
		return d.Clock.Now()
	}
	return time.Now()
}
