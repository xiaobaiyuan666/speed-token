package verification

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// selfTestKind 是自测的对外 ID 前缀（本模块自有）。
const selfTestKind ids.Kind = "vst"

// API 是本模块的 HTTP 处理函数。
type API struct {
	S *Service
	// SelfTestWait 是自测接口同步等待结果的上限，超时返回 202 和排队状态
	SelfTestWait time.Duration
}

func (a *API) wait() time.Duration {
	if a.SelfTestWait > 0 {
		return a.SelfTestWait
	}
	return 30 * time.Second
}

func userID(r *http.Request) (int64, error) {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return uid, nil
}

func staffID(r *http.Request) int64 {
	if s := auth.StaffSession(r.Context()); s != nil {
		return s.SubjectID
	}
	return 0
}

// readOptionalJSON 允许空请求体。
func readOptionalJSON(w http.ResponseWriter, r *http.Request, v any) error {
	if r.ContentLength == 0 && r.Header.Get("Transfer-Encoding") == "" {
		return nil
	}
	err := httpx.ReadJSON(w, r, v, 64<<10)
	if e := httpx.AsError(err); err != nil && e.Message == "请求体为空" {
		return nil
	}
	return err
}

// ownedListing 读挂牌并校验归属；不属于本人按不存在处理（不泄露他人挂牌）。
func ownedListing(ctx context.Context, q db.Querier, listingID, uid int64, lock bool) (*listingCtx, error) {
	sql := `SELECT seller_id FROM listings WHERE id = $1`
	if lock {
		sql += ` FOR UPDATE`
	}
	var seller int64
	if err := q.QueryRow(ctx, sql, listingID).Scan(&seller); err != nil {
		if db.IsNoRows(err) {
			return nil, httpx.NotFound("挂牌不存在")
		}
		return nil, err
	}
	if seller != uid {
		return nil, httpx.NotFound("挂牌不存在")
	}
	return loadListing(ctx, q, listingID)
}

// ---- 用户控制台 ----

// ListingProgress 是验真进度里的一张挂牌卡片。
type ListingProgress struct {
	ListingID string             `json:"listing_id"`
	ModelCode string             `json:"model_code"`
	ShortCode string             `json:"short_code"`
	Status    enum.ListingStatus `json:"status"`
	SourceTag enum.SourceTag     `json:"source_tag"`
	Report    *ReportView        `json:"report"`
}

// AssetProgress 是 GET /sell/assets/{id}/verification-progress 的响应。
type AssetProgress struct {
	AssetID             string            `json:"asset_id"`
	Listings            []ListingProgress `json:"listings"`
	TokenBudget         int64             `json:"token_budget"`
	CostBorneByPlatform bool              `json:"cost_borne_by_platform"`
	Running             bool              `json:"running"`
}

