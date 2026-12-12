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

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/file"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 卖家对可信报告与等级的申诉（两人处理；一步出结论）。
//
// 流程：卖家提交说明与证据文件 → 系统受理并预填结论草案（trust_appeal_auto.go）→ 草案是「更正 + 剔除平台故障时段」且依据充分的，
// 系统直接出结论；其余由运营出结论（更正 / 维持 / 驳回，理由必填），一次生效。升级前的「待受理」「待复核」由迁移转为处理中。处理期限 trust_appeal_reply_days 个工作日
// （默认 5，从提交起算到出结论，跳过周六周日）；超期只在管理端标红、计入待办，不自动出结论。
// 更正：标注说明必填（挂牌类在报告页对应分组旁公示 90 天，等级类只给卖家和管理端看）；可剔除某时段的样本
// （≤ 7 天、近 30 天内，只作用于等级计算，见 grade_override.go 的 periodHit）；可立即重算这个卖家。
// 原「exclude_until 之前不计入」不再新设，存量照旧生效。受理、出结论各给卖家一条站内信；结论前卖家可以撤回。
// 同一卖家、同一挂牌、同一对象同时只能有一条未结申诉。不用 disputes 表（那是买家对卖家、带退款）。

// TrustAppealKind 是申诉的对外 ID 前缀（登记在 platform/ids）。
const TrustAppealKind = ids.TrustAppeal

// 申诉状态（trust_appeals.status）。
const (
	AppealOpen       int16 = 1 // 待受理
	AppealCorrected  int16 = 2 // 更正（原「成立」）
	AppealRejected   int16 = 3 // 驳回（原「不成立」）
	AppealWithdrawn  int16 = 4 // 卖家撤回
	AppealProcessing int16 = 5 // 处理中（已受理、初审）
	AppealReviewing  int16 = 6 // 待复核
	AppealMaintained int16 = 7 // 维持
)

var appealStatusCodes = map[int16]string{AppealOpen: "open", AppealCorrected: "corrected", AppealRejected: "rejected", AppealWithdrawn: "withdrawn",
	AppealProcessing: "processing", AppealReviewing: "reviewing", AppealMaintained: "maintained"}

// appealUnresolved 是还没出结论的状态。
var appealUnresolved = []int16{AppealOpen, AppealProcessing, AppealReviewing}

func unresolved(st int16) bool {
	return st == AppealOpen || st == AppealProcessing || st == AppealReviewing
}

// 初审结论 → 状态。
var decisionStatus = map[string]int16{"correct": AppealCorrected, "maintain": AppealMaintained, "reject": AppealRejected}

var decisionLabels = map[string]string{"correct": "更正", "maintain": "维持", "reject": "驳回"}

// appealTargets 是可申诉的对象。grade 针对卖家等级（不带挂牌），其余针对某个挂牌报告的一组。
var appealTargets = map[string]bool{"authenticity": true, "metering": true, "stability": true, "capacity": true, "overhead": true, "dispute": true, "grade": true}

var appealTargetLabels = map[string]string{"authenticity": "真实性", "metering": "计量诚实度", "stability": "稳定", "capacity": "容量",
	"overhead": "附加提示词", "dispute": "争议统计", "grade": "卖家等级"}

// MaxOpenAppeals 是一个卖家同时未结的申诉上限。
const MaxOpenAppeals = 10

// MaxExcludeSpan 是一次更正最多剔除的时段长度。
const MaxExcludeSpan = 7 * 24 * time.Hour

// AddWorkdays 返回 t（北京时间）之后第 n 个工作日的同一时刻（只跳过周六、周日；法定节假日暂不处理，与争议同口径）。
func AddWorkdays(t time.Time, n int) time.Time {
	d := t.In(clock.Shanghai)
	for n > 0 {
		d = d.AddDate(0, 0, 1)
		if wd := d.Weekday(); wd != time.Saturday && wd != time.Sunday {
			n--
		}
	}
	return d.UTC()
}

// prevWorkday 返回 t 之前一个工作日的同一时刻（「剩 1 个工作日内」= 现在晚于它）。
func prevWorkday(t time.Time) time.Time {
	d := t.In(clock.Shanghai)
	for {
		d = d.AddDate(0, 0, -1)
		if wd := d.Weekday(); wd != time.Saturday && wd != time.Sunday {
			return d.UTC()
		}
	}
}

// AppealProposal 是初审给的结论草案（trust_appeals.proposal）。
type AppealProposal struct {
	Decision        string     `json:"decision"` // correct | maintain | reject
	Reason          string     `json:"reason"`
	PublicNote      string     `json:"public_note,omitempty"`
	ExcludeFrom     *time.Time `json:"exclude_from,omitempty"`
	ExcludeTo       *time.Time `json:"exclude_to,omitempty"`
	ExcludeCriteria []string   `json:"exclude_criteria,omitempty"`
	Recompute       bool       `json:"recompute"`
}

// AppealEvent 是处理时间线的一步。卖家看到的去掉了经办人与内部意见。
type AppealEvent struct {
	Action string         `json:"action"` // submit / accept / propose / return / conclude / withdraw / recompute
	At     time.Time      `json:"at"`
	Actor  string         `json:"actor,omitempty"` // 管理端：经办人名字；卖家端：空
	Note   *string        `json:"note,omitempty"`
	Data   map[string]any `json:"data,omitempty"`
}

