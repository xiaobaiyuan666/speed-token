// Package review 是上架审核。
//
// 本包负责：
//
//	接口（「我的卖出」、「上架审核」）：
//	  POST /api/console/sell/listings/{id}/withdraw-review
//	  POST /api/console/sell/assets/{id}/withdraw-review
//	  POST /api/console/sell/listings/{id}/statements-of-fact
//	  GET  /api/console/sell/assets/{id}/reviews（卖家看审核记录，不含审核人与风险标签）
//	  GET  /api/admin/reviews、/api/admin/reviews/{id}
//	  POST /api/admin/reviews/{id}/approve、/reject、/request-info
//	  GET  /api/admin/reviews/auto-summary、/api/admin/listing-audits、/api/admin/paused-reviews；POST /api/admin/reviews/{id}/audit（
//	    抽查由系统出结论，这个接口只留给员工随时「强制暂停」，批量「无问题」已删除）；
//	  POST /api/console/sell/listings/{id}/pause-note（卖家对需复核暂停补充说明）
//	表：listing_reviews（读写经 review/reviewdb，asset 提交、换 Key 时也用它建单）；listing 状态变更调用 asset 包导出的函数，不直接改 listings
//	验真出结论后由 verification 调用本包注册的 AfterVerdict 挂钩：推进审核单并由系统处理（内置流程，没有开关）——
//	  没有例外情形的系统上架、名称不合规的退回补充、第三方模型身份灰区的系统驳回，只有例外转人工（auto_approve.go）；
//	任务 review.listing_followups：免审抽查按抽检结果自动出结论、首个上架采集基线拟合完成后再判（followups.go）
package review

import (
	"net/http"
	"strconv"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/verification"
)

// Register 注册本模块的全部接口，并把 AfterVerdict 挂钩注册给 verification。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	svc := &Service{d: d}
	verification.SetHooks(verification.Hooks{AfterVerdict: svc.AfterVerdict})

	r.Seller("POST /api/console/sell/listings/{id}/withdraw-review", withdrawListing(d))
	r.Seller("POST /api/console/sell/assets/{id}/withdraw-review", withdrawAsset(d))
	r.Seller("POST /api/console/sell/listings/{id}/statements-of-fact", statementsOfFact(d))

	r.Console("GET /api/console/sell/assets/{id}/reviews", sellerAssetReviews(d))

	r.Admin("GET /api/admin/reviews", app.Operator, listReviews(d))
	// 免审统计、免审抽查、需复核暂停的复核单
	r.Admin("GET /api/admin/reviews/auto-summary", app.Operator, autoSummary(d))
	r.Admin("GET /api/admin/listing-audits", app.Operator, listAudits(d))
	r.Admin("POST /api/admin/reviews/{id}/audit", app.Operator, decideAudit(d))
	r.Admin("GET /api/admin/paused-reviews", app.Operator, pausedReviews(d))
	r.Seller("POST /api/console/sell/listings/{id}/pause-note", sellerPauseNoteHandler(d))
	r.Admin("GET /api/admin/reviews/{id}", app.Operator, getReview(d))
	r.Admin("POST /api/admin/reviews/{id}/approve", app.Operator, decide(d, "review.approve", approve))
	r.Admin("POST /api/admin/reviews/{id}/reject", app.Operator, decide(d, "review.reject", reject))
	r.Admin("POST /api/admin/reviews/{id}/request-info", app.Operator, decide(d, "review.request_info", requestInfo))
}

// Jobs 返回本模块的定时任务。worker、probe 进程不调 Register，AfterVerdict 挂钩在这里也注册一次（验真在 probe 里出结论）。
func Jobs(d *app.Deps) []app.Job {
	svc := &Service{d: d}
	verification.SetHooks(verification.Hooks{AfterVerdict: svc.AfterVerdict})
	every := 10 * time.Minute
	if d.Config != nil && d.Config.IsDev() {
		every = 30 * time.Second
	}
	return []app.Job{{Name: "review.listing_followups", Proc: app.ProcWorker, Every: every,
		Doc: "D84：免审抽查到期按抽检结果自动出结论（只有暂停、违规下架的交给暂停流程）；首个上架采集基线拟合完成后再判一次",
		Run: svc.RunFollowups}}
}

// SyncHandlers 返回本模块负责的引擎同步任务处理函数。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }

// NewService 返回审核服务（测试与其他模块直接调用 AfterVerdict 用）。
func NewService(d *app.Deps) *Service { return &Service{d: d} }

func itoa(n int) string { return strconv.Itoa(n) }

func nowOf(d *app.Deps) time.Time {
	if d != nil && d.Clock != nil {
		return d.Clock.Now().UTC()
	}
	return time.Now().UTC()
}