func (a *API) progress(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	assetID, err := httpx.PathID(r, "id", ids.Asset)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var seller int64
	if err := a.S.DB.QueryRow(ctx, `SELECT seller_id FROM assets WHERE id = $1 AND deleted_at IS NULL`, assetID).Scan(&seller); err != nil {
		if db.IsNoRows(err) {
			return httpx.NotFound("资产不存在")
		}
		return err
	}
	if seller != uid {
		return httpx.NotFound("资产不存在")
	}
	rows, err := a.S.DB.Query(ctx, `
		SELECT l.id, l.model_code, l.short_code, l.status, l.source_tag, rep.id
		  FROM listings l
		  LEFT JOIN LATERAL (SELECT r.id FROM verification_reports r WHERE r.listing_id = l.id AND r.trigger IN ($2, $3, $4)
		                      ORDER BY r.created_at DESC LIMIT 1) rep ON true
		 WHERE l.asset_id = $1
		 ORDER BY l.created_at, l.id`, assetID, enum.TriggerListing, enum.TriggerChange, enum.TriggerManual)
	if err != nil {
		return err
	}
	type row struct {
		lp  ListingProgress
		rep *int64
	}
	var list []row
	for rows.Next() {
		var x row
		var lid int64
		var st, src int16
		if err := rows.Scan(&lid, &x.lp.ModelCode, &x.lp.ShortCode, &st, &src, &x.rep); err != nil {
			rows.Close()
			return err
		}
		x.lp.ListingID, x.lp.Status, x.lp.SourceTag = ids.Format(ids.Listing, lid), enum.ListingStatus(st), enum.SourceTag(src)
		list = append(list, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	p := a.S.params(ctx)
	out := AssetProgress{AssetID: ids.Format(ids.Asset, assetID), Listings: []ListingProgress{}, TokenBudget: p.VerifyTokenBudget, CostBorneByPlatform: true}
	for _, x := range list {
		if x.rep != nil {
			rep, err := getReport(ctx, a.S.DB, *x.rep)
			if err != nil {
				return err
			}
			v := sellerView(rep)
			x.lp.Report = &v
			if rep.State == StateQueued || rep.State == StateRunning {
				out.Running = true
			}
		}
		out.Listings = append(out.Listings, x.lp)
	}
	httpx.OK(w, out)
	return nil
}

// Quota 是卖家申请重新验真的额度（到上限时置灰并显示下次可提交的时间）。
type Quota struct {
	DailyMax        int64      `json:"daily_max"`
	Used            int64      `json:"used"`
	NextAvailableAt *time.Time `json:"next_available_at"`
}

// ReportList 是报告列表（分页外形 + 额度）。
type ReportList struct {
	httpx.List[ReportView]
	Quota   Quota        `json:"quota"`
	Recheck RecheckState `json:"recheck"`
}

// 付费重测从打开确认框到提交期间可能发生自动恢复、转人工或另一端提交。
// revision 仅用于比较，权限、挂牌状态和额度仍在提交事务中另行校验。
type RecheckState struct {
	Revision    string             `json:"revision"`
	Status      enum.ListingStatus `json:"status"`
	PausedAt    *time.Time         `json:"paused_at"`
	PauseReason *string            `json:"pause_reason"`
	Busy        bool               `json:"busy"`
}

func sellerRecheckState(ctx context.Context, q db.Querier, lid, seller int64) (RecheckState, error) {
	var state RecheckState
	err := q.QueryRow(ctx, `SELECT l.status,l.paused_at,l.pause_reason,
		md5(jsonb_build_array(l.id,l.seller_id,l.status,extract(epoch FROM l.status_changed_at),
			extract(epoch FROM l.paused_at),l.pause_reason,l.paused_by,a.current_version_id,
			r.id,r.state,t.human_reason IS NOT NULL)::text),
		EXISTS (SELECT 1 FROM verification_reports WHERE listing_id=l.id AND state IN (1,2))
		FROM listings l JOIN assets a ON l.asset_id=a.id AND a.seller_id=l.seller_id
		LEFT JOIN listing_auto_retests t ON t.listing_id=l.id AND t.paused_at=l.paused_at AND t.pause_reason=l.pause_reason
		LEFT JOIN LATERAL (SELECT id,state FROM verification_reports WHERE listing_id=l.id ORDER BY created_at DESC,id DESC LIMIT 1) r ON true
		WHERE l.id=$1 AND l.seller_id=$2`, lid, seller).Scan(&state.Status, &state.PausedAt, &state.PauseReason, &state.Revision, &state.Busy)
	if db.IsNoRows(err) {
		return state, httpx.NotFound("挂牌不存在")
	}
	return state, err
}

func sellerQuota(ctx context.Context, q db.Querier, listingID int64, max int64) (Quota, error) {
	qt := Quota{DailyMax: max}
	var oldest *time.Time
	err := q.QueryRow(ctx, `SELECT count(*), min(created_at) FROM verification_reports
		WHERE listing_id = $1 AND requested_by_type = $2 AND trigger = $3 AND created_at > now() - interval '24 hours'`,
		listingID, enum.ActorUser, enum.TriggerManual).Scan(&qt.Used, &oldest)
	if err != nil {
		return qt, err
	}
	if qt.Used >= max && oldest != nil {
		t := oldest.Add(24 * time.Hour).UTC()
		qt.NextAvailableAt = &t
	}
	return qt, nil
}

func (a *API) listForSeller(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	lid, err := httpx.PathID(r, "id", ids.Listing)
	if err != nil {
		return err
	}
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	if _, err := ownedListing(ctx, a.S.DB, lid, uid, false); err != nil {
		return err
	}
	state, err := sellerRecheckState(ctx, a.S.DB, lid, uid)
	if err != nil {
		return err
	}
	var total int64
	if err := a.S.DB.QueryRow(ctx, `SELECT count(*) FROM verification_reports WHERE listing_id = $1`, lid).Scan(&total); err != nil {
		return err
	}
	rows, err := a.S.DB.Query(ctx, `SELECT `+reportCols+` FROM verification_reports r WHERE r.listing_id = $1
		ORDER BY r.created_at DESC, r.id DESC LIMIT $2 OFFSET $3`, lid, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	var items []ReportView
	for rows.Next() {
		rep, err := scanReport(rows)
		if err != nil {
			rows.Close()
			return err
		}
		items = append(items, sellerView(rep))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	p := a.S.params(ctx)
	qt, err := sellerQuota(ctx, a.S.DB, lid, p.VerifyDailyMax)
	if err != nil {
		return err
	}
	httpx.OK(w, ReportList{List: httpx.NewList(items, total, pg), Quota: qt, Recheck: state})
	return nil
}

type requestBody struct {
	Note string `json:"note"`
}

// sellerEligible：卖家申请重新验真的状态条件。
func sellerEligible(l *listingCtx) error {
	switch l.Status {
	case enum.ListingListed:
		return nil
	case enum.ListingPaused:
		switch {
		case l.PausedBy == enum.PausedBySeller || l.PauseReason == enum.PauseSeller:
			return httpx.Conflict("卖家主动暂停的挂牌直接恢复即可，无需重新验真")
		case l.PauseReason == enum.PauseSellerFrozen || l.PauseReason == enum.PauseAccountDisabled:
			return httpx.E(httpx.CodeForbidden, "卖出能力已被冻结，不能申请重新验真")
		case l.PauseReason == enum.PausePriceCap:
			return httpx.Conflict("挂牌价高于限价上限，请先调整价格")
		}
		return nil
	case enum.ListingVerifying:
		return httpx.Conflict("验真进行中")
	case enum.ListingPendingReview:
		return httpx.Conflict("审核中的挂牌由运营安排重新验真")
	}
	return httpx.Conflict("当前状态不能申请重新验真，请修改后重新提交")
}

func (a *API) sellerRequest(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	lid, err := httpx.PathID(r, "id", ids.Listing)
	if err != nil {
		return err
	}
	var body struct {
		requestBody
		ExpectedRevision *string `json:"expected_revision"`
	}
	if err := readOptionalJSON(w, r, &body); err != nil {
		return err
	}
	if utf8.RuneCountInString(body.Note) > 500 {
		return httpx.BadRequest("说明不超过 500 字")
	}
	ctx := r.Context()
	p := a.S.params(ctx)
	var repID int64
	err = db.InTx(ctx, a.S.DB, func(tx pgx.Tx) error {
		l, err := ownedListing(ctx, tx, lid, uid, true)
		if err != nil {
			return err
		}
		if err := sellerEligible(l); err != nil {
			return err
		}
		if body.ExpectedRevision != nil {
			current, err := sellerRecheckState(ctx, tx, lid, uid)
			if err != nil {
				return err
			}
			if current.Busy || current.Revision != *body.ExpectedRevision {
				return httpx.Conflict("挂牌或验真进度有变化，请刷新后再确认费用")
			}
		}
		qt, err := sellerQuota(ctx, tx, lid, p.VerifyDailyMax)
		if err != nil {
			return err
		}
		if qt.Used >= p.VerifyDailyMax {
			msg := fmt.Sprintf("每 24 小时最多申请 %d 次重新验真", p.VerifyDailyMax)
			if qt.NextAvailableAt != nil {
				msg += "，下次可申请时间 " + qt.NextAvailableAt.Format(time.RFC3339)
			}
			return httpx.E(httpx.CodeTooManyRequests, msg)
		}
		repID, err = Start(ctx, tx, StartInput{ListingID: lid, Trigger: enum.TriggerManual, Scope: ScopeFull, RequestedByType: enum.ActorUser,
			RequestedBy: uid, Note: body.Note,
			// 卖家不能把后台正在恢复的任务替换成收费申请。原在售挂牌接口保留例行抽检让位的行为。
			ReplaceQueuedSampling: l.Status == enum.ListingListed && body.ExpectedRevision == nil})
		if errors.Is(err, ErrActive) {
			return httpx.Conflict("该挂牌已有进行中的验真")
		}
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "verification.request", ObjectType: "listing", ObjectID: ids.Format(ids.Listing, lid),
			After: map[string]any{"report_id": ids.Format(ids.VerifyReport, repID)}})
	})
	if err != nil {
		return err
	}
	rep, err := getReport(ctx, a.S.DB, repID)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, sellerView(rep))
	return nil
}

// SelfTestView 是自测的响应。
type SelfTestView struct {
	ID         string          `json:"id"`
	ListingID  string          `json:"listing_id"`
	State      string          `json:"state"` // queued / running / done / error
	Stream     bool            `json:"stream"`
	Result     *SelfTestResult `json:"result"`
	CreatedAt  time.Time       `json:"created_at"`
	FinishedAt *time.Time      `json:"finished_at"`
}

var selfTestStates = map[int16]string{1: "queued", 2: "running", 3: "done", 4: "error"}

func getSelfTest(ctx context.Context, q db.Querier, id int64) (*SelfTestView, int64, int64, error) {
	var v SelfTestView
	var lid, seller int64
	var st int16
	var res []byte
	err := q.QueryRow(ctx, `SELECT listing_id, seller_id, state, stream, result, created_at, finished_at FROM verification_self_tests WHERE id = $1`, id).
		Scan(&lid, &seller, &st, &v.Stream, &res, &v.CreatedAt, &v.FinishedAt)
	if err != nil {
		return nil, 0, 0, err
	}
	v.CreatedAt, v.FinishedAt = v.CreatedAt.UTC(), utc(v.FinishedAt)
	v.ID, v.ListingID, v.State = ids.Format(selfTestKind, id), ids.Format(ids.Listing, lid), selfTestStates[st]
	if len(res) > 0 {
		var sr SelfTestResult
		if json.Unmarshal(res, &sr) == nil {
			v.Result = &sr
		}
	}
	return &v, lid, seller, nil
}

type selfTestBody struct {
	Prompt string `json:"prompt"`
	Stream bool   `json:"stream"`
}

func (a *API) selfTest(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	lid, err := httpx.PathID(r, "id", ids.Listing)
	if err != nil {
		return err
	}
	var body selfTestBody
	if err := readOptionalJSON(w, r, &body); err != nil {
		return err
	}
	if utf8.RuneCountInString(body.Prompt) > 2000 {
		return httpx.BadRequest("测试内容不超过 2000 字")
	}
	ctx := r.Context()
	p := a.S.params(ctx)
	id := ids.New()
	err = db.InTx(ctx, a.S.DB, func(tx pgx.Tx) error {
		l, err := ownedListing(ctx, tx, lid, uid, true)
		if err != nil {
			return err
		}
		if l.Status != enum.ListingListed {
			return httpx.Conflict("只有已上架的挂牌可以自测")
		}
		var engineState int16
		if err := tx.QueryRow(ctx, `SELECT engine_state FROM listings WHERE id = $1`, lid).Scan(&engineState); err != nil {
			return err
		}
		if engineState != enum.EngineActive {
			return httpx.Conflict("上架生效中，请稍后再试")
		}
		var used int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM verification_self_tests WHERE listing_id = $1 AND created_at > now() - interval '24 hours'`, lid).Scan(&used); err != nil {
			return err
		}
		if used >= p.SelfTestDailyMax {
			return httpx.E(httpx.CodeTooManyRequests, fmt.Sprintf("每个挂牌每日最多自测 %d 次", p.SelfTestDailyMax))
		}
		_, err = tx.Exec(ctx, `INSERT INTO verification_self_tests (id, listing_id, seller_id, stream, prompt) VALUES ($1, $2, $3, $4, $5)`,
			id, lid, uid, body.Stream, nullStr(strings.TrimSpace(body.Prompt)))
		return err
	})
	if err != nil {
		return err
	}
	deadline := time.Now().Add(a.wait())
	for {
		v, _, _, err := getSelfTest(ctx, a.S.DB, id)
		if err != nil {
			return err
		}
		if v.State == "done" || v.State == "error" {
			httpx.OK(w, v)
			return nil
		}
		if time.Now().After(deadline) {
			httpx.WriteJSON(w, http.StatusAccepted, v)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (a *API) getSelfTest(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	lid, err := httpx.PathID(r, "id", ids.Listing)
	if err != nil {
		return err
	}
	tid, err := httpx.PathID(r, "test_id", selfTestKind)
	if err != nil {
		return err
	}
	v, tl, seller, err := getSelfTest(r.Context(), a.S.DB, tid)
	if db.IsNoRows(err) || (err == nil && (tl != lid || seller != uid)) {
		return httpx.NotFound("自测记录不存在")
	}
	if err != nil {
		return err
	}
	httpx.OK(w, v)
	return nil
}

// ---- 管理端 ----

const listingRefCols = `l.id, l.model_code, l.short_code, l.status, l.pause_reason, l.verify_status, l.source_tag, l.seller_id, l.asset_id, a.name, a.base_host, l.upstream_model`

func scanListingRef(sc func(dest ...any) error) (*ListingRef, error) {
	var lid, seller, asset int64
	var st, vs, src int16
	ref := &ListingRef{}
	if err := sc(&lid, &ref.ModelCode, &ref.ShortCode, &st, &ref.PauseReason, &vs, &src, &seller, &asset, &ref.AssetName, &ref.BaseHost, &ref.UpstreamModel); err != nil {
		return nil, err
	}
	ref.ID, ref.Status, ref.VerifyStatus, ref.SourceTag = ids.Format(ids.Listing, lid), enum.ListingStatus(st), enum.VerifyStatus(vs), enum.SourceTag(src)
	ref.SellerID, ref.AssetID = ids.Format(ids.User, seller), ids.Format(ids.Asset, asset)
	return ref, nil
}

func listingRef(ctx context.Context, q db.Querier, listingID int64) (*ListingRef, error) {
	row := q.QueryRow(ctx, `SELECT `+listingRefCols+` FROM listings l JOIN assets a ON a.id = l.asset_id WHERE l.id = $1`, listingID)
	return scanListingRef(row.Scan)
}

func (a *API) adminList(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	where := []string{"true"}
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(args))))
	}
	if s := q.Get("listing_id"); s != "" {
		id, err := ids.Parse(ids.Listing, s)
		if err != nil {
			return httpx.BadRequest("listing_id 不合法")
		}
		add("r.listing_id = ?", id)
	}
	if s := q.Get("seller_id"); s != "" {
		id, err := ids.Parse(ids.User, s)
		if err != nil {
			return httpx.BadRequest("seller_id 不合法")
		}
		add("l.seller_id = ?", id)
	}
	if s := q.Get("model_code"); s != "" {
		add("l.model_code = ?", s)
	}
	if s := q.Get("state"); s != "" {
		st, ok := ParseState(s)
		if !ok {
			return httpx.BadRequest("state 取 queued、running、finished、cancelled、error")
		}
		add("r.state = ?", st)
	}
	if s := q.Get("verdict"); s != "" {
		v, err := enum.ParseVerdict(s)
		if err != nil {
			return httpx.BadRequest("verdict 取 pass、fail、gray")
		}
		add("r.verdict = ?", v)
	}
	if s := q.Get("trigger"); s != "" {
		v, err := enum.ParseVerifyTrigger(s)
		if err != nil {
			return httpx.BadRequest("trigger 不合法")
		}
		add("r.trigger = ?", v)
	}
	if s := q.Get("scope"); s != "" {
		v, ok := ParseScope(s)
		if !ok {
			return httpx.BadRequest("scope 不合法")
		}
		add("r.scope = ?", v)
	}
	if q.Get("gray_pending") == "true" {
		where = append(where, fmt.Sprintf("r.verdict = %d AND r.decision IS NULL", enum.VerdictGray))
	}
	if s := q.Get("from"); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return httpx.BadRequest("from 必须是 RFC3339 时间")
		}
		add("r.created_at >= ?", t)
	}
	if s := q.Get("to"); s != "" {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return httpx.BadRequest("to 必须是 RFC3339 时间")
		}
		add("r.created_at < ?", t)
	}
	ctx := r.Context()
	cond := strings.Join(where, " AND ")
	from := ` FROM verification_reports r JOIN listings l ON l.id = r.listing_id JOIN assets a ON a.id = l.asset_id WHERE ` + cond
	var total int64
	if err := a.S.DB.QueryRow(ctx, `SELECT count(*)`+from, args...).Scan(&total); err != nil {
		return err
	}
	args = append(args, pg.PageSize, pg.Offset())
	rows, err := a.S.DB.Query(ctx, `SELECT `+reportCols+`, `+listingRefCols+from+
		fmt.Sprintf(` ORDER BY (r.verdict = %d AND r.decision IS NULL) DESC, r.created_at DESC, r.id DESC LIMIT $%d OFFSET $%d`, enum.VerdictGray, len(args)-1, len(args)), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []AdminReportView
	for rows.Next() {
		rep, ref, err := scanReportWithListing(rows)
		if err != nil {
			return err
		}
		v := adminView(rep, ref)
		// 列表不带逐项原始数据，详情接口再给
		for i := range v.Groups {
			v.Groups[i].Checks, v.Groups[i].Round1 = nil, nil
		}
		items = append(items, v)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, pg))
	return nil
}

// scanReportWithListing 扫描 reportCols + listingRefCols。
func scanReportWithListing(rows pgx.Rows) (*reportRow, *ListingRef, error) {
	var lid, seller, asset int64
	var st, vs, src int16
	lr := &ListingRef{}
	rep, err := scanReport(rowScanner{rows: rows, extra: []any{&lid, &lr.ModelCode, &lr.ShortCode, &st, &lr.PauseReason, &vs, &src, &seller, &asset,
		&lr.AssetName, &lr.BaseHost, &lr.UpstreamModel}})
	if err != nil {
		return nil, nil, err
	}
	lr.ID, lr.Status, lr.VerifyStatus, lr.SourceTag = ids.Format(ids.Listing, lid), enum.ListingStatus(st), enum.VerifyStatus(vs), enum.SourceTag(src)
	lr.SellerID, lr.AssetID = ids.Format(ids.User, seller), ids.Format(ids.Asset, asset)
	return rep, lr, nil
}

// rowScanner 让 scanReport 读完报告列后接着读额外的列。
type rowScanner struct {
	rows  pgx.Rows
	extra []any
}

func (s rowScanner) Scan(dest ...any) error { return s.rows.Scan(append(dest, s.extra...)...) }

func (a *API) adminGet(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.VerifyReport)
	if err != nil {
		return err
	}
	ctx := r.Context()
	rep, err := getReport(ctx, a.S.DB, id)
	if db.IsNoRows(err) {
		return httpx.NotFound("验真报告不存在")
	}
	if err != nil {
		return err
	}
	ref, err := listingRef(ctx, a.S.DB, rep.ListingID)
	if err != nil {
		return err
	}
	httpx.OK(w, adminView(rep, ref))
	return nil
}

type adminTriggerBody struct {
	ListingID string `json:"listing_id"`
	Scope     string `json:"scope"`
	Note      string `json:"note"`
}

func (a *API) adminTrigger(w http.ResponseWriter, r *http.Request) error {
	var body adminTriggerBody
	if err := httpx.ReadJSON(w, r, &body, 64<<10); err != nil {
		return err
	}
	lid, err := ids.Parse(ids.Listing, body.ListingID)
	if err != nil {
		return httpx.BadRequest("listing_id 不合法")
	}
	scope := ScopeFull
	if body.Scope != "" {
		s, ok := ParseScope(body.Scope)
		if !ok || (s != ScopeFull && s != ScopeIdentity && s != ScopeMeter) {
			return httpx.BadRequest("scope 只能是 full、identity、meter")
		}
		scope = s
	}
	if utf8.RuneCountInString(body.Note) > 500 {
		return httpx.BadRequest("备注不超过 500 字")
	}
	ctx := r.Context()
	sid := staffID(r)
	var repID int64
	err = db.InTx(ctx, a.S.DB, func(tx pgx.Tx) error {
		var st int16
		if err := tx.QueryRow(ctx, `SELECT status FROM listings WHERE id = $1 FOR UPDATE`, lid).Scan(&st); err != nil {
			if db.IsNoRows(err) {
				return httpx.NotFound("挂牌不存在")
			}
			return err
		}
		switch st {
		case enum.ListingVerifying, enum.ListingPendingReview, enum.ListingListed, enum.ListingPaused:
		default:
			return httpx.Conflict("当前挂牌状态不能触发验真")
		}
		trigger := enum.TriggerManual
		if st == enum.ListingVerifying {
			trigger = enum.TriggerListing // 上架验真出错（通道不可用）后由运营重新发起
		}
		repID, err = Start(ctx, tx, StartInput{ListingID: lid, Trigger: trigger, Scope: scope, RequestedByType: enum.ActorStaff, RequestedBy: sid,
			Note: body.Note, ReplaceQueuedSampling: true})
		if errors.Is(err, ErrActive) {
			return httpx.Conflict("该挂牌已有进行中的验真")
		}
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "verification.trigger", ObjectType: "listing", ObjectID: ids.Format(ids.Listing, lid),
			After: map[string]any{"report_id": ids.Format(ids.VerifyReport, repID), "scope": scope.Code(), "note": body.Note}})
	})
	if err != nil {
		return err
	}
	rep, err := getReport(ctx, a.S.DB, repID)
	if err != nil {
		return err
	}
	ref, err := listingRef(ctx, a.S.DB, lid)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, adminView(rep, ref))
	return nil
}

type decideBody struct {
	Decision string `json:"decision"` // approve | reject
	Reason   string `json:"reason"`
}

func (a *API) adminDecide(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.VerifyReport)
	if err != nil {
		return err
	}
	var body decideBody
	if err := httpx.ReadJSON(w, r, &body, 64<<10); err != nil {
		return err
	}
	var decision int16
	switch body.Decision {
	case "approve", "approved", "pass":
		decision = enum.ApprovalApproved
	case "reject", "rejected":
		decision = enum.ApprovalRejected
	default:
		return httpx.BadRequest("decision 只能是 approve 或 reject")
	}
	reason := strings.TrimSpace(body.Reason)
	if utf8.RuneCountInString(reason) < 2 || utf8.RuneCountInString(reason) > 1000 {
		return httpx.BadRequest("裁决理由必填（2–1000 字）")
	}
	ctx := r.Context()
	sid := staffID(r)
	if sid == 0 {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	err = db.InTx(ctx, a.S.DB, func(tx pgx.Tx) error { return DecideGray(ctx, tx, id, decision, reason, sid) })
	if err != nil {
		return err
	}
	rep, err := getReport(ctx, a.S.DB, id)
	if err != nil {
		return err
	}
	ref, err := listingRef(ctx, a.S.DB, rep.ListingID)
	if err != nil {
		return err
	}
	httpx.OK(w, adminView(rep, ref))
	return nil
}

// DecideGray 在调用方事务里登记灰区报告的裁决（放行 / 不予放行，理由必填已由调用方校验）：写报告裁决、
// 放行且挂牌在复验中时恢复「已验真」、写审计 verification.decide、给卖家发通知。
// 上架审核「放行灰区并上架 / 驳回」与验真页单独裁决共用。
func DecideGray(ctx context.Context, tx pgx.Tx, id int64, decision int16, reason string, sid int64) error {
	return decideGray(ctx, tx, id, decision, reason, sid, true)
}

// DecideGraySystem 由系统登记灰区裁决（第三方挂牌上架验真身份灰区系统驳回、首个上架采集基线自动启用）：
// decided_by = 0，审计记系统；不单独发「复核结论」站内信（审核单的结论通知里已经写明）。
func DecideGraySystem(ctx context.Context, tx pgx.Tx, id int64, decision int16, reason string) error {
	return decideGray(ctx, tx, id, decision, reason, 0, false)
}

func decideGray(ctx context.Context, tx pgx.Tx, id int64, decision int16, reason string, sid int64, notice bool) error {
	var state State
	var verdict, dec *int16
	var lid int64
	if err := tx.QueryRow(ctx, `SELECT state, verdict, decision, listing_id FROM verification_reports WHERE id = $1 FOR UPDATE`, id).
		Scan(&state, &verdict, &dec, &lid); err != nil {
		if db.IsNoRows(err) {
			return httpx.NotFound("验真报告不存在")
		}
		return err
	}
	if state != StateFinished || verdict == nil || *verdict != enum.VerdictGray {
		if verdict != nil && *verdict == enum.VerdictFail {
			return httpx.Conflict("必过项失败的报告不能裁决放行")
		}
		return httpx.Conflict("只有已完成的灰区报告需要裁决")
	}
	if dec != nil {
		return httpx.Conflict("该报告已裁决")
	}
	if _, err := tx.Exec(ctx, `UPDATE verification_reports SET decision = $2, decision_note = $3, decided_by = $4, decided_at = now(), updated_at = now()
		WHERE id = $1`, id, decision, reason, sid); err != nil {
		return err
	}
	var seller int64
	var lst, vs int16
	if err := tx.QueryRow(ctx, `SELECT status, verify_status, seller_id FROM listings WHERE id = $1 FOR UPDATE`, lid).Scan(&lst, &vs, &seller); err != nil {
		return err
	}
	if decision == enum.ApprovalApproved && (lst == enum.ListingListed || lst == enum.ListingPendingReview) && vs == enum.VerifyRechecking {
		if _, err := tx.Exec(ctx, `UPDATE listings SET verify_status = $2, last_verified_at = now(), last_report_id = $3, updated_at = now() WHERE id = $1`,
			lid, enum.VerifyVerified, id); err != nil {
			return err
		}
	}
	e := audit.Entry{Action: "verification.decide", ObjectType: "verification_report", ObjectID: ids.Format(ids.VerifyReport, id),
		Before: map[string]any{"decision": nil}, After: map[string]any{"decision": enum.ApprovalStatus(decision).Code(), "reason": reason}}
	if sid == 0 {
		e.ActorType = enum.ActorSystem
	}
	if err := audit.Write(ctx, tx, e); err != nil {
		return err
	}
	if !notice {
		return nil
	}
	title := "模型一致性复核结论：放行"
	if decision == enum.ApprovalRejected {
		title = "模型一致性复核结论：不予放行"
	}
	return currentHooks().Notify(ctx, tx, Notice{UserID: seller, Event: "verification_decided", Title: title,
		Body: "挂牌 " + ids.Format(ids.Listing, lid) + " 的验真复核结论：" + reason})
}

func (a *API) adminRerun(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.VerifyReport)
	if err != nil {
		return err
	}
	var body requestBody
	if err := readOptionalJSON(w, r, &body); err != nil {
		return err
	}
	ctx := r.Context()
	sid := staffID(r)
	var newID, lid int64
	err = db.InTx(ctx, a.S.DB, func(tx pgx.Tx) error {
		var state State
		var scope Scope
		var verdict *int16
		if err := tx.QueryRow(ctx, `SELECT state, scope, verdict, listing_id FROM verification_reports WHERE id = $1`, id).Scan(&state, &scope, &verdict, &lid); err != nil {
			if db.IsNoRows(err) {
				return httpx.NotFound("验真报告不存在")
			}
			return err
		}
		if state != StateFinished && state != StateError {
			return httpx.Conflict("报告尚未完成，不能加测")
		}
		var st int16
		if err := tx.QueryRow(ctx, `SELECT status FROM listings WHERE id = $1 FOR UPDATE`, lid).Scan(&st); err != nil {
			return err
		}
		switch st {
		case enum.ListingVerifying, enum.ListingPendingReview, enum.ListingListed, enum.ListingPaused:
		default:
			return httpx.Conflict("当前挂牌状态不能加测")
		}
		newScope := scope
		if verdict != nil && *verdict == enum.VerdictGray {
			newScope = ScopeIdentity // 灰区加测：换题再跑一轮模型身份组
		}
		trigger := enum.TriggerManual
		if st == enum.ListingVerifying {
			trigger, newScope = enum.TriggerListing, ScopeFull
		}
		newID, err = Start(ctx, tx, StartInput{ListingID: lid, Trigger: trigger, Scope: newScope, RequestedByType: enum.ActorStaff, RequestedBy: sid,
			RetestOf: id, Note: body.Note, ReplaceQueuedSampling: true})
		if errors.Is(err, ErrActive) {
			return httpx.Conflict("该挂牌已有进行中的验真")
		}
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "verification.rerun", ObjectType: "verification_report", ObjectID: ids.Format(ids.VerifyReport, id),
			After: map[string]any{"report_id": ids.Format(ids.VerifyReport, newID), "scope": newScope.Code()}})
	})
	if err != nil {
		return err
	}
	rep, err := getReport(ctx, a.S.DB, newID)
	if err != nil {
		return err
	}
	ref, err := listingRef(ctx, a.S.DB, lid)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, adminView(rep, ref))
	return nil
}

var reVersion = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
