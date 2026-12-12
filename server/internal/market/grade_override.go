package market

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 卖家等级的人工临时调整与申诉更正的剔除时段。
//
// 人工调整：运营或超管发起（目标只能是优选 / 正常 / 观察，1～30 天，理由卖家能看到）。超管发起或单管理员模式下发起即生效
// （记 approval.one_step）；多名员工时运营发起的仍由超管审批（审批人 ≠ 发起人）。生效时起算有效期，到期或撤销立即回到公式结果；
// 待审批 7 天没处理自动作废（只剩多员工模式与 升级前的存量）。seller_grades.grade 是生效等级，
// formula_grade 是公式结果。硬规则不能被调高：公式结果为暂停（冻结、退出、账号禁用），或因经确认的违规进入观察时，
// 调整目标不能高于它；发起、审批都按实时数据重算这个卖家再判断（底层判定解除或移出窗口后马上就能调，审批时按实时明细写库）；生效中遇到硬规则自动结束。
//
// 剔除时段：申诉更正时复核通过的 exclude_from ～ exclude_to，在 ComputeGrades 里按指标去掉那段时间的样本
// （挂牌类申诉只去掉该挂牌，等级类申诉去掉该卖家全部挂牌）。

// 调整状态（seller_grade_overrides.status）。
const (
	OverridePending  int16 = 1
	OverrideActive   int16 = 2
	OverrideRejected int16 = 3
	OverrideEnded    int16 = 4
	OverrideVoid     int16 = 5
)

var overrideStatusCodes = map[int16]string{OverridePending: "pending", OverrideActive: "active", OverrideRejected: "rejected",
	OverrideEnded: "ended", OverrideVoid: "void"}

// MaxOverrideDays 是人工调整的最长有效期（等级按 30 天窗口每天重算，再长就等于长期绕开公式）。
const MaxOverrideDays = 30

// OverridePendingTTL 是待审批调整自动作废的时限。
const OverridePendingTTL = 7 * 24 * time.Hour

// periodCriteria 是可以按时段剔除的指标（争议成立比例与成立笔数同一组数据，随 dispute_upheld 一起剔除）。
var periodCriteria = map[string]bool{CritSuccess: true, CritMeter: true, CritSampling: true, CritDisputeUpheld: true}

// ---- 剔除时段 ----

// periodEx 是一个指标要剔除的时段：四个等长数组传给 unnest（lid = 0 表示该卖家全部挂牌）。
type periodEx struct {
	sid, lid []int64
	from, to []time.Time
}

func (p *periodEx) args() []any {
	if p == nil {
		return []any{[]int64{}, []int64{}, []time.Time{}, []time.Time{}}
	}
	return []any{p.sid, p.lid, p.from, p.to}
}

// periodHit 返回「这一行落在某个剔除时段里」的 SQL 条件，占用 $n ～ $n+3 四个参数（periodEx.args 的顺序）。
func periodHit(n int, sellerCol, listingCol, timeCol string) string {
	a, b, c, d := strconv.Itoa(n), strconv.Itoa(n+1), strconv.Itoa(n+2), strconv.Itoa(n+3)
	return `EXISTS (SELECT 1 FROM unnest($` + a + `::bigint[], $` + b + `::bigint[], $` + c + `::timestamptz[], $` + d + `::timestamptz[]) AS px(sid, lid, f, t)
		WHERE px.sid = ` + sellerCol + ` AND (px.lid = 0 OR px.lid = ` + listingCol + `) AND ` + timeCol + ` >= px.f AND ` + timeCol + ` < px.t)`
}

// appealPeriodCriteria 返回一条更正申诉剔除的指标：复核时选了就用选的，否则按申诉对象默认。
func appealPeriodCriteria(target string, chosen []string) []string {
	if len(chosen) > 0 {
		return chosen
	}
	var out []string
	for _, k := range appealExcludes[target] {
		if periodCriteria[k] {
			out = append(out, k)
		}
	}
	return out
}

