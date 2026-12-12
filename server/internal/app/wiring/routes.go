// Package wiring 是装配层：按模块逐个调用 Register、收集定时任务与引擎同步处理函数。
//
// 后续开发者不改这个文件。新增业务模块（极少发生）时才在 modules 列表里加一行，并在 README 记录。
package wiring

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"sort"
	"strings"
	"time"

	"speedtoken/server/internal/account"
	"speedtoken/server/internal/accounting"
	"speedtoken/server/internal/admin"
	"speedtoken/server/internal/apikey"
	"speedtoken/server/internal/app"
	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/bankfile"
	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/catalog"
	"speedtoken/server/internal/contentsafety"
	"speedtoken/server/internal/dispute"
	"speedtoken/server/internal/file"
	"speedtoken/server/internal/gateway"
	"speedtoken/server/internal/kyc"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/payment"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/kycprovider"
	"speedtoken/server/internal/platform/metrics"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/paychan"
	"speedtoken/server/internal/playground"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/procurement"
	"speedtoken/server/internal/project"
	"speedtoken/server/internal/promo"
	"speedtoken/server/internal/report"
	"speedtoken/server/internal/review"
	"speedtoken/server/internal/risk"
	"speedtoken/server/internal/settlement"
	"speedtoken/server/internal/upstream"
	"speedtoken/server/internal/verification"
	"speedtoken/server/internal/wallet"
	"speedtoken/server/internal/webhook"
)

// modules 是注册的全部业务模块（engine、egress 是基础设施，不在这里）。
var modules = []app.Module{
	{Name: "account", Register: account.Register, Jobs: account.Jobs, SyncHandlers: account.SyncHandlers},
	{Name: "kyc", Register: kyc.Register, Jobs: kyc.Jobs, SyncHandlers: kyc.SyncHandlers},
	{Name: "catalog", Register: catalog.Register, Jobs: catalog.Jobs, SyncHandlers: catalog.SyncHandlers},
	{Name: "asset", Register: asset.Register, Jobs: asset.Jobs, SyncHandlers: asset.SyncHandlers},
	{Name: "upstream", Register: upstream.Register, Jobs: upstream.Jobs, SyncHandlers: upstream.SyncHandlers}, // 上游成本同步与自动跟随
	{Name: "review", Register: review.Register, Jobs: review.Jobs, SyncHandlers: review.SyncHandlers},
	{Name: "verification", Register: verification.Register, Jobs: verification.Jobs, SyncHandlers: verification.SyncHandlers},
	{Name: "market", Register: market.Register, Jobs: market.Jobs, SyncHandlers: market.SyncHandlers},
	{Name: "pricing", Register: pricing.Register, Jobs: pricing.Jobs, SyncHandlers: pricing.SyncHandlers},
	{Name: "gateway", Register: gateway.Register, Jobs: gateway.Jobs, SyncHandlers: gateway.SyncHandlers},
	{Name: "apikey", Register: apikey.Register, Jobs: apikey.Jobs, SyncHandlers: apikey.SyncHandlers},
	{Name: "wallet", Register: wallet.Register, Jobs: wallet.Jobs, SyncHandlers: wallet.SyncHandlers},
	{Name: "payment", Register: payment.Register, Jobs: payment.Jobs, SyncHandlers: payment.SyncHandlers},
	{Name: "billing", Register: billing.Register, Jobs: billing.Jobs, SyncHandlers: billing.SyncHandlers},
	{Name: "settlement", Register: settlement.Register, Jobs: settlement.Jobs, SyncHandlers: settlement.SyncHandlers},
	{Name: "dispute", Register: dispute.Register, Jobs: dispute.Jobs, SyncHandlers: dispute.SyncHandlers},
	{Name: "risk", Register: risk.Register, Jobs: risk.Jobs, SyncHandlers: risk.SyncHandlers},
	{Name: "notify", Register: notify.Register, Jobs: notify.Jobs, SyncHandlers: notify.SyncHandlers},
	{Name: "file", Register: file.Register, Jobs: file.Jobs, SyncHandlers: file.SyncHandlers},
	{Name: "report", Register: report.Register, Jobs: report.Jobs, SyncHandlers: report.SyncHandlers},
	{Name: "admin", Register: admin.Register, Jobs: admin.Jobs, SyncHandlers: admin.SyncHandlers},
	{Name: "procurement", Register: procurement.Register, Jobs: procurement.Jobs, SyncHandlers: procurement.SyncHandlers},         // 自营集中采购
	{Name: "accounting", Register: accounting.Register, Jobs: accounting.Jobs, SyncHandlers: accounting.SyncHandlers},             // 平台会计分录
	{Name: "automation", Register: automation.Register, Jobs: automation.Jobs, SyncHandlers: automation.SyncHandlers},             // 自动化公共底座
	{Name: "bankfile", Register: bankfile.Register, Jobs: bankfile.Jobs, SyncHandlers: bankfile.SyncHandlers},                     // 银行文件导入导出
	{Name: "promo", Register: promo.Register, Jobs: promo.Jobs, SyncHandlers: promo.SyncHandlers},                                 // 兑换码、邀请奖励
	{Name: "playground", Register: playground.Register, Jobs: playground.Jobs, SyncHandlers: playground.SyncHandlers},             // 买家 Playground（进程内调网关）
	{Name: "webhook", Register: webhook.Register, Jobs: webhook.Jobs, SyncHandlers: webhook.SyncHandlers},                         // 买家 Webhook
	{Name: "project", Register: project.Register, Jobs: project.Jobs, SyncHandlers: project.SyncHandlers},                         // 买家项目（轻量团队管控）
	{Name: "contentsafety", Register: contentsafety.Register, Jobs: contentsafety.Jobs, SyncHandlers: contentsafety.SyncHandlers}, // 内容安全命中记录
}