// TrustAppeal 是申诉的对外形式。标 admin 的字段只有管理端有。
type TrustAppeal struct {
	ID              string          `json:"id"`
	AppealNo        string          `json:"appeal_no"`
	SellerID        string          `json:"seller_id,omitempty"`   // admin
	SellerName      string          `json:"seller_name,omitempty"` // admin
	ListingID       *string         `json:"listing_id"`
	ShortCode       *string         `json:"short_code"`
	Target          string          `json:"target"`
	Statement       string          `json:"statement"`
	EvidenceKeys    []string        `json:"evidence_keys"`
	Status          string          `json:"status"`
	Stage           string          `json:"stage"` // submitted / accepted / reviewing / concluded / withdrawn（卖家进度条）
	DecisionBasis   *string         `json:"decision_basis"`
	PublicNote      *string         `json:"public_note"`
	ExcludeUntil    *time.Time      `json:"exclude_until"` // 旧口径（升级前）：之前不计入等级
	ExcludeFrom     *time.Time      `json:"exclude_from"`
	ExcludeTo       *time.Time      `json:"exclude_to"`
	ExcludeCriteria []string        `json:"exclude_criteria"`
	RecomputedAt    *time.Time      `json:"recomputed_at"`
	HandledAt       *time.Time      `json:"handled_at"`
	DecidedAt       *time.Time      `json:"decided_at"`
	ReplyDeadline   time.Time       `json:"reply_deadline"`
	Overdue         bool            `json:"overdue"`  // 未结且已过处理期限
	DueSoon         bool            `json:"due_soon"` // 未结、没超期、剩 1 个工作日内
	CreatedAt       time.Time       `json:"created_at"`
	HandlerName     *string         `json:"handler_name,omitempty"`  // admin
	ProposerID      *string         `json:"proposer_id,omitempty"`   // admin
	ProposerName    *string         `json:"proposer_name,omitempty"` // admin
	ProposedAt      *time.Time      `json:"proposed_at,omitempty"`   // admin
	Proposal        *AppealProposal `json:"proposal,omitempty"`      // admin
	ArbiterName     *string         `json:"reviewer_name,omitempty"` // admin：复核人
	ReviewNote      *string         `json:"review_note,omitempty"`   // admin
	AutoAccepted    bool            `json:"auto_accepted"`           // 系统自动受理（管理端显示「系统自动」）
	Repeat          bool            `json:"repeat,omitempty"`        // admin：反复出现，未自动受理
	SystemDraft     *AppealDraft    `json:"system_draft,omitempty"`  // admin：系统预填的结论草案与依据
	Events          []AppealEvent   `json:"events"`
}

var appealCols = `t.id, t.appeal_no, t.seller_id, t.listing_id, l.short_code, t.target, t.statement, t.evidence_keys, t.status, t.decision_basis,
	t.public_note, t.exclude_until, t.decided_at, t.reply_deadline, t.created_at, t.handled_at, t.exclude_from, t.exclude_to, t.exclude_criteria,
	t.recomputed_at, t.proposal, t.proposer_id, t.proposed_at, t.review_note, COALESCE(t.auto_accepted, false), t.system_draft, ` + AdminAccountNameSQL("t.seller_id") + `,
	COALESCE(NULLIF(hs.display_name, ''), hs.username), COALESCE(NULLIF(ps.display_name, ''), ps.username), COALESCE(NULLIF(ars.display_name, ''), ars.username)`

const appealFrom = ` FROM trust_appeals t LEFT JOIN listings l ON l.id = t.listing_id JOIN users u ON u.id = t.seller_id
	LEFT JOIN staff hs ON hs.id = t.handler_id LEFT JOIN staff ps ON ps.id = t.proposer_id LEFT JOIN staff ars ON ars.id = t.arbiter_id`

func appealStage(st int16) string {
	switch st {
	case AppealOpen:
		return "submitted"
	case AppealProcessing:
		return "accepted"
	case AppealReviewing:
		return "reviewing"
	case AppealWithdrawn:
		return "withdrawn"
	}
	return "concluded"
}

func scanAppeal(row pgx.Row, now time.Time, admin bool) (TrustAppeal, int64, error) {
	var a TrustAppeal
	var id, seller int64
	var lid, proposer *int64
	var st int16
	var proposal, draft []byte
	var sellerName *string
	err := row.Scan(&id, &a.AppealNo, &seller, &lid, &a.ShortCode, &a.Target, &a.Statement, &a.EvidenceKeys, &st, &a.DecisionBasis,
		&a.PublicNote, &a.ExcludeUntil, &a.DecidedAt, &a.ReplyDeadline, &a.CreatedAt, &a.HandledAt, &a.ExcludeFrom, &a.ExcludeTo, &a.ExcludeCriteria,
		&a.RecomputedAt, &proposal, &proposer, &a.ProposedAt, &a.ReviewNote, &a.AutoAccepted, &draft, &sellerName, &a.HandlerName, &a.ProposerName, &a.ArbiterName)
	if err != nil {
		return a, 0, err
	}
	a.ID, a.Status, a.Stage = ids.Format(TrustAppealKind, id), appealStatusCodes[st], appealStage(st)
	if lid != nil {
		s := ids.Format(ids.Listing, *lid)
		a.ListingID = &s
	}
	if a.EvidenceKeys == nil {
		a.EvidenceKeys = []string{}
	}
	if a.ExcludeCriteria == nil {
		a.ExcludeCriteria = []string{}
	}
	a.Events = []AppealEvent{}
	a.Overdue = unresolved(st) && now.After(a.ReplyDeadline)
	a.DueSoon = unresolved(st) && !a.Overdue && now.After(prevWorkday(a.ReplyDeadline))
	if admin {
		a.SellerID, a.SellerName = ids.Format(ids.User, seller), AccountLabel(sellerName, seller)
		if proposer != nil {
			s := ids.Format(ids.Staff, *proposer)
			a.ProposerID = &s
		}
		if len(proposal) > 0 {
			var p AppealProposal
			if json.Unmarshal(proposal, &p) == nil {
				a.Proposal = &p
			}
		}
		if len(draft) > 0 {
			var d AppealDraft
			if json.Unmarshal(draft, &d) == nil {
				a.SystemDraft, a.Repeat = &d, d.Repeat && st == AppealProcessing
			}
		}
	} else {
		a.SellerName, a.HandlerName, a.ProposerName, a.ArbiterName, a.ReviewNote, a.ProposedAt = "", nil, nil, nil, nil, nil
	}
	return a, seller, nil
}