// loadPeriodExclusions 读与统计窗口有交集的剔除时段，按指标分组，并给 aggs 记每项剔除了几段。
func loadPeriodExclusions(ctx context.Context, q db.Querier, from, now time.Time, list []int64, aggs map[int64]*sellerAgg) (map[string]*periodEx, error) {
	out := map[string]*periodEx{}
	rows, err := q.Query(ctx, `SELECT seller_id, COALESCE(listing_id, 0), target, exclude_criteria, exclude_from, exclude_to FROM trust_appeals
		WHERE status = 2 AND exclude_from IS NOT NULL AND exclude_to > $1 AND exclude_from < $2 AND seller_id = ANY($3)`, from, now, list)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sid, lid int64
		var target string
		var crit []string
		var f, t time.Time
		if err := rows.Scan(&sid, &lid, &target, &crit, &f, &t); err != nil {
			return nil, err
		}
		for _, k := range appealPeriodCriteria(target, crit) {
			p := out[k]
			if p == nil {
				p = &periodEx{}
				out[k] = p
			}
			p.sid, p.lid, p.from, p.to = append(p.sid, sid), append(p.lid, lid), append(p.from, f), append(p.to, t)
			if a := aggs[sid]; a != nil {
				a.exPeriods[k]++
				if k == CritDisputeUpheld {
					a.exPeriods[CritDisputeRate]++
				}
			}
		}
	}
	return out, rows.Err()
}

// ---- 硬规则与生效等级 ----

// hardFloor 返回公式结果允许人工调到的最高等级（小整数，1 优选 … 4 暂停；目标的数值不能小于它）与原因码。
func hardFloor(g *SellerGrade) (int16, string) {
	f := g.FormulaGrade
	if f == "" {
		f = g.Grade
	}
	if f == GradeSuspended {
		r := g.SuspendReason
		if r == "" {
			r = "suspended"
		}
		return 4, r
	}
	if f == GradeWatch {
		for _, c := range g.Criteria {
			if c.Key == CritViolations && c.WatchHit {
				return 3, "violation"
			}
		}
	}
	return 1, ""
}

var hardReasonText = map[string]string{
	"seller_frozen":    "卖出能力已冻结，等级为暂停，不能人工调高；请先在用户管理解冻卖出能力",
	"seller_exited":    "卖家已退出卖出，等级为暂停，不能人工调高",
	"account_disabled": "账号已禁用或注销，等级为暂停，不能人工调高；请先在用户管理恢复账号",
	"suspended":        "等级为暂停，不能人工调高；请先撤销导致暂停的判定",
	"violation":        "因经人工确认的违规处置进入观察，不能调到正常或优选；要等这条处置移出近 30 天的计算窗口",
}

func hardMessage(why string) string {
	if s, ok := hardReasonText[why]; ok {
		return s
	}
	return "公式结果受硬规则限制，不能人工调高"
}

type activeOverride struct {
	id         int64
	no         string
	target     int16
	reason     string
	approvedAt time.Time
	expiresAt  time.Time
}

// applyOverride 把 g（公式结果）套上生效中的人工调整：先结束已到期的，再看生效中的那条过不过硬规则。
// 返回生效中调整的 ID（没有为 nil）。进来时 g.FormulaGrade 有值就以它为公式结果（重复套用不出错）。
func applyOverride(ctx context.Context, tx pgx.Tx, sellerID int64, g *SellerGrade, now time.Time) (*int64, error) {
	formula := g.Grade
	if g.FormulaGrade != "" {
		formula = g.FormulaGrade
	}
	g.Grade, g.FormulaGrade, g.Override = formula, formula, nil
	expired, err := tx.Query(ctx, `SELECT id FROM seller_grade_overrides WHERE seller_id = $1 AND status = 2 AND expires_at <= $2 FOR UPDATE`, sellerID, now)
	if err != nil {
		return nil, err
	}
	var ex []int64
	for expired.Next() {
		var id int64
		if err := expired.Scan(&id); err != nil {
			expired.Close()
			return nil, err
		}
		ex = append(ex, id)
	}
	expired.Close()
	if err := expired.Err(); err != nil {
		return nil, err
	}
	for _, id := range ex {
		if err := endOverride(ctx, tx, id, sellerID, "expired", "", nil, now, formula); err != nil {
			return nil, err
		}
	}
	var o activeOverride
	err = tx.QueryRow(ctx, `SELECT id, override_no, target_grade, reason, approved_at, expires_at FROM seller_grade_overrides
		WHERE seller_id = $1 AND status = 2 FOR UPDATE`, sellerID).Scan(&o.id, &o.no, &o.target, &o.reason, &o.approvedAt, &o.expiresAt)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if floor, why := hardFloor(g); o.target < floor {
		if err := endOverride(ctx, tx, o.id, sellerID, "hard_rule", hardMessage(why), nil, now, formula); err != nil {
			return nil, err
		}
		return nil, nil
	}
	g.Grade = gradeBySmall[o.target]
	g.Override = &OverrideBrief{ID: ids.Format(ids.GradeOverride, o.id), OverrideNo: o.no, Target: g.Grade, Reason: o.reason,
		ApprovedAt: o.approvedAt, ExpiresAt: o.expiresAt}
	return &o.id, nil
}