// Modules 返回模块列表（只读）。
func Modules() []app.Module { return modules }

// Handlers 是 api 进程的两个 HTTP 入口。
type Handlers struct {
	Public   http.Handler // 业务与推理接口，ST_HTTP_ADDR
	Internal http.Handler // /internal/*，ST_INTERNAL_ADDR；为 nil 表示挂在 Public 上（开发环境）
}

// BuildHTTP 装配全部路由与公共中间件。separateInternal 为真时 /internal/* 走独立的 mux。
func BuildHTTP(d *app.Deps, separateInternal bool) Handlers {
	mux := http.NewServeMux()
	var internal *http.ServeMux
	if separateInternal {
		internal = http.NewServeMux()
		d.InternalMux = internal
	} else {
		d.InternalMux = nil
	}
	in := internal
	if in == nil {
		in = mux
	}

	// 底座自带的探活接口
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		httpx.OK(w, map[string]string{"status": "ok", "process": string(d.Process)})
	})
	in.HandleFunc("GET /internal/healthz", func(w http.ResponseWriter, r *http.Request) {
		httpx.OK(w, map[string]string{"status": "ok"})
	})
	in.HandleFunc("GET /internal/readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		checks := map[string]string{"db": "ok", "redis": "ok"}
		status := http.StatusOK
		if err := d.DB.Ping(ctx); err != nil {
			checks["db"], status = err.Error(), http.StatusServiceUnavailable
		}
		if err := d.Redis.Ping(ctx).Err(); err != nil {
			checks["redis"], status = err.Error(), http.StatusServiceUnavailable
		}
		httpx.WriteJSON(w, status, checks)
	})
	// Prometheus 指标：只在引擎网段的内部端口上，Prometheus 经 api-internal:8081 抓取
	in.Handle("GET /internal/metrics", metrics.Handler(MetricsRegistry(app.ProcAPI)))

	for _, m := range modules {
		m.Register(mux, d)
	}

	// 开发替身：mockpay 支付页（只在非生产环境注册；README「开发替身」）。回调经完整中间件链在进程内投递。
	var public http.Handler
	if d.Config != nil && d.Config.IsDev() && d.Pay.Mock() != nil {
		mux.Handle("GET "+paychan.MockPayPathPrefix+"{order_no}", d.Pay.Mock().PageHandler(rechargeLookup(d), func() http.Handler { return public }))
	}

	// 开发替身：假刷脸页（只在非生产且装了开发假刷脸时注册）：打开即显示「模拟刷脸通过」按钮
	if d.Config != nil && d.Config.IsDev() {
		if _, ok := d.KYCFace.(kycprovider.FakeFace); ok {
			mux.HandleFunc("GET /api/dev/kycface/{id}", func(w http.ResponseWriter, r *http.Request) {
				id := r.PathValue("id")
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if r.URL.Query().Get("pass") == "1" {
					ok := kycprovider.FakeFacePass(id)
					_, _ = fmt.Fprintf(w, `<meta name="viewport" content="width=device-width"><h3>开发假刷脸</h3><p>%s</p>`,
						map[bool]string{true: "已模拟刷脸通过，回到实名页面等待结果即可。", false: "流水号不对。"}[ok])
					return
				}
				_, _ = fmt.Fprintf(w, `<meta name="viewport" content="width=device-width"><h3>开发假刷脸（模拟支付宝身份验证）</h3>
<p>流水号 %s</p><p><a href="?pass=1">模拟刷脸通过</a>　姓名含「刷脸失败」的不会通过，等 30 分钟超时。</p>`, html.EscapeString(id))
			})
		}
	}

	// 兜底：未登记的路径 404（统一错误体）
	mux.HandleFunc("/", httpx.NotFoundHandler)
	if internal != nil {
		internal.HandleFunc("/", httpx.NotFoundHandler)
	}

	// 可信反向代理（ST_TRUSTED_PROXIES）：只有直连方在其中时才读 X-Real-IP；Load 已校验过格式
	if d.Config != nil {
		if p, err := d.Config.TrustedProxyPrefixes(); err == nil {
			httpx.SetTrustedProxies(p)
		}
	}
	wrap := func(h http.Handler) http.Handler {
		// Observe 在 Recover 外、mux 内：拿得到 panic 转成的 500，也拿得到 ServeMux 填好的 r.Pattern（路由模板）
		return httpx.Chain(h, httpx.RequestMeta, httpx.AccessLog(d.Log), httpx.Observe(metrics.ObserveHTTP), httpx.Recover, httpx.SecurityHeaders)
	}
	public = wrap(mux)
	out := Handlers{Public: public}
	if internal != nil {
		out.Internal = wrap(internal)
	}
	return out
}