// loadAppeals 读一页申诉并带上处理时间线。
func (h *handlers) loadAppeals(ctx context.Context, where string, args []any, admin bool, limit, offset int) ([]TrustAppeal, error) {
	n := len(args)
	rows, err := h.d.DB.Query(ctx, `SELECT `+appealCols+appealFrom+` WHERE `+where+`
		ORDER BY CASE WHEN t.status IN (1, 5, 6) THEN 0 ELSE 1 END, t.created_at DESC LIMIT $`+strconv.Itoa(n+1)+` OFFSET $`+strconv.Itoa(n+2),
		append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	now := h.now()
	items := []TrustAppeal{}
	var idList []int64
	for rows.Next() {
		a, _, err := scanAppeal(rows, now, admin)
		if err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, a)
		id, _ := ids.Parse(TrustAppealKind, a.ID)
		idList = append(idList, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := h.attachEvents(ctx, h.d.DB, items, idList, admin); err != nil {
		return nil, err
	}
	return items, nil
}

// attachEvents 给申诉带上时间线。升级前的申诉没有事件行，按提交与结论补两步。
func (h *handlers) attachEvents(ctx context.Context, q db.Querier, items []TrustAppeal, idList []int64, admin bool) error {
	if len(items) == 0 {
		return nil
	}
	pos := map[int64]int{}
	for i, id := range idList {
		pos[id] = i
	}
	rows, err := q.Query(ctx, `SELECT e.appeal_id, e.action, e.actor_type, COALESCE(NULLIF(s.display_name, ''), s.username), e.note, e.data, e.created_at
		FROM trust_appeal_events e LEFT JOIN staff s ON e.actor_type = $2 AND s.id = e.actor_id
		WHERE e.appeal_id = ANY($1) ORDER BY e.created_at, e.id`, idList, enum.ActorStaff)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var aid int64
		var ev AppealEvent
		var at int16
		var name *string
		var data []byte
		if err := rows.Scan(&aid, &ev.Action, &at, &name, &ev.Note, &data, &ev.At); err != nil {
			return err
		}
		if len(data) > 2 {
			_ = json.Unmarshal(data, &ev.Data)
		}
		if admin {
			if name != nil {
				ev.Actor = *name
			} else if at == enum.ActorUser {
				ev.Actor = "卖家"
			} else if at == enum.ActorSystem {
				ev.Actor = "系统"
			}
		} else {
			// 卖家只看步骤与结论：复核退回是内部流转；受理备注、初审草案、复核意见都不给卖家看（结论理由在申诉本身的 decision_basis 里）
			if ev.Action == "return" {
				continue
			}
			ev.Note = nil
			if ev.Action != "conclude" && ev.Action != "recompute" {
				ev.Data = nil
			}
		}
		i := pos[aid]
		items[i].Events = append(items[i].Events, ev)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range items {
		if len(items[i].Events) == 0 {
			items[i].Events = append(items[i].Events, AppealEvent{Action: "submit", At: items[i].CreatedAt})
			if items[i].DecidedAt != nil {
				items[i].Events = append(items[i].Events, AppealEvent{Action: "conclude", At: *items[i].DecidedAt,
					Data: map[string]any{"status": items[i].Status}})
			}
		}
	}
	return nil
}

// writeAppealEvent 在事务里记一步时间线，经办人取上下文（后台会话 / 用户会话 / 系统）。
func writeAppealEvent(ctx context.Context, tx pgx.Tx, appealID int64, action, note string, data map[string]any, now time.Time) error {
	at, actor := enum.ActorSystem, (*int64)(nil)
	if s := auth.StaffSession(ctx); s != nil {
		at, actor = enum.ActorStaff, &s.SubjectID
	} else if s := auth.UserSession(ctx); s != nil {
		at, actor = enum.ActorUser, &s.SubjectID
	}
	return writeAppealEventAs(ctx, tx, appealID, action, at, actor, note, data, now)
}

// writeAppealEventAs 记一步时间线，经办人由调用方指定（系统自动受理在卖家的请求里发生，经办人记系统）。
func writeAppealEventAs(ctx context.Context, tx pgx.Tx, appealID int64, action string, at int16, actor *int64, note string, data map[string]any, now time.Time) error {
	var n *string
	if note != "" {
		n = &note
	}
	if data == nil {
		data = map[string]any{}
	}
	b, _ := json.Marshal(data)
	_, err := tx.Exec(ctx, `INSERT INTO trust_appeal_events (id, appeal_id, action, actor_type, actor_id, note, data, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, ids.New(), appealID, action, at, actor, n, b, now)
	return err
}

type appealCreateReq struct {
	ListingID    string   `json:"listing_id"` // target 为 grade 时不填
	Target       string   `json:"target"`
	Statement    string   `json:"statement"`
	EvidenceKeys []string `json:"evidence_keys"`
}

func (h *handlers) replyDays(ctx context.Context) int64 {
	if h.d.Settings != nil {
		if v, err := h.d.Settings.Int64(ctx, "trust_appeal_reply_days"); err == nil && v > 0 && v <= 30 {
			return v
		}
	}
	return 5
}

func (h *handlers) getAppeal(ctx context.Context, q db.Querier, id int64, admin bool) (TrustAppeal, int64, error) {
	a, seller, err := scanAppeal(q.QueryRow(ctx, `SELECT `+appealCols+appealFrom+` WHERE t.id = $1`, id), h.now(), admin)
	if db.IsNoRows(err) {
		return a, 0, httpx.NotFound("申诉不存在")
	}
	if err != nil {
		return a, 0, err
	}
	items := []TrustAppeal{a}
	err = h.attachEvents(ctx, q, items, []int64{id}, admin)
	return items[0], seller, err
}

// POST /api/console/sell/trust-appeals
func (h *handlers) createAppeal(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	uid, _ := auth.UserID(ctx)
	var req appealCreateReq
	if err := httpx.ReadJSON(w, r, &req, 64<<10); err != nil {
		return err
	}
	req.Target, req.Statement = strings.TrimSpace(req.Target), strings.TrimSpace(req.Statement)
	if !appealTargets[req.Target] {
		return httpx.BadRequest("target 取 authenticity / metering / stability / capacity / overhead / dispute / grade")
	}
	if n := utf8.RuneCountInString(req.Statement); n < 10 || n > 2000 {
		return httpx.BadRequest("申诉说明 10～2000 字")
	}
	if len(req.EvidenceKeys) > 10 {
		return httpx.BadRequest("证据文件最多 10 个")
	}
	var lid *int64
	if req.Target == "grade" {
		if req.ListingID != "" {
			return httpx.BadRequest("针对等级的申诉不填 listing_id")
		}
	} else {
		id, err := ids.Parse(ids.Listing, req.ListingID)
		if err != nil {
			return httpx.BadRequest("listing_id 不正确")
		}
		lid = &id
	}
	now := h.now()
	var out TrustAppeal
	var regraded bool
	err := db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		regraded = false
		if lid != nil {
			var seller int64
			var status int16
			err := tx.QueryRow(ctx, `SELECT seller_id, status FROM listings WHERE id = $1`, *lid).Scan(&seller, &status)
			if db.IsNoRows(err) || (err == nil && seller != uid) {
				return httpx.NotFound("挂牌不存在")
			}
			if err != nil {
				return err
			}
			if status != enum.ListingListed && status != enum.ListingPaused {
				return httpx.Conflict("只有在售或暂停中的挂牌有公开报告，可以申诉")
			}
		} else {
			var n int64
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM seller_profiles WHERE user_id = $1`, uid).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return httpx.NotFound("还没有开通卖出")
			}
		}
		keys, err := file.RequireOwned(ctx, tx, uid, enum.FileEvidence, req.EvidenceKeys)
		if err != nil {
			return err
		}
		ek := make([]string, 0, len(keys))
		for _, f := range keys {
			ek = append(ek, f.Key)
		}
		var open int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM trust_appeals WHERE seller_id = $1 AND status = ANY($2)`, uid, appealUnresolved).Scan(&open); err != nil {
			return err
		}
		if open >= MaxOpenAppeals {
			return httpx.Conflict("未结的申诉已达上限，请等运营处理后再提交")
		}
		id := ids.New()
		no := ids.NewNo("TA")
		deadline := AddWorkdays(now, int(h.replyDays(ctx)))
		_, err = tx.Exec(ctx, `INSERT INTO trust_appeals (id, appeal_no, seller_id, listing_id, target, statement, evidence_keys, reply_deadline, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9)`, id, no, uid, lid, req.Target, req.Statement, ek, deadline, now)
		if db.IsUniqueViolation(err, "trust_appeals_open_uq") {
			return httpx.Conflict("这一项已有未结的申诉")
		}
		if err != nil {
			return err
		}
		if err := writeAppealEvent(ctx, tx, id, "submit", "", nil, now); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "trust_appeal.create", ObjectType: "trust_appeal", ObjectID: ids.Format(TrustAppealKind, id),
			After: map[string]any{"target": req.Target, "listing_id": req.ListingID, "evidence": len(ek)}}); err != nil {
			return err
		}
		// 提交即由系统受理并预填结论草案；草案依据充分的系统直接出结论
		regraded, err = h.autoAcceptAppeal(ctx, tx, id, uid, lid, req.Target, no, deadline, now)
		if err != nil {
			return err
		}
		a, _, err := h.getAppeal(ctx, tx, id, false)
		out = a
		return err
	})
	if err != nil {
		return err
	}
	if out.ShortCode != nil {
		h.cache.InvalidateTrust(ctx, *out.ShortCode)
	}
	if regraded {
		h.cache.InvalidateSeller(ctx, h.d.DB, uid)
	}
	httpx.WriteJSON(w, http.StatusCreated, out)
	return nil
}

// GET /api/console/sell/trust-appeals
func (h *handlers) myAppeals(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	uid, _ := auth.UserID(ctx)
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	return h.listAppeals(w, r, pg, `t.seller_id = $1`, []any{uid}, false)
}

func (h *handlers) listAppeals(w http.ResponseWriter, r *http.Request, pg httpx.Page, where string, args []any, admin bool) error {
	ctx := r.Context()
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM trust_appeals t LEFT JOIN listings l ON l.id = t.listing_id WHERE `+where, args...).Scan(&total); err != nil {
		return err
	}
	items, err := h.loadAppeals(ctx, where, args, admin, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, pg))
	return nil
}