var endReasonText = map[string]string{"expired": "已到期", "revoked": "已被平台撤销", "hard_rule": "因硬规则自动结束"}

// endOverride 结束一条生效中的调整（到期 / 撤销 / 硬规则），通知卖家、写审计。by 为空时按系统操作记审计。
func endOverride(ctx context.Context, tx pgx.Tx, id, sellerID int64, reason, note string, by *int64, now time.Time, formula SellerGradeCode) error {
	var notePtr *string
	if note != "" {
		notePtr = &note
	}
	tag, err := tx.Exec(ctx, `UPDATE seller_grade_overrides SET status = $2, ended_at = $3, end_reason = $4, end_note = $5, ended_by = $6, updated_at = $3
		WHERE id = $1 AND status = 2`, id, OverrideEnded, now, reason, notePtr, by)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	e := audit.Entry{Action: "grade_override.end", ObjectType: "grade_override", ObjectID: ids.Format(ids.GradeOverride, id),
		After: map[string]any{"end_reason": reason, "note": note, "formula_grade": formula}}
	if by == nil {
		e.ActorType = enum.ActorSystem
	}
	if err := audit.Write(ctx, tx, e); err != nil {
		return err
	}
	body := fmt.Sprintf("平台对你卖家等级的人工调整%s，等级回到按公式计算的结果「%s」。", endReasonText[reason], GradeLabels[formula])
	if reason == "hard_rule" && note != "" {
		body += "原因：" + note
	}
	_, err = notify.Send(ctx, tx, notify.Message{UserID: sellerID, Kind: notify.KindGradeOverride, Title: "卖家等级人工调整已结束", Body: body,
		Target: "/sell/grade"})
	return err
}