// rechargeLookup 给 mockpay 支付页读订单（只读 payment 的 recharge_orders）。
func rechargeLookup(d *app.Deps) paychan.OrderLookup {
	return func(ctx context.Context, orderNo string) (paychan.OrderInfo, error) {
		var amount, userID int64
		var status int16
		err := d.DB.QueryRow(ctx, `SELECT amount, status, user_id FROM recharge_orders WHERE order_no = $1`, orderNo).Scan(&amount, &status, &userID)
		if db.IsNoRows(err) {
			return paychan.OrderInfo{}, paychan.ErrOrderNotFound
		}
		if err != nil {
			return paychan.OrderInfo{}, err
		}
		return paychan.OrderInfo{Amount: money.Micros(amount), Pending: status == enum.RechargePending,
			Status: enum.RechargeStatus(status).String(), Payer: "mock-payer-" + ids.Format(ids.User, userID)}, nil
	}
}

// coreJobs 是不属于任何业务模块的底座任务。
func coreJobs(d *app.Deps) []app.Job {
	return []app.Job{
		{
			Name: "core.ensure_partitions", Proc: app.ProcWorker, Every: 6 * time.Hour,
			Doc: "预建 usage_records、request_meters、listing_stats_5m 的未来分区（0001_init.sql st_ensure_partitions_all）",
			Run: func(ctx context.Context) error { return db.EnsurePartitions(ctx, d.DB) },
		},
	}
}

// Jobs 返回在 proc 进程里跑的全部定时任务（含未实现的，Run 为 nil）。任务名重复时报错。
// ST_MODULES_OFF（Config.ModulesOff）里列出的业务模块不注册定时任务，每个模块打一行日志；底座任务（core.*）不受影响，
// 不认识的模块名只告警、不阻止启动。这是启动级开关，与管理端菜单开关（系统设置 admin_modules）无关。
func Jobs(d *app.Deps, proc app.Process) ([]app.Job, error) {
	off := modulesOff(d)
	var all []app.Job
	all = append(all, coreJobs(d)...)
	for _, m := range modules {
		if m.Jobs == nil {
			continue
		}
		js := m.Jobs(d)
		if off[m.Name] {
			if d.Log != nil {
				// 只列本进程本来会跑的任务（未写 Proc 的归 worker），免得 api / probe 的日志里出现 worker 的任务
				names := make([]string, 0, len(js))
				for _, j := range js {
					if p := j.Proc; p == proc || (p == "" && proc == app.ProcWorker) {
						names = append(names, j.Name)
					}
				}
				if len(names) == 0 {
					continue
				}
				d.Log.Warn("module jobs skipped by ST_MODULES_OFF", "module", m.Name, "process", string(proc), "jobs", strings.Join(names, ","))
			}
			continue
		}
		all = append(all, js...)
	}
	seen := map[string]bool{}
	var out []app.Job
	for _, j := range all {
		if seen[j.Name] {
			return nil, fmt.Errorf("wiring: 定时任务重名 %s", j.Name)
		}
		seen[j.Name] = true
		p := j.Proc
		if p == "" {
			p = app.ProcWorker
		}
		if p == proc {
			out = append(out, j)
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Name < out[k].Name })
	return out, nil
}

// modulesOff 读 ST_MODULES_OFF，返回要跳过定时任务的模块名；不认识的名字告警一次。
func modulesOff(d *app.Deps) map[string]bool {
	if d == nil || d.Config == nil || len(d.Config.ModulesOff) == 0 {
		return nil
	}
	known := map[string]bool{}
	for _, m := range modules {
		known[m.Name] = true
	}
	out := map[string]bool{}
	for _, n := range d.Config.ModulesOff {
		if !known[n] {
			if d.Log != nil {
				d.Log.Warn("ST_MODULES_OFF: unknown module ignored", "module", n)
			}
			continue
		}
		out[n] = true
	}
	return out
}

// SyncHandlers 汇总各模块的引擎同步处理函数。同一 kind 被两个模块认领时报错；值为 nil 的表示已认领、尚未实现，不放进结果。
func SyncHandlers(d *app.Deps) (map[string]outbox.Handler, map[string]string, error) {
	handlers := map[string]outbox.Handler{}
	owners := map[string]string{}
	for _, m := range modules {
		if m.SyncHandlers == nil {
			continue
		}
		for kind, h := range m.SyncHandlers(d) {
			if prev, ok := owners[kind]; ok {
				return nil, nil, fmt.Errorf("wiring: 同步任务 %s 同时被 %s 和 %s 认领", kind, prev, m.Name)
			}
			owners[kind] = m.Name
			if h != nil {
				handlers[kind] = h
			}
		}
	}
	return handlers, owners, nil
}