// POST /api/console/sell/trust-appeals/{id}/withdraw（出结论前任何阶段）
func (h *handlers) withdrawAppeal(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	uid, _ := auth.UserID(ctx)
	id, err := httpx.PathID(r, "id", TrustAppealKind)
	if err != nil {
		return err
	}
	var short *string
	now := h.now()
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var seller int64
		var st int16
		err := tx.QueryRow(ctx, `SELECT t.seller_id, t.status, l.short_code FROM trust_appeals t LEFT JOIN listings l ON l.id = t.listing_id
			WHERE t.id = $1 FOR UPDATE OF t`, id).Scan(&seller, &st, &short)
		if db.IsNoRows(err) || (err == nil && seller != uid) {
			return httpx.NotFound("申诉不存在")
		}
		if err != nil {
			return err
		}
		if !unresolved(st) {
			return httpx.Conflict("已出结论或已撤回的申诉不能撤回")
		}
		if _, err := tx.Exec(ctx, `UPDATE trust_appeals SET status = $2, updated_at = $3 WHERE id = $1`, id, AppealWithdrawn, now); err != nil {
			return err
		}
		if err := writeAppealEvent(ctx, tx, id, "withdraw", "", nil, now); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "trust_appeal.withdraw", ObjectType: "trust_appeal", ObjectID: ids.Format(TrustAppealKind, id),
			Before: map[string]any{"status": appealStatusCodes[st]}})
	})
	if err != nil {
		return err
	}
	if short != nil {
		h.cache.InvalidateTrust(ctx, *short)
	}
	httpx.OK(w, map[string]any{"id": ids.Format(TrustAppealKind, id), "status": appealStatusCodes[AppealWithdrawn]})
	return nil
}