// refreshEffective 按 seller_grades 里存的公式结果与生效中的调整，重写这个卖家的生效等级，并写进今天（北京时间）的历史行。
// 用于撤销、到期——不重新跑公式（公式结果按每日任务的那次）。没有等级行时什么都不做。返回生效等级是否变了。
// 加锁顺序与 SaveGrades 一致：先锁这个卖家生效中的调整行，再锁等级行（审查修正，避免和每日全量重算死锁）。
// 历史只写今天那一行（没有就补一行）：每日重算前存的 grade_day 可能还是昨天或更早，改那一天会篡改已经过去的记录。
func refreshEffective(ctx context.Context, tx pgx.Tx, sellerID int64, now time.Time) (bool, error) {
	if _, err := tx.Exec(ctx, `SELECT id FROM seller_grade_overrides WHERE seller_id = $1 AND status = 2 FOR UPDATE`, sellerID); err != nil {
		return false, err
	}
	var raw []byte
	var cur int16
	var isNew bool
	var computedAt time.Time
	err := tx.QueryRow(ctx, `SELECT metrics, grade, is_new, computed_at FROM seller_grades WHERE seller_id = $1 FOR UPDATE`, sellerID).Scan(&raw, &cur, &isNew, &computedAt)
	if db.IsNoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var g SellerGrade
	if err := json.Unmarshal(raw, &g); err != nil {
		return false, err
	}
	if g.FormulaGrade == "" {
		var f *int16
		if err := tx.QueryRow(ctx, `SELECT COALESCE(formula_grade, grade) FROM seller_grades WHERE seller_id = $1`, sellerID).Scan(&f); err != nil {
			return false, err
		}
		if f != nil {
			g.FormulaGrade = gradeBySmall[*f]
		}
	}
	ovID, err := applyOverride(ctx, tx, sellerID, &g, now)
	if err != nil {
		return false, err
	}
	b, _ := json.Marshal(g)
	small, formula := g.Grade.small(), g.FormulaGrade.small()
	if _, err := tx.Exec(ctx, `UPDATE seller_grades SET grade = $2, formula_grade = $3, override_id = $4, metrics = $5,
		prev_grade = CASE WHEN grade <> $2 THEN grade ELSE prev_grade END,
		changed_at = CASE WHEN grade <> $2 THEN $6 ELSE changed_at END WHERE seller_id = $1`, sellerID, small, formula, ovID, b, now); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO seller_grade_history (seller_id, grade_day, grade, is_new, metrics, computed_at, formula_grade, override_id)
		VALUES ($1, $2::date, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (seller_id, grade_day) DO UPDATE SET grade = EXCLUDED.grade, formula_grade = EXCLUDED.formula_grade,
		  override_id = EXCLUDED.override_id, metrics = EXCLUDED.metrics`,
		sellerID, GradeDay(now), small, isNew, b, computedAt, formula, ovID); err != nil {
		return false, err
	}
	return small != cur, nil
}

// liveGrade 按现在的数据算一个卖家的公式等级（只读）；不在计算范围（没开通卖出或没有挂牌）时返回 nil。
func liveGrade(ctx context.Context, q db.Querier, h *handlers, now time.Time, sellerID int64) (*SellerGrade, error) {
	grades, err := ComputeGrades(ctx, q, now, LoadGradeRules(ctx, h.d.Settings), []int64{sellerID})
	if err != nil {
		return nil, err
	}
	return grades[sellerID], nil
}

// RecomputeSeller 按现在的数据只重算一个卖家并写库（申诉更正后、审批调整发现公式结果已变化时）。返回生效等级是否变了。
func RecomputeSeller(ctx context.Context, tx pgx.Tx, rules GradeRules, now time.Time, sellerID int64) (bool, *SellerGrade, error) {
	grades, err := ComputeGrades(ctx, tx, now, rules, []int64{sellerID})
	if err != nil {
		return false, nil, err
	}
	g := grades[sellerID]
	if g == nil {
		return false, nil, nil
	}
	n, err := SaveGrades(ctx, tx, grades)
	return n > 0, g, err
}

// InvalidateSeller 清一个卖家相关的缓存：行情表、这个卖家在售 / 暂停挂牌的报告页与所在模型的报价表（等级标变了）。
func (c *Cache) InvalidateSeller(ctx context.Context, q db.Querier, sellerID int64) {
	if !c.ok() {
		return
	}
	c.InvalidateAll(ctx)
	rows, err := q.Query(ctx, `SELECT short_code, model_code FROM listings WHERE seller_id = $1 AND status IN ($2, $3)`,
		sellerID, enum.ListingListed, enum.ListingPaused)
	if err != nil {
		return
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var sc, m string
		if rows.Scan(&sc, &m) == nil {
			keys = append(keys, c.trustKey(sc), c.quotesKey(m))
		}
	}
	if len(keys) > 0 {
		_ = c.R.Del(ctx, keys...).Err()
	}
}

// GradeOverridesJob 是 market.grade_overrides（每分钟）：作废 7 天没审批的，结束到期的并让生效等级回到公式结果。
func (a *Aggregator) GradeOverridesJob(ctx context.Context) error {
	now := a.now()
	var touched []int64
	err := db.InTx(ctx, a.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE seller_grade_overrides SET status = $1, ended_at = $2, end_reason = 'lapsed', updated_at = $2
			WHERE status = $3 AND created_at <= $4 RETURNING id`, OverrideVoid, now, OverridePending, now.Add(-OverridePendingTTL))
		if err != nil {
			return err
		}
		var lapsed []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			lapsed = append(lapsed, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range lapsed {
			if err := audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "grade_override.lapse", ObjectType: "grade_override",
				ObjectID: ids.Format(ids.GradeOverride, id), After: map[string]any{"end_reason": "lapsed"}}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	rows, err := a.Q.Query(ctx, `SELECT DISTINCT seller_id FROM seller_grade_overrides WHERE status = 2 AND expires_at <= $1 ORDER BY seller_id LIMIT 200`, now)
	if err != nil {
		return err
	}
	for rows.Next() {
		var sid int64
		if err := rows.Scan(&sid); err != nil {
			rows.Close()
			return err
		}
		touched = append(touched, sid)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// 每个卖家一个短事务：一次只持有一个卖家的锁，不会和每日全量重算的大事务互相等待
	for _, sid := range touched {
		err := db.InTx(ctx, a.DB, func(tx pgx.Tx) error {
			// refreshEffective 里的 applyOverride 会结束到期的调整并让生效等级回到公式结果
			if _, err := refreshEffective(ctx, tx, sid, now); err != nil {
				return err
			}
			// 没有等级行时 refreshEffective 什么都不做：直接结束（对外本来就按「正常」）
			var oid int64
			err := tx.QueryRow(ctx, `SELECT id FROM seller_grade_overrides WHERE seller_id = $1 AND status = 2 AND expires_at <= $2 FOR UPDATE`, sid, now).Scan(&oid)
			if err == nil {
				err = endOverride(ctx, tx, oid, sid, "expired", "", nil, now, GradeNormal)
			}
			if err != nil && !db.IsNoRows(err) {
				return err
			}
			return nil
		})
		if err != nil {
			return err
		}
		a.Cache.InvalidateSeller(ctx, a.Q, sid)
	}
	return nil
}

// ---- 管理端接口 ----

// GradeOverride 是人工调整的对外形式（管理端）。
type GradeOverride struct {
	ID            string          `json:"id"`
	OverrideNo    string          `json:"override_no"`
	SellerID      string          `json:"seller_id"`
	SellerName    string          `json:"seller_name"`
	FromGrade     SellerGradeCode `json:"from_grade"`
	TargetGrade   SellerGradeCode `json:"target_grade"`
	Days          int             `json:"days"`
	Reason        string          `json:"reason"`
	Status        string          `json:"status"`
	RequestedBy   string          `json:"requested_by"`
	RequestedName string          `json:"requested_by_name"`
	ApproverID    *string         `json:"approver_id"`
	ApproverName  *string         `json:"approver_name"`
	ApproveNote   *string         `json:"approve_note"`
	ApprovedAt    *time.Time      `json:"approved_at"`
	ExpiresAt     *time.Time      `json:"expires_at"`
	EndedAt       *time.Time      `json:"ended_at"`
	EndReason     *string         `json:"end_reason"`
	EndNote       *string         `json:"end_note"`
	EndedByName   *string         `json:"ended_by_name"`
	CreatedAt     time.Time       `json:"created_at"`
}

const staffName = `COALESCE(NULLIF(%s.display_name, ''), %s.username)`

var overrideCols = `o.id, o.override_no, o.seller_id, ` + AdminAccountNameSQL("o.seller_id") + `, o.from_grade, o.target_grade, o.days, o.reason, o.status,
	o.requested_by, ` + fmt.Sprintf(staffName, "rq", "rq") + `, o.approver_id, ` + fmt.Sprintf(staffName, "ap", "ap") + `, o.approve_note, o.approved_at,
	o.expires_at, o.ended_at, o.end_reason, o.end_note, ` + fmt.Sprintf(staffName, "eb", "eb") + `, o.created_at`

const overrideFrom = ` FROM seller_grade_overrides o JOIN users u ON u.id = o.seller_id JOIN staff rq ON rq.id = o.requested_by
	LEFT JOIN staff ap ON ap.id = o.approver_id LEFT JOIN staff eb ON eb.id = o.ended_by`

func scanOverride(row pgx.Row) (GradeOverride, int64, error) {
	var o GradeOverride
	var id, sid, rq int64
	var from, target, st int16
	var ap *int64
	var days int16
	var sellerName *string
	err := row.Scan(&id, &o.OverrideNo, &sid, &sellerName, &from, &target, &days, &o.Reason, &st, &rq, &o.RequestedName, &ap, &o.ApproverName,
		&o.ApproveNote, &o.ApprovedAt, &o.ExpiresAt, &o.EndedAt, &o.EndReason, &o.EndNote, &o.EndedByName, &o.CreatedAt)
	if err != nil {
		return o, 0, err
	}
	o.ID, o.SellerID, o.RequestedBy = ids.Format(ids.GradeOverride, id), ids.Format(ids.User, sid), ids.Format(ids.Staff, rq)
	o.SellerName = AccountLabel(sellerName, sid)
	o.FromGrade, o.TargetGrade, o.Status, o.Days = gradeBySmall[from], gradeBySmall[target], overrideStatusCodes[st], int(days)
	if ap != nil {
		s := ids.Format(ids.Staff, *ap)
		o.ApproverID = &s
	}
	return o, sid, nil
}

func loadOverrides(ctx context.Context, q db.Querier, where string, args ...any) ([]GradeOverride, error) {
	rows, err := q.Query(ctx, `SELECT `+overrideCols+overrideFrom+` WHERE `+where+` ORDER BY o.created_at DESC LIMIT 100`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []GradeOverride{}
	for rows.Next() {
		o, _, err := scanOverride(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// GET /api/admin/grade-overrides?status=pending|active|rejected|ended|void&seller_id=
func (h *handlers) adminOverrides(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	qs := r.URL.Query()
	var st int16
	if s := qs.Get("status"); s != "" {
		for k, v := range overrideStatusCodes {
			if v == s {
				st = k
			}
		}
		if st == 0 {
			return httpx.BadRequest("status 取 pending / active / rejected / ended / void")
		}
	}
	var sid int64
	if s := strings.TrimSpace(qs.Get("seller_id")); s != "" {
		id, err := ids.Parse(ids.User, s)
		if err != nil {
			return httpx.BadRequest("seller_id 不正确")
		}
		sid = id
	}
	items, err := loadOverrides(ctx, h.d.DB, `($1::smallint = 0 OR o.status = $1) AND ($2::bigint = 0 OR o.seller_id = $2)`, st, sid)
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": items, "total": len(items)})
	return nil
}

type overrideReq struct {
	TargetGrade string `json:"target_grade"`
	Days        int    `json:"days"`
	Reason      string `json:"reason"`
}

func isSuperStaff(ctx context.Context) bool {
	s := auth.StaffSession(ctx)
	return s != nil && s.Role == enum.RoleSuper
}

func staffOf(ctx context.Context) (int64, error) {
	s := auth.StaffSession(ctx)
	if s == nil {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录后台")
	}
	return s.SubjectID, nil
}

// POST /api/admin/seller-grades/{seller_id}/overrides（运营、超管发起）
func (h *handlers) requestOverride(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	sid, err := httpx.PathID(r, "seller_id", ids.User)
	if err != nil {
		return err
	}
	var req overrideReq
	if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
		return err
	}
	target, ok := ParseGrade(strings.TrimSpace(req.TargetGrade))
	if !ok || target == GradeSuspended {
		return httpx.BadRequest("target_grade 取 preferred / normal / watch（不能人工设为暂停：暂停只来自冻结卖出、清退与账号禁用）")
	}
	if req.Days < 1 || req.Days > MaxOverrideDays {
		return httpx.BadRequest(fmt.Sprintf("有效期 1～%d 天", MaxOverrideDays))
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if n := utf8.RuneCountInString(req.Reason); n < 10 || n > 500 {
		return httpx.BadRequest("理由 10～500 字（卖家能看到）")
	}
	me, err := staffOf(ctx)
	if err != nil {
		return err
	}
	now := h.now()
	var out GradeOverride
	var activated bool
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		activated = false
		live, err := liveGrade(ctx, tx, h, now, sid)
		if err != nil {
			return err
		}
		if live == nil {
			return httpx.Conflict("这个卖家不在等级计算范围（没有开通卖出或没有挂牌）")
		}
		if floor, why := hardFloor(live); target.small() < floor {
			return httpx.Conflict(hardMessage(why))
		}
		if live.Grade == target {
			return httpx.Conflict("按现在的数据算出的等级已经是「" + GradeLabels[target] + "」，不需要调整")
		}
		id := ids.New()
		_, err = tx.Exec(ctx, `INSERT INTO seller_grade_overrides (id, override_no, seller_id, from_grade, target_grade, days, reason, status, requested_by, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 1, $8, $9, $9)`, id, ids.NewNo("GO"), sid, live.Grade.small(), target.small(), req.Days, req.Reason, me, now)
		if db.IsUniqueViolation(err, "seller_grade_overrides_live_uq") {
			return httpx.Conflict("这个卖家已有待审批或生效中的调整")
		}
		if db.IsForeignKeyViolation(err) {
			return httpx.NotFound("卖家不存在")
		}
		if err != nil {
			return err
		}
		ext := ids.Format(ids.GradeOverride, id)
		if err := audit.Write(ctx, tx, audit.Entry{Action: "grade_override.request", ObjectType: "grade_override", ObjectID: ext,
			After: map[string]any{"seller_id": ids.Format(ids.User, sid), "from": live.Grade, "target": target, "days": req.Days, "reason": req.Reason}}); err != nil {
			return err
		}
		// 超管发起，或单管理员模式下，发起即生效（硬规则已按实时数据判过），不再等审批
		if isSuperStaff(ctx) || approval.OneStep(ctx, tx) {
			if err := activateOverride(ctx, tx, id, sid, target.small(), int16(req.Days), me, nil, live, now); err != nil {
				return err
			}
			if err := approval.RecordOneStep(ctx, tx, "grade_override.approve", "grade_override", ext); err != nil {
				return err
			}
			activated = true
		}
		o, _, err := scanOverride(tx.QueryRow(ctx, `SELECT `+overrideCols+overrideFrom+` WHERE o.id = $1`, id))
		out = o
		return err
	})
	if err != nil {
		return err
	}
	if activated {
		h.cache.InvalidateSeller(ctx, h.d.DB, sid)
	}
	httpx.WriteJSON(w, http.StatusCreated, out)
	return nil
}

// activateOverride 让一条调整生效（与调用方同一事务；调用方已按实时数据 live 判过硬规则）：起算有效期、按实时明细写这个卖家、通知卖家。
// 超管审批与 单管理员模式下一步生效（超管发起或单管理员模式下发起即生效）共用。
func activateOverride(ctx context.Context, tx pgx.Tx, id, sid int64, target, days int16, me int64, note *string, live *SellerGrade, now time.Time) error {
	exp := now.Add(time.Duration(days) * 24 * time.Hour)
	if _, err := tx.Exec(ctx, `UPDATE seller_grade_overrides SET status = $2, approver_id = $3, approve_note = $4, approved_at = $5, expires_at = $6,
		updated_at = $5 WHERE id = $1`, id, OverrideActive, me, note, now, exp); err != nil {
		return err
	}
	// 一律按实时数据写这个卖家：硬规则刚才按实时明细判过，生效等级也必须按同一份明细套用。
	// 只比公式等级、相同就沿用存库明细的话，存库里已经过时的违规 / 冻结命中会让刚批准的调整当场被硬规则结束。
	if _, err := SaveGrades(ctx, tx, map[int64]*SellerGrade{sid: live}); err != nil {
		return err
	}
	var reason string
	var stNow int16
	if err := tx.QueryRow(ctx, `SELECT reason, status FROM seller_grade_overrides WHERE id = $1`, id).Scan(&reason, &stNow); err != nil {
		return err
	}
	if stNow != OverrideActive { // 兜底：万一写库时被硬规则结束，不再发「已生效」
		return httpx.Conflict("按实时数据这条调整不能生效")
	}
	_, err := notify.Send(ctx, tx, notify.Message{UserID: sid, Kind: notify.KindGradeOverride, Title: "卖家等级人工调整已生效",
		Body: fmt.Sprintf("平台已将你的卖家等级临时调整为「%s」，至 %s（北京时间）；到期后回到按公式计算的结果。理由：%s",
			GradeLabels[gradeBySmall[target]], exp.In(clock.Shanghai).Format("2006-01-02 15:04"), reason), Target: "/sell/grade"})
	return err
}

type overrideNoteReq struct {
	Note string `json:"note"`
}

// lockOverride 锁一条调整，返回 (卖家, 状态, 发起人, 目标, 天数)。
func lockOverride(ctx context.Context, tx pgx.Tx, id int64) (sid int64, st int16, rq int64, target int16, days int16, err error) {
	err = tx.QueryRow(ctx, `SELECT seller_id, status, requested_by, target_grade, days FROM seller_grade_overrides WHERE id = $1 FOR UPDATE`, id).
		Scan(&sid, &st, &rq, &target, &days)
	if db.IsNoRows(err) {
		err = httpx.NotFound("调整记录不存在")
	}
	return
}

// overrideAction 是审批、驳回、取消、撤销四个动作的公共部分。
func (h *handlers) overrideAction(w http.ResponseWriter, r *http.Request, action string) error {
	ctx := r.Context()
	id, err := httpx.PathID(r, "id", ids.GradeOverride)
	if err != nil {
		return err
	}
	var req overrideNoteReq
	if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
		return err
	}
	req.Note = strings.TrimSpace(req.Note)
	if utf8.RuneCountInString(req.Note) > 500 {
		return httpx.BadRequest("意见不超过 500 字")
	}
	if (action == "reject" || action == "revoke") && utf8.RuneCountInString(req.Note) < 5 {
		return httpx.BadRequest("请写明理由（至少 5 个字）")
	}
	me, err := staffOf(ctx)
	if err != nil {
		return err
	}
	now := h.now()
	var sellerID int64
	var out GradeOverride
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		sid, st, rq, target, days, err := lockOverride(ctx, tx, id)
		if err != nil {
			return err
		}
		sellerID = sid
		var note *string
		if req.Note != "" {
			note = &req.Note
		}
		before := map[string]any{"status": overrideStatusCodes[st]}
		switch action {
		case "approve", "reject":
			if st != OverridePending {
				return httpx.Conflict("只有待审批的调整可以审批或驳回")
			}
			if rq == me {
				if action != "approve" {
					return httpx.E(httpx.CodeForbidden, "不能驳回自己发起的调整，请用「取消」")
				}
				if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "审批人不能是发起人"), "grade_override.approve", "grade_override", ids.Format(ids.GradeOverride, id)); err != nil {
					return err
				}
			}
			if action == "reject" {
				if _, err := tx.Exec(ctx, `UPDATE seller_grade_overrides SET status = $2, approver_id = $3, approve_note = $4, updated_at = $5 WHERE id = $1`,
					id, OverrideRejected, me, note, now); err != nil {
					return err
				}
				break
			}
			// 审批：按实时数据再校验一次硬规则
			live, err := liveGrade(ctx, tx, h, now, sid)
			if err != nil {
				return err
			}
			if live == nil {
				return httpx.Conflict("这个卖家已不在等级计算范围（没有开通卖出或没有挂牌），请驳回")
			}
			if floor, why := hardFloor(live); target < floor {
				return httpx.Conflict(hardMessage(why) + "（审批时按实时数据重新判断）")
			}
			if live.Grade.small() == target {
				return httpx.Conflict("按现在的数据算出的等级已经是「" + GradeLabels[gradeBySmall[target]] + "」，不需要调整，请驳回")
			}
			if err := activateOverride(ctx, tx, id, sid, target, days, me, note, live, now); err != nil {
				return err
			}
		case "cancel":
			if st != OverridePending {
				return httpx.Conflict("只有待审批的调整可以取消")
			}
			// 「取消」只给发起人本人；别人发起的，超管用「驳回」，并写理由
			if rq != me {
				return httpx.E(httpx.CodeForbidden, "只有发起人可以取消；不同意这条调整请由超管驳回")
			}
			if _, err := tx.Exec(ctx, `UPDATE seller_grade_overrides SET status = $2, ended_at = $3, end_reason = 'canceled', end_note = $4, ended_by = $5,
				updated_at = $3 WHERE id = $1`, id, OverrideVoid, now, note, me); err != nil {
				return err
			}
		case "revoke":
			if st != OverrideActive {
				return httpx.Conflict("只有生效中的调整可以撤销")
			}
			// 撤销限发起人本人或超管：其他运营一个人撤销，等于绕开超管把卖家放回公式结果
			if rq != me && !isSuperStaff(ctx) {
				return httpx.E(httpx.CodeForbidden, "只有发起人或超管可以撤销这条调整")
			}
			var f *int16
			if err := tx.QueryRow(ctx, `SELECT COALESCE(formula_grade, grade) FROM seller_grades WHERE seller_id = $1`, sid).Scan(&f); err != nil && !db.IsNoRows(err) {
				return err
			}
			formula := GradeNormal
			if f != nil {
				formula = gradeBySmall[*f]
			}
			if err := endOverride(ctx, tx, id, sid, "revoked", req.Note, &me, now, formula); err != nil {
				return err
			}
			if _, err := refreshEffective(ctx, tx, sid, now); err != nil {
				return err
			}
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "grade_override." + action, ObjectType: "grade_override", ObjectID: ids.Format(ids.GradeOverride, id),
			Before: before, After: map[string]any{"note": req.Note}}); err != nil {
			return err
		}
		o, _, err := scanOverride(tx.QueryRow(ctx, `SELECT `+overrideCols+overrideFrom+` WHERE o.id = $1`, id))
		out = o
		return err
	})
	if err != nil {
		return err
	}
	if action == "approve" || action == "revoke" {
		h.cache.InvalidateSeller(ctx, h.d.DB, sellerID)
	}
	httpx.OK(w, out)
	return nil
}

// POST /api/admin/grade-overrides/{id}/approve（超管）
func (h *handlers) approveOverride(w http.ResponseWriter, r *http.Request) error {
	return h.overrideAction(w, r, "approve")
}

// POST /api/admin/grade-overrides/{id}/reject（超管，必填理由）
func (h *handlers) rejectOverride(w http.ResponseWriter, r *http.Request) error {
	return h.overrideAction(w, r, "reject")
}

// POST /api/admin/grade-overrides/{id}/cancel（发起人本人，待审批时）
func (h *handlers) cancelOverride(w http.ResponseWriter, r *http.Request) error {
	return h.overrideAction(w, r, "cancel")
}

// POST /api/admin/grade-overrides/{id}/revoke（发起人本人或超管，生效中，必填理由）
func (h *handlers) revokeOverride(w http.ResponseWriter, r *http.Request) error {
	return h.overrideAction(w, r, "revoke")
}