// ---- 管理端 ----

// GET /api/admin/trust-appeals?status=open,processing|pending|closed&target=&seller_id=&short_code=&overdue=true
func (h *handlers) adminAppeals(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	qs := r.URL.Query()
	var conds []string
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	if s := strings.TrimSpace(qs.Get("status")); s != "" {
		var sts []int16
		for _, p := range strings.Split(s, ",") {
			switch p = strings.TrimSpace(p); p {
			case "pending":
				sts = append(sts, appealUnresolved...)
			case "closed":
				sts = append(sts, AppealCorrected, AppealMaintained, AppealRejected)
			default:
				found := false
				for k, v := range appealStatusCodes {
					if v == p {
						sts, found = append(sts, k), true
					}
				}
				if !found {
					return httpx.BadRequest("status 取 open / processing / reviewing / corrected / maintained / rejected / withdrawn / pending / closed（可逗号分隔）")
				}
			}
		}
		conds = append(conds, "t.status = ANY("+arg(sts)+")")
	}
	if s := strings.TrimSpace(qs.Get("target")); s != "" {
		if !appealTargets[s] {
			return httpx.BadRequest("target 不正确")
		}
		conds = append(conds, "t.target = "+arg(s))
	}
	if s := strings.TrimSpace(qs.Get("seller_id")); s != "" {
		id, err := ids.Parse(ids.User, s)
		if err != nil {
			return httpx.BadRequest("seller_id 不正确")
		}
		conds = append(conds, "t.seller_id = "+arg(id))
	}
	if s := strings.TrimSpace(qs.Get("short_code")); s != "" {
		conds = append(conds, "l.short_code = "+arg(strings.ToLower(s)))
	}
	if qs.Get("overdue") == "true" {
		conds = append(conds, "t.status IN (1, 5, 6) AND t.reply_deadline < "+arg(h.now()))
	}
	where := "true"
	if len(conds) > 0 {
		where = strings.Join(conds, " AND ")
	}
	return h.listAppeals(w, r, pg, where, args, true)
}

// AppealDay 是申诉详情里近 30 天逐日的原始数据（挂牌类只算该挂牌，等级类算该卖家全部挂牌）。
type AppealDay struct {
	Day         string `json:"day"`
	Requests    int64  `json:"requests"` // 有效请求（listing_stats_5m：req_n − 冲正）
	Success     int64  `json:"success"`
	Err429      int64  `json:"err_429"`
	SuccessRate *int64 `json:"success_rate_ppm"` // 成功 ÷（有效请求 − 429）
	Judged      int64  `json:"meter_judged"`
	Consistent  int64  `json:"meter_consistent"`
	Checks      int64  `json:"checks"` // 例行抽检有结论的次数
	ChecksPass  int64  `json:"checks_passed"`
}

// AppealCheck 是近 30 天的一次验真或抽检。
type AppealCheck struct {
	ReportID  string `json:"report_id"`
	ShortCode string `json:"short_code"`
	TrustCheckRecord
}

// AdminAppealDetail 是 GET /api/admin/trust-appeals/{id} 的响应。
type AdminAppealDetail struct {
	Appeal TrustAppeal       `json:"appeal"`
	Report *TrustReport      `json:"report"` // 挂牌类：该挂牌当前的可信报告（下架后为 null）
	Grade  *SellerGrade      `json:"grade"`  // 卖家当前（每日）等级
	Daily  []AppealDay       `json:"daily"`
	Checks []AppealCheck     `json:"checks"`
	Others []TrustAppeal     `json:"others"` // 该卖家的其他申诉（最近 20 条）
	Labels map[string]string `json:"target_labels"`
}

func (h *handlers) adminAppeal(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	id, err := httpx.PathID(r, "id", TrustAppealKind)
	if err != nil {
		return err
	}
	a, seller, err := h.getAppeal(ctx, h.d.DB, id, true)
	if err != nil {
		return err
	}
	now := h.now()
	out := AdminAppealDetail{Appeal: a, Daily: []AppealDay{}, Checks: []AppealCheck{}, Labels: appealTargetLabels}
	if a.ShortCode != nil {
		rep, err := BuildTrustReport(ctx, h.d.DB, h.d.Settings, now, *a.ShortCode)
		if err != nil {
			return err
		}
		out.Report = rep
	}
	var raw []byte
	if err := h.d.DB.QueryRow(ctx, `SELECT metrics FROM seller_grades WHERE seller_id = $1`, seller).Scan(&raw); err != nil && !db.IsNoRows(err) {
		return err
	}
	if len(raw) > 0 {
		var g SellerGrade
		if json.Unmarshal(raw, &g) == nil {
			out.Grade = &g
		}
	}
	var lid int64
	if a.ListingID != nil {
		lid, _ = ids.Parse(ids.Listing, *a.ListingID)
	}
	from := now.Add(-30 * 24 * time.Hour)
	days := map[string]*AppealDay{}
	day := func(d time.Time) *AppealDay {
		k := d.Format(time.DateOnly)
		if days[k] == nil {
			days[k] = &AppealDay{Day: k}
		}
		return days[k]
	}
	// 范围：挂牌类 = 该挂牌；等级类 = 该卖家全部挂牌
	scope := `l.seller_id = $1 AND ($2::bigint = 0 OR l.id = $2)`
	rows, err := h.d.DB.Query(ctx, `SELECT (s.bucket_start AT TIME ZONE 'Asia/Shanghai')::date, COALESCE(sum(s.req_n - s.reversed_related_n), 0)::bigint,
			COALESCE(sum(s.success_n - s.reversed_related_n), 0)::bigint, COALESCE(sum(s.err_429_n), 0)::bigint
		  FROM listing_stats_5m s JOIN listings l ON l.id = s.listing_id WHERE `+scope+` AND s.bucket_start >= $3 GROUP BY 1`, seller, lid, from)
	if err != nil {
		return err
	}
	for rows.Next() {
		var d time.Time
		var req, ok, e429 int64
		if err := rows.Scan(&d, &req, &ok, &e429); err != nil {
			rows.Close()
			return err
		}
		x := day(d)
		x.Requests, x.Success, x.Err429 = req, ok, e429
		x.SuccessRate = ratioPPM(ok, req-e429)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = h.d.DB.Query(ctx, `SELECT (request_time AT TIME ZONE 'Asia/Shanghai')::date, count(*) FILTER (WHERE meter_state IN (1, 2, 3, 5)),
			count(*) FILTER (WHERE meter_state IN (1, 3))
		  FROM usage_records WHERE seller_id = $1 AND ($2::bigint = 0 OR listing_id = $2) AND request_time >= $3 AND billing_state = 1 GROUP BY 1`, seller, lid, from)
	if err != nil {
		return err
	}
	for rows.Next() {
		var d time.Time
		var j, c int64
		if err := rows.Scan(&d, &j, &c); err != nil {
			rows.Close()
			return err
		}
		x := day(d)
		x.Judged, x.Consistent = j, c
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = h.d.DB.Query(ctx, `SELECT r.id, l.short_code, r.trigger, r.verdict, r.decision, r.finished_at
		  FROM verification_reports r JOIN listings l ON l.id = r.listing_id
		 WHERE `+scope+` AND r.state = 3 AND r.finished_at >= $3 AND r.verdict IS NOT NULL ORDER BY r.finished_at DESC LIMIT 200`, seller, lid, from)
	if err != nil {
		return err
	}
	for rows.Next() {
		var rid int64
		var c AppealCheck
		var trig int16
		var verdict, decision *int16
		if err := rows.Scan(&rid, &c.ShortCode, &trig, &verdict, &decision, &c.FinishedAt); err != nil {
			rows.Close()
			return err
		}
		c.ReportID, c.Trigger = ids.Format(ids.VerifyReport, rid), enum.VerifyTrigger(trig)
		if verdict != nil {
			v := enum.Verdict(*verdict)
			c.Verdict = &v
			c.Approved = *verdict == int16(enum.VerdictGray) && decision != nil && *decision == int16(enum.ApprovalApproved)
		}
		out.Checks = append(out.Checks, c)
		if trig == int16(enum.TriggerSample) && verdict != nil && (*verdict != int16(enum.VerdictGray) || decision != nil) {
			x := day(c.FinishedAt.In(clock.Shanghai))
			x.Checks++
			if *verdict == int16(enum.VerdictPass) || c.Approved {
				x.ChecksPass++
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for d := from.In(clock.Shanghai); !d.After(now.In(clock.Shanghai)); d = d.AddDate(0, 0, 1) {
		k := d.Format(time.DateOnly)
		if x := days[k]; x != nil {
			out.Daily = append(out.Daily, *x)
		} else {
			out.Daily = append(out.Daily, AppealDay{Day: k})
		}
	}
	if out.Others, err = h.loadAppeals(ctx, `t.seller_id = $1 AND t.id <> $2`, []any{seller, id}, true, 20, 0); err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

type appealNoteReq struct {
	Note string `json:"note"`
}

// lockAppeal 锁一条申诉，返回状态、卖家、挂牌、对象、短码、初审人、草案。
type lockedAppeal struct {
	status     int16
	seller     int64
	listing    *int64
	target, no string
	short      *string
	proposer   *int64
	proposal   []byte
	deadline   time.Time
}

func lockAppeal(ctx context.Context, tx pgx.Tx, id int64) (lockedAppeal, error) {
	var x lockedAppeal
	err := tx.QueryRow(ctx, `SELECT t.status, t.seller_id, t.listing_id, t.target, t.appeal_no, l.short_code, t.proposer_id, t.proposal, t.reply_deadline
		FROM trust_appeals t LEFT JOIN listings l ON l.id = t.listing_id WHERE t.id = $1 FOR UPDATE OF t`, id).
		Scan(&x.status, &x.seller, &x.listing, &x.target, &x.no, &x.short, &x.proposer, &x.proposal, &x.deadline)
	if db.IsNoRows(err) {
		return x, httpx.NotFound("申诉不存在")
	}
	return x, err
}

// validateProposal 校验初审草案（now 用于剔除时段的范围）。
func validateProposal(p *AppealProposal, target string, now time.Time, windowDays int64) error {
	p.Reason, p.PublicNote = strings.TrimSpace(p.Reason), strings.TrimSpace(p.PublicNote)
	if _, ok := decisionStatus[p.Decision]; !ok {
		return httpx.BadRequest("decision 取 correct（更正）/ maintain（维持）/ reject（驳回）")
	}
	if n := utf8.RuneCountInString(p.Reason); n < 5 || n > 2000 {
		return httpx.BadRequest("结论理由必填（5～2000 字，复核通过后卖家能看到）")
	}
	hasPeriod := p.ExcludeFrom != nil || p.ExcludeTo != nil
	if p.Decision != "correct" {
		if p.PublicNote != "" || hasPeriod || len(p.ExcludeCriteria) > 0 || p.Recompute {
			return httpx.BadRequest("维持、驳回时不填标注说明、剔除时段，也不重算")
		}
		return nil
	}
	if n := utf8.RuneCountInString(p.PublicNote); n < 5 || n > 500 {
		return httpx.BadRequest("更正时须写标注说明（5～500 字）")
	}
	if !hasPeriod {
		if len(p.ExcludeCriteria) > 0 {
			return httpx.BadRequest("没有剔除时段时不选剔除指标")
		}
		return nil
	}
	if target != "grade" && len(appealPeriodCriteria(target, nil)) == 0 {
		return httpx.BadRequest("这一类申诉不影响等级计算，不能剔除时段样本，只能写标注说明")
	}
	if p.ExcludeFrom == nil || p.ExcludeTo == nil {
		return httpx.BadRequest("剔除时段要同时填开始和结束")
	}
	f, t := p.ExcludeFrom.UTC(), p.ExcludeTo.UTC()
	p.ExcludeFrom, p.ExcludeTo = &f, &t
	switch {
	case !t.After(f):
		return httpx.BadRequest("剔除时段的结束要晚于开始")
	case t.Sub(f) > MaxExcludeSpan:
		return httpx.BadRequest("剔除时段最长 7 天（更长的不是偶发故障，应走认定或冻结等其他处理）")
	case t.After(now.Add(time.Minute)):
		return httpx.BadRequest("剔除时段不能晚于现在")
	case f.Before(now.Add(-time.Duration(windowDays) * 24 * time.Hour)):
		return httpx.BadRequest(fmt.Sprintf("剔除时段只能在近 %d 天（等级统计窗口）内", windowDays))
	}
	allowed := map[string]bool{}
	if target == "grade" {
		allowed = periodCriteria
	} else {
		for _, k := range appealPeriodCriteria(target, nil) {
			allowed[k] = true
		}
	}
	seen := map[string]bool{}
	var crit []string
	for _, k := range p.ExcludeCriteria {
		if !allowed[k] {
			return httpx.BadRequest("剔除指标 " + k + " 与申诉对象不对应")
		}
		if !seen[k] {
			seen[k] = true
			crit = append(crit, k)
		}
	}
	if target == "grade" && len(crit) == 0 {
		return httpx.BadRequest("等级类申诉剔除时段时须选剔除哪几项指标")
	}
	p.ExcludeCriteria = crit
	return nil
}

type appealConcludeReq struct {
	AppealProposal
	Note string `json:"note"` // 内部备注（选填，不给卖家看）
}

// POST /api/admin/trust-appeals/{id}/conclude（运营：出结论，一次生效；把「初审 → 另一人复核」合成这一步）。
// 处理中的申诉都可以出结论；系统预填的草案只是参考，可改。
func (h *handlers) concludeAppeal(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	id, err := httpx.PathID(r, "id", TrustAppealKind)
	if err != nil {
		return err
	}
	var req appealConcludeReq
	if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
		return err
	}
	req.Note = strings.TrimSpace(req.Note)
	if utf8.RuneCountInString(req.Note) > 1000 {
		return httpx.BadRequest("内部备注不超过 1000 字")
	}
	me, err := staffOf(ctx)
	if err != nil {
		return err
	}
	now := h.now()
	rules := LoadGradeRules(ctx, h.d.Settings)
	var out TrustAppeal
	var short *string
	var seller int64
	var regraded bool
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		x, err := lockAppeal(ctx, tx, id)
		if err != nil {
			return err
		}
		short, seller = x.short, x.seller
		if x.status != AppealProcessing {
			return httpx.Conflict("只有处理中的申诉可以出结论")
		}
		p := req.AppealProposal
		if err := validateProposal(&p, x.target, now, rules.WindowDays); err != nil {
			return err
		}
		regraded, err = h.applyAppealConclusion(ctx, tx, id, x, p, me, req.Note, rules, now)
		if err != nil {
			return err
		}
		a, _, err := h.getAppeal(ctx, tx, id, true)
		out = a
		return err
	})
	if err != nil {
		return err
	}
	if short != nil {
		h.cache.InvalidateTrust(ctx, *short)
	}
	if regraded {
		h.cache.InvalidateSeller(ctx, h.d.DB, seller)
	}
	httpx.OK(w, out)
	return nil
}

// applyAppealConclusion 让一份已校验的结论生效（与调用方同一事务）：写结论与剔除时段、时间线、站内信，更正且要求重算的立即重算这个卖家。
// me = 0 是系统（自动结论，审计由调用方经 automation.Done 写）；否则是出结论的员工（这里写审计 trust_appeal.conclude）。
// 返回卖家等级是否因此变化（调用方事务提交后清缓存）。
func (h *handlers) applyAppealConclusion(ctx context.Context, tx pgx.Tx, id int64, x lockedAppeal, p AppealProposal, me int64, note string,
	rules GradeRules, now time.Time) (bool, error) {
	st := decisionStatus[p.Decision]
	var pub, rn *string
	if p.PublicNote != "" {
		pub = &p.PublicNote
	}
	if note != "" {
		rn = &note
	}
	var crit []string
	if p.ExcludeFrom != nil {
		crit = appealPeriodCriteria(x.target, p.ExcludeCriteria)
	}
	var arbiter any
	actorType, actor := enum.ActorSystem, (*int64)(nil)
	if me != 0 {
		arbiter, actorType, actor = me, enum.ActorStaff, &me
	}
	pb, _ := json.Marshal(p)
	if _, err := tx.Exec(ctx, `UPDATE trust_appeals SET status = $2, decision_basis = $3, public_note = $4, exclude_from = $5, exclude_to = $6,
		exclude_criteria = $7, arbiter_id = $8, decided_at = $9, review_note = $10, proposal = $11, proposer_id = $8, proposed_at = $9, updated_at = $9 WHERE id = $1`,
		id, st, p.Reason, pub, p.ExcludeFrom, p.ExcludeTo, crit, arbiter, now, rn, pb); err != nil {
		return false, err
	}
	oid := ids.Format(TrustAppealKind, id)
	data := map[string]any{"status": appealStatusCodes[st], "decision": p.Decision, "reason": p.Reason}
	if pub != nil {
		data["public_note"] = p.PublicNote
	}
	if p.ExcludeFrom != nil {
		data["exclude_from"], data["exclude_to"], data["exclude_criteria"] = p.ExcludeFrom, p.ExcludeTo, crit
	}
	if me == 0 {
		data["auto"] = true
	}
	if err := writeAppealEventAs(ctx, tx, id, "conclude", actorType, actor, note, data, now); err != nil {
		return false, err
	}
	if me != 0 {
		if err := audit.Write(ctx, tx, audit.Entry{Action: "trust_appeal.conclude", ObjectType: "trust_appeal", ObjectID: oid,
			Before: map[string]any{"status": appealStatusCodes[x.status]}, After: data}); err != nil {
			return false, err
		}
	}
	body := fmt.Sprintf("你对「%s」的申诉 %s 已出结论：%s。理由：%s", appealTargetLabels[x.target], x.no, decisionLabels[p.Decision], p.Reason)
	if pub != nil {
		body += "\n标注说明：" + p.PublicNote
	}
	if p.ExcludeFrom != nil {
		body += fmt.Sprintf("\n已从卖家等级计算中剔除 %s 至 %s（北京时间）的样本。", p.ExcludeFrom.In(clock.Shanghai).Format("2006-01-02 15:04"),
			p.ExcludeTo.In(clock.Shanghai).Format("2006-01-02 15:04"))
	}
	if _, err := notify.Send(ctx, tx, notify.Message{UserID: x.seller, Kind: notify.KindTrustAppeal, Title: "申诉已出结论：" + decisionLabels[p.Decision],
		Body: body, Target: "/sell/grade?tab=appeals"}); err != nil {
		return false, err
	}
	if st != AppealCorrected || !p.Recompute {
		return false, nil
	}
	changed, g, err := RecomputeSeller(ctx, tx, rules, now, x.seller)
	if err != nil || g == nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE trust_appeals SET recomputed_at = $2 WHERE id = $1`, id, now); err != nil {
		return false, err
	}
	if err := writeAppealEventAs(ctx, tx, id, "recompute", actorType, actor, "", map[string]any{"grade": g.Grade, "formula_grade": g.FormulaGrade}, now); err != nil {
		return false, err
	}
	e := audit.Entry{Action: "seller_grade.recompute_one", ObjectType: "seller_grade", ObjectID: ids.Format(ids.User, x.seller),
		After: map[string]any{"grade": g.Grade, "formula_grade": g.FormulaGrade, "changed": changed, "appeal": oid}}
	if me == 0 {
		e.ActorType = enum.ActorSystem
	}
	return changed, audit.Write(ctx, tx, e)
}

// registerTrust 注册可信报告、等级、申诉的接口（module.go 的 Register 调用）。
func registerTrust(r *app.Router, h *handlers) {
	hh := httpx.Handle
	r.Public("GET /api/market/listings/{short_code}/trust-report", hh(h.trustReport))
	r.Public("GET /api/market/trust-methodology", hh(h.methodology))
	r.Public("GET /api/market/sellers", hh(h.sellers))

	r.Console("GET /api/console/sell/grade", hh(h.myGrade))
	r.Console("GET /api/console/sell/trust-appeals", hh(h.myAppeals))
	r.Seller("POST /api/console/sell/trust-appeals", hh(h.createAppeal))
	r.Seller("POST /api/console/sell/trust-appeals/{id}/withdraw", hh(h.withdrawAppeal))

	// 提交申诉后系统自动受理，运营提交结论后立即生效。
	r.Admin("GET /api/admin/trust-appeals", app.Operator, hh(h.adminAppeals))
	r.Admin("GET /api/admin/trust-appeals/{id}", app.Operator, hh(h.adminAppeal))
	r.Admin("POST /api/admin/trust-appeals/{id}/conclude", app.Operator, hh(h.concludeAppeal))

	// 卖家等级管理与人工调整
	r.Admin("GET /api/admin/seller-grades", app.Operator, hh(h.adminGrades))
	r.Admin("GET /api/admin/seller-grades/summary", app.Operator, hh(h.adminGradeSummary))
	r.Admin("POST /api/admin/seller-grades/recompute", app.Operator, hh(h.adminRecomputeGrades))
	r.Admin("GET /api/admin/seller-grades/{seller_id}", app.Operator, hh(h.adminGradeDetail))
	r.Admin("POST /api/admin/seller-grades/{seller_id}/recompute", app.Operator, hh(h.adminRecomputeSeller))
	r.Admin("POST /api/admin/seller-grades/{seller_id}/overrides", app.Operator, hh(h.requestOverride))
	r.Admin("GET /api/admin/grade-overrides", app.Operator, hh(h.adminOverrides))
	r.Admin("POST /api/admin/grade-overrides/{id}/approve", app.SuperOnly, hh(h.approveOverride))
	r.Admin("POST /api/admin/grade-overrides/{id}/reject", app.SuperOnly, hh(h.rejectOverride))
	r.Admin("POST /api/admin/grade-overrides/{id}/cancel", app.Operator, hh(h.cancelOverride))
	r.Admin("POST /api/admin/grade-overrides/{id}/revoke", app.Operator, hh(h.revokeOverride))
}
