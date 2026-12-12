package settlement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/file"
	"speedtoken/server/internal/market"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/wallet"
)

// 卖家质量违约的认定程序。
//
// 流程：运营立案（草稿：选挂牌、类别、涉事时段，整理证据包）→ 披露（卖家可见证据包，申诉截止 = 披露后 5 个工作日）
// → 卖家申诉（文字 + 附件 + 可要求复测，截止前可覆盖）→ 运营登记复测结果（卖家要求复测时，出结论前必须登记）
// → 运营出结论（成立 / 不成立 + 依据；成立时可把时段收窄）→ 超管复核（不能是出结论的人）：退回回到出结论前的状态，
// 通过即结案——不成立解除暂挂；成立对收窄后时段内该挂牌的成交明细生成全额冲正（reversal_reason = investigation，
// 买家按原支付来源退回，卖家侧按 10.6 扣回顺序，已进结算申请 / 已结算 / 已转入余额的记欠款），再解除暂挂。草稿可撤销（解除暂挂）。
//
// 暂挂：立案时（披露时再补一次，接住立案后才入账的明细）给「该挂牌、涉事时段（按请求时间）、成交明细、尚未进入已锁定或已结清
// 对账单」的明细打 investigation 暂挂（AddHold，与财务暂挂同一函数，pending / payable 记账照旧）。只记本程序实际打上的
// （seller_case_holds），结案或撤销时只解除这些。已进入已锁定对账单、结算申请或已结清的明细不打暂挂（金额已锁定），
// 成立时照样冲正、记欠款。
//
// 申诉期：申诉期内卖家没申诉，运营不能出结论（保证卖家的 5 个工作日）；卖家已申诉的，运营可以出结论（出结论后申诉锁定，
// 复核退回后在截止前仍可改）。截止后没申诉，运营可以直接出结论。
//
// 职责分离：立案、取证、披露、撤销、复测、出结论由运营（超管也可以）；复核只能超管，且不能是出结论的人。
// 冲正在复核通过的同一事务里生成，审计记复核人；买家钱包缓存在提交后失效（wallet.NotifyChanged，由处理函数调用）。

// MaxCasePeriod 是一条认定程序涉事时段的最长跨度：冲正只限证据覆盖的时段（「不做无证据的整段追溯」），
// 半年足以覆盖一个观察期加几期对账单，更长的按多个程序分别取证。
const MaxCasePeriod = 183 * 24 * time.Hour

// CaseAppealWorkdays 是披露后卖家的申诉期（5 个工作日，与争议、可信报告申诉同口径）。
const CaseAppealWorkdays = 5

// 证据包上限：样本条数、单字段字数、附件个数。
const (
	caseMaxSamples   = 200
	caseMaxFieldRune = 4000
	caseMaxFiles     = 20
	caseMaxAppealKey = 10
)

var caseKindLabel = map[int16]string{enum.CaseAdulteration: "掺假", enum.CaseMetering: "计量虚报", enum.CaseDuplicateID: "响应 ID 重复",
	enum.CaseTampering: "响应被改写或夹带内容", enum.CaseAddress: "接口地址异常", enum.CaseSourceBreach: "货源保证违约", enum.CaseOther: "其他"}

// 复测结果。
var retestResults = map[string]string{"confirmed": "复测证实", "not_confirmed": "复测未证实", "inconclusive": "复测无法判断"}

// ---- 证据包与 DTO ----

// CaseSample 是证据包里的一条样本（请求摘要可脱敏，但要足以让卖家复核）。
type CaseSample struct {
	RequestID       string     `json:"request_id,omitempty"` // 可选：平台请求 ID（req_…）
	At              *time.Time `json:"at,omitempty"`         // 请求时间
	RequestSummary  string     `json:"request_summary"`
	ResponseSummary string     `json:"response_summary"` // 卖家接口响应摘要
	Baseline        string     `json:"baseline"`         // 对照基线（官方端点响应或基线值）
	Diff            string     `json:"diff"`             // 差异说明
}

// caseEvidence 是 seller_cases.evidence 的存储形式。
type caseEvidence struct {
	Samples         []CaseSample `json:"samples"`
	BaselineVersion string       `json:"baseline_version"`
	Note            string       `json:"note"`
	FileKeys        []string     `json:"file_keys"`
}

// CaseFile 是证据、申诉、复测附件的展示信息。
type CaseFile struct {
	Key         string `json:"key"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	ContentType string `json:"content_type"`
	PreviewURL  string `json:"preview_url"`
}

// CaseEvidenceDTO 是证据包。
type CaseEvidenceDTO struct {
	Samples         []CaseSample `json:"samples"`
	BaselineVersion string       `json:"baseline_version"`
	Note            string       `json:"note"`
	Files           []CaseFile   `json:"files"`
}

// CaseAppeal 是卖家申诉。
type CaseAppeal struct {
	Text          string     `json:"text"`
	Files         []CaseFile `json:"files"`
	RequestRetest bool       `json:"request_retest"`
	AppealedAt    time.Time  `json:"appealed_at"`
}

// CaseRetest 是复测登记。
type CaseRetest struct {
	Result           string     `json:"result"` // confirmed / not_confirmed / inconclusive
	Note             string     `json:"note"`
	Files            []CaseFile `json:"files"`
	PerformedAt      *time.Time `json:"performed_at"`
	RegisteredBy     *string    `json:"registered_by,omitempty"` // 管理端
	RegisteredByName *string    `json:"registered_by_name,omitempty"`
	RegisteredAt     time.Time  `json:"registered_at"`
}

// CaseConclusion 是运营结论（卖家端只在结案后可见）。
type CaseConclusion struct {
	Result          enum.CaseResult `json:"result"`
	Basis           string          `json:"basis"`
	PeriodFrom      *time.Time      `json:"period_from"` // 成立时的冲正时段；不成立为 null
	PeriodTo        *time.Time      `json:"period_to"`
	ConcludedBy     *string         `json:"concluded_by,omitempty"` // 管理端
	ConcludedByName *string         `json:"concluded_by_name,omitempty"`
	ConcludedAt     time.Time       `json:"concluded_at"`
}

// CaseReview 是一条超管复核记录（只管理端）。
type CaseReview struct {
	Decision     string          `json:"decision"` // approve / return
	Note         *string         `json:"note"`
	ReviewerID   string          `json:"reviewer_id"`
	ReviewerName *string         `json:"reviewer_name,omitempty"`
	CreatedAt    time.Time       `json:"created_at"`
	Conclusion   json.RawMessage `json:"conclusion"` // 当时结论快照 {result, basis, period_from, period_to, concluded_by}
}

// CaseOutcome 是结案结果。
type CaseOutcome struct {
	ReversedEntries int64 `json:"reversed_entries"`
	ReversedGross   int64 `json:"reversed_gross_micros"`
	ReversedIncome  int64 `json:"reversed_income_micros"` // 卖家收入冲回（正数）
	Refunded        int64 `json:"refunded_micros"`        // 退回买家
	DebtAdded       int64 `json:"debt_added_micros"`      // 已进结算申请、已结或已转入余额的部分记成的欠款
	ReleasedHolds   int64 `json:"released_holds"`
}

// CaseEntryStats 是涉事明细统计。
type CaseEntryStats struct {
	Count     int64 `json:"count"`
	Gross     int64 `json:"gross_micros"`
	HeldCount int64 `json:"held_count"` // 本程序当前暂挂着的
	HeldGross int64 `json:"held_gross_micros"`
}

// CaseListing 是挂牌摘要。
type CaseListing struct {
	ID        string             `json:"id"`
	ShortCode string             `json:"short_code"`
	Name      string             `json:"name"`
	ModelCode string             `json:"model_code"`
	Status    enum.ListingStatus `json:"status"`
}

// CaseCan 是管理端按状态与当前账号算出的可做操作。
type CaseCan struct {
	EditEvidence bool `json:"edit_evidence"`
	Disclose     bool `json:"disclose"`
	Cancel       bool `json:"cancel"`
	Retest       bool `json:"retest"`
	Conclude     bool `json:"conclude"`
	Review       bool `json:"review"`
}

// CaseCancel 是撤销信息。
type CaseCancel struct {
	Reason string    `json:"reason"`
	By     string    `json:"by"`
	ByName *string   `json:"by_name,omitempty"`
	At     time.Time `json:"at"`
}

// CaseDTO 是认定程序详情。管理端与卖家端共用，卖家端不带 opened_by、pause_ref、reviews、cancel、can 等内部字段，
// conclusion、outcome 只在结案后给。
type CaseDTO struct {
	ID              string           `json:"id"`
	Status          enum.CaseStatus  `json:"status"`
	Kind            enum.CaseKind    `json:"kind"`
	KindLabel       string           `json:"kind_label"`
	Listing         CaseListing      `json:"listing"`
	SellerID        string           `json:"seller_id"`
	SellerName      string           `json:"seller_name,omitempty"`
	PeriodFrom      time.Time        `json:"period_from"`
	PeriodTo        time.Time        `json:"period_to"`
	Summary         string           `json:"summary"`
	Evidence        *CaseEvidenceDTO `json:"evidence"`
	OpenedBy        string           `json:"opened_by,omitempty"`
	OpenedAt        time.Time        `json:"opened_at"`
	DisclosedAt     *time.Time       `json:"disclosed_at"`
	AppealDeadline  *time.Time       `json:"appeal_deadline"`
	AppealOpen      bool             `json:"appeal_open"` // 现在还能提交 / 修改申诉
	Appeal          *CaseAppeal      `json:"appeal"`
	Retest          *CaseRetest      `json:"retest"`
	RetestPending   bool             `json:"retest_pending"` // 卖家要求复测、还没登记结果
	Conclusion      *CaseConclusion  `json:"conclusion"`
	ReviewedAt      *time.Time       `json:"reviewed_at,omitempty"`
	ClosedAt        *time.Time       `json:"closed_at"`
	Outcome         *CaseOutcome     `json:"outcome"`
	Entries         CaseEntryStats   `json:"entries"`
	ConcludedStats  *CaseEntryStats  `json:"concluded_entries,omitempty"` // 管理端：结论时段内的明细（成立时冲正的范围）
	PauseRef        json.RawMessage  `json:"pause_ref,omitempty"`
	Reviews         []CaseReview     `json:"reviews,omitempty"`
	Cancel          *CaseCancel      `json:"cancel,omitempty"`
	Can             *CaseCan         `json:"can,omitempty"`
	ConcludeBlocker *string          `json:"conclude_blocker,omitempty"` // 管理端：现在不能出结论的原因
}

// CaseListItem 是列表的一行。
type CaseListItem struct {
	ID             string           `json:"id"`
	Status         enum.CaseStatus  `json:"status"`
	Kind           enum.CaseKind    `json:"kind"`
	KindLabel      string           `json:"kind_label"`
	Listing        CaseListing      `json:"listing"`
	SellerID       string           `json:"seller_id"`
	SellerName     string           `json:"seller_name,omitempty"`
	PeriodFrom     time.Time        `json:"period_from"`
	PeriodTo       time.Time        `json:"period_to"`
	Summary        string           `json:"summary"`
	OpenedAt       time.Time        `json:"opened_at"`
	DisclosedAt    *time.Time       `json:"disclosed_at"`
	AppealDeadline *time.Time       `json:"appeal_deadline"`
	AppealOpen     bool             `json:"appeal_open"`
	Appealed       bool             `json:"appealed"`
	RequestRetest  bool             `json:"request_retest"`
	RetestDone     bool             `json:"retest_done"`
	Result         *enum.CaseResult `json:"result"` // 卖家端只在结案后给
	ConcludedBy    *string          `json:"concluded_by,omitempty"`
	ClosedAt       *time.Time       `json:"closed_at"`
}

// ---- 行 ----

type caseRow struct {
	ID, ListingID, SellerID          int64
	Kind, Status                     int16
	PeriodFrom, PeriodTo             time.Time
	Summary                          string
	Evidence                         caseEvidence
	PauseRef                         []byte
	OpenedBy                         int64
	OpenedAt                         time.Time
	DisclosedAt, AppealDeadline      *time.Time
	AppealText                       *string
	AppealKeys                       []string
	AppealRetest                     bool
	AppealedAt                       *time.Time
	RetestResult, RetestNote         *string
	RetestKeys                       []string
	RetestPerformed                  *time.Time
	RetestBy                         *int64
	RetestAt                         *time.Time
	Result                           *int16
	Basis                            *string
	ConcludedFrom, ConcludedTo       *time.Time
	ConcludedBy                      *int64
	ConcludedAt                      *time.Time
	PreConclude                      *int16
	ReviewedBy                       *int64
	ReviewedAt, ClosedAt             *time.Time
	Outcome                          []byte
	CancelReason                     *string
	CancelledBy                      *int64
	CancelledAt                      *time.Time
	ListingShort, ListingName, Model string
	ListingStatus                    int16
}

const caseCols = `c.id, c.listing_id, c.seller_id, c.kind, c.status, c.period_from, c.period_to, c.summary, c.evidence, c.pause_ref,
	c.opened_by, c.opened_at, c.disclosed_at, c.appeal_deadline, c.appeal_text, c.appeal_file_keys, c.appeal_retest, c.appealed_at,
	c.retest_result, c.retest_note, c.retest_file_keys, c.retest_performed_at, c.retest_by, c.retest_at,
	c.result, c.basis, c.concluded_from, c.concluded_to, c.concluded_by, c.concluded_at, c.pre_conclude_status,
	c.reviewed_by, c.reviewed_at, c.closed_at, c.outcome, c.cancel_reason, c.cancelled_by, c.cancelled_at,
	l.short_code, a.name, l.model_code, l.status`

const caseFrom = ` FROM seller_cases c JOIN listings l ON l.id = c.listing_id JOIN assets a ON a.id = l.asset_id`

func scanCase(row pgx.Row) (*caseRow, error) {
	var c caseRow
	var ev []byte
	err := row.Scan(&c.ID, &c.ListingID, &c.SellerID, &c.Kind, &c.Status, &c.PeriodFrom, &c.PeriodTo, &c.Summary, &ev, &c.PauseRef,
		&c.OpenedBy, &c.OpenedAt, &c.DisclosedAt, &c.AppealDeadline, &c.AppealText, &c.AppealKeys, &c.AppealRetest, &c.AppealedAt,
		&c.RetestResult, &c.RetestNote, &c.RetestKeys, &c.RetestPerformed, &c.RetestBy, &c.RetestAt,
		&c.Result, &c.Basis, &c.ConcludedFrom, &c.ConcludedTo, &c.ConcludedBy, &c.ConcludedAt, &c.PreConclude,
		&c.ReviewedBy, &c.ReviewedAt, &c.ClosedAt, &c.Outcome, &c.CancelReason, &c.CancelledBy, &c.CancelledAt,
		&c.ListingShort, &c.ListingName, &c.Model, &c.ListingStatus)
	if err != nil {
		return nil, err
	}
	if len(ev) > 0 {
		if err := json.Unmarshal(ev, &c.Evidence); err != nil {
			return nil, err
		}
	}
	return &c, nil
}

// loadCase 读一条；lock 为真时对 seller_cases 行加锁（事务内）。
func loadCase(ctx context.Context, q db.Querier, id int64, lock bool) (*caseRow, error) {
	sql := `SELECT ` + caseCols + caseFrom + ` WHERE c.id = $1`
	if lock {
		sql += ` FOR UPDATE OF c`
	}
	c, err := scanCase(q.QueryRow(ctx, sql, id))
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("认定程序不存在")
	}
	return c, err
}

func (c *caseRow) ext() string { return ids.Format(ids.SellerCase, c.ID) }

// appealOpen：已披露或已申诉、还没出结论、申诉截止前。
func (c *caseRow) appealOpen(now time.Time) bool {
	return (c.Status == enum.CaseDisclosed || c.Status == enum.CaseAppealed) && c.AppealDeadline != nil && now.Before(*c.AppealDeadline)
}

// concludeBlocker 返回现在不能出结论的原因（能出结论时为空）。
func (c *caseRow) concludeBlocker(now time.Time) string {
	switch {
	case c.Status != enum.CaseDisclosed && c.Status != enum.CaseAppealed:
		return "只有已披露、卖家已申诉的认定程序可以出结论"
	case c.AppealDeadline != nil && now.Before(*c.AppealDeadline):
		// 卖家申诉后截止前仍可补充或修改申诉，出结论一律等申诉期满（保证卖家完整的 5 个工作日；审查修正）
		return "申诉截止后才能出结论（卖家在截止前可以申诉，也可以补充或修改申诉）"
	case c.AppealRetest && c.RetestResult == nil:
		return "卖家要求复测，先登记复测结果"
	}
	return ""
}

// ---- 涉事明细 ----

// caseEntrySQL 是该挂牌、该卖家在 [$3, $4]（请求时间）内的成交明细（e 为明细，ur 为用量）。
const caseEntrySQL = ` FROM settlement_entries e JOIN usage_records ur ON ur.id = e.usage_record_id
	WHERE e.seller_id = $1 AND e.type = 1 AND ur.listing_id = $2 AND ur.request_time >= $3 AND ur.request_time <= $4`

// syncHolds 给涉事明细补打 investigation 暂挂：成交明细、未全额冲正、没进已锁定 / 已结清的对账单（进了的金额已锁定，
// 不追回、不暂挂，成立时冲正记欠款）。只记本程序实际打上的。返回新打上的条数。
func (s *Service) syncHolds(ctx context.Context, tx pgx.Tx, c *caseRow) (int64, error) {
	rows, err := tx.Query(ctx, `SELECT e.id`+caseEntrySQL+` AND e.status <> $5
		AND (e.statement_id IS NULL OR EXISTS (SELECT 1 FROM statements st WHERE st.id = e.statement_id AND st.status IN ($6, $7, $8)))
		AND NOT EXISTS (SELECT 1 FROM seller_case_holds h WHERE h.case_id = $9 AND h.entry_id = e.id)
		ORDER BY e.id`, c.SellerID, c.ListingID, c.PeriodFrom, c.PeriodTo, enum.EntryReversed,
		enum.StatementPendingConfirm, enum.StatementConfirmed, enum.StatementDisputed, c.ID)
	if err != nil {
		return 0, err
	}
	var eids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		eids = append(eids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var n int64
	for _, id := range eids {
		added, err := s.AddHold(ctx, tx, id, enum.HoldInvestigation)
		if err != nil {
			return n, err
		}
		if !added { // 原本就有这个标记（财务暂挂等）：不记，结案时也不替别人解除
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO seller_case_holds (case_id, entry_id, created_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
			c.ID, id, s.now()); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// releaseHolds 解除本程序打的暂挂（结案、撤销）。返回解除的条数。
func (s *Service) releaseHolds(ctx context.Context, tx pgx.Tx, caseID int64) (int64, error) {
	rows, err := tx.Query(ctx, `SELECT entry_id FROM seller_case_holds WHERE case_id = $1 AND released_at IS NULL ORDER BY entry_id`, caseID)
	if err != nil {
		return 0, err
	}
	var eids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		eids = append(eids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range eids {
		if _, err := s.ReleaseHold(ctx, tx, id, enum.HoldInvestigation); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE seller_case_holds SET released_at = $2 WHERE case_id = $1 AND released_at IS NULL`, caseID, s.now()); err != nil {
		return 0, err
	}
	return int64(len(eids)), nil
}

func entryStats(ctx context.Context, q db.Querier, c *caseRow, from, to time.Time) (CaseEntryStats, error) {
	var st CaseEntryStats
	err := q.QueryRow(ctx, `SELECT count(*), COALESCE(sum(e.gross_amount), 0)::bigint,
		count(*) FILTER (WHERE h.entry_id IS NOT NULL), COALESCE(sum(e.gross_amount) FILTER (WHERE h.entry_id IS NOT NULL), 0)::bigint
		FROM settlement_entries e JOIN usage_records ur ON ur.id = e.usage_record_id
		LEFT JOIN seller_case_holds h ON h.case_id = $5 AND h.entry_id = e.id AND h.released_at IS NULL
		WHERE e.seller_id = $1 AND e.type = 1 AND ur.listing_id = $2 AND ur.request_time >= $3 AND ur.request_time <= $4`,
		c.SellerID, c.ListingID, from, to, c.ID).Scan(&st.Count, &st.Gross, &st.HeldCount, &st.HeldGross)
	return st, err
}

// ---- 校验 ----

func trimLimit(s string, min, max int, what string) (string, error) {
	s = strings.TrimSpace(s)
	n := utf8.RuneCountInString(s)
	if n < min || n > max {
		if min > 0 {
			return "", httpx.BadRequest(fmt.Sprintf("%s %d～%d 字", what, min, max))
		}
		return "", httpx.BadRequest(fmt.Sprintf("%s 不超过 %d 字", what, max))
	}
	return s, nil
}

// staffFiles 校验对象键都是后台上传的 case_evidence 文件。
func staffFiles(ctx context.Context, q db.Querier, keys []string, max int) ([]string, error) {
	keys = normalizeKeys(keys...)
	if len(keys) > max {
		return nil, httpx.BadRequest(fmt.Sprintf("附件最多 %d 个", max))
	}
	fs, err := file.ByKeys(ctx, q, keys)
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		f, ok := fs[k]
		if !ok || f.OwnerType != enum.FileOwnerStaff || f.Purpose != enum.FileCaseEvidence {
			return nil, httpx.BadRequest("附件不存在（先用 purpose=case_evidence 上传）")
		}
	}
	return keys, nil
}

// EvidenceInput 是证据包（PUT /api/admin/cases/{id}/evidence，立案时也可一并带上）。
type EvidenceInput struct {
	Samples         []CaseSample `json:"samples"`
	BaselineVersion string       `json:"baseline_version"`
	Note            string       `json:"note"`
	FileKeys        []string     `json:"file_keys"`
}

func cleanEvidence(ctx context.Context, q db.Querier, in EvidenceInput) (caseEvidence, error) {
	var ev caseEvidence
	if len(in.Samples) > caseMaxSamples {
		return ev, httpx.BadRequest(fmt.Sprintf("样本最多 %d 条", caseMaxSamples))
	}
	ev.Samples = []CaseSample{}
	for i, x := range in.Samples {
		var err error
		where := fmt.Sprintf("第 %d 条样本的", i+1)
		if x.RequestSummary, err = trimLimit(x.RequestSummary, 1, caseMaxFieldRune, where+"请求摘要"); err != nil {
			return ev, err
		}
		if x.ResponseSummary, err = trimLimit(x.ResponseSummary, 1, caseMaxFieldRune, where+"响应摘要"); err != nil {
			return ev, err
		}
		if x.Baseline, err = trimLimit(x.Baseline, 1, caseMaxFieldRune, where+"参照结果"); err != nil {
			return ev, err
		}
		if x.Diff, err = trimLimit(x.Diff, 1, caseMaxFieldRune, where+"差异说明"); err != nil {
			return ev, err
		}
		x.RequestID = strings.TrimSpace(x.RequestID)
		if len(x.RequestID) > 64 {
			return ev, httpx.BadRequest(where + "请求 ID 过长")
		}
		ev.Samples = append(ev.Samples, x)
	}
	var err error
	if ev.BaselineVersion, err = trimLimit(in.BaselineVersion, 0, 200, "参照标准版本"); err != nil {
		return ev, err
	}
	if ev.Note, err = trimLimit(in.Note, 0, 5000, "运营说明"); err != nil {
		return ev, err
	}
	if ev.FileKeys, err = staffFiles(ctx, q, in.FileKeys, caseMaxFiles); err != nil {
		return ev, err
	}
	return ev, nil
}

func requireOps(staff Staff) error {
	if staff.Role != enum.RoleOperator && staff.Role != enum.RoleSuper {
		return httpx.E(httpx.CodeForbidden, "认定程序由运营处理")
	}
	return nil
}

func (s *Service) caseAudit(ctx context.Context, q db.Querier, staff Staff, action string, c *caseRow, after map[string]any) error {
	return audit.Write(ctx, q, audit.Entry{ActorType: enum.ActorStaff, ActorID: staff.ID, Action: "case." + action, ObjectType: "seller_case",
		ObjectID: c.ext(), After: after})
}

// ---- 运营：立案、取证、披露、撤销、复测、结论 ----

// OpenCaseInput 是立案请求。
type OpenCaseInput struct {
	ListingID  int64
	Kind       int16
	PeriodFrom time.Time
	PeriodTo   time.Time
	Summary    string
	Evidence   *EvidenceInput
}

// OpenCase 立案（草稿）：同一挂牌已有未结案件时拒绝；随即给涉事明细打 investigation 暂挂。
func (s *Service) OpenCase(ctx context.Context, staff Staff, in OpenCaseInput) (*CaseDTO, error) {
	if err := requireOps(staff); err != nil {
		return nil, err
	}
	if !enum.CaseKind(in.Kind).Valid() {
		return nil, httpx.BadRequest("kind 取值不对")
	}
	now := s.now()
	if !in.PeriodFrom.Before(in.PeriodTo) {
		return nil, httpx.BadRequest("period_from 必须早于 period_to")
	}
	if in.PeriodTo.After(now) {
		return nil, httpx.BadRequest("涉事时段不能晚于现在")
	}
	if in.PeriodTo.Sub(in.PeriodFrom) > MaxCasePeriod {
		return nil, httpx.BadRequest("涉事时段最长 183 天：冲正只限证据覆盖的时段，更长的请分别取证")
	}
	summary, err := trimLimit(in.Summary, 5, 2000, "立案摘要")
	if err != nil {
		return nil, err
	}
	var id int64
	err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		var seller int64
		var self bool
		var status int16
		var pausedAt *time.Time
		var pauseReason, pauseNote *string
		err := tx.QueryRow(ctx, `SELECT l.seller_id, COALESCE(sp.is_self_operated, false), l.status, l.paused_at, l.pause_reason, l.pause_note
			FROM listings l LEFT JOIN seller_profiles sp ON sp.user_id = l.seller_id WHERE l.id = $1`, in.ListingID).
			Scan(&seller, &self, &status, &pausedAt, &pauseReason, &pauseNote)
		if db.IsNoRows(err) {
			return httpx.NotFound("挂牌不存在")
		}
		if err != nil {
			return err
		}
		if self {
			return httpx.Conflict("自营（平台采购）挂牌的质量问题按采购合同走质量扣款，不走认定程序")
		}
		ev := caseEvidence{Samples: []CaseSample{}, FileKeys: []string{}}
		if in.Evidence != nil {
			if ev, err = cleanEvidence(ctx, tx, *in.Evidence); err != nil {
				return err
			}
		}
		evb, _ := json.Marshal(ev)
		// 立案时带出该挂牌当前的暂停摘要（需复核暂停的原因、时间、说明、卖家补充说明），只供运营参考
		var pauseRef []byte
		if status == enum.ListingPaused && pausedAt != nil {
			ref := map[string]any{"pause_reason": pauseReason, "paused_at": pausedAt, "pause_note": pauseNote}
			var note string
			if err := tx.QueryRow(ctx, `SELECT note FROM listing_pause_notes WHERE listing_id = $1 AND paused_at = $2`, in.ListingID, *pausedAt).Scan(&note); err == nil {
				ref["seller_note"] = note
			} else if !db.IsNoRows(err) {
				return err
			}
			pauseRef, _ = json.Marshal(ref)
		}
		id = ids.New()
		_, err = tx.Exec(ctx, `INSERT INTO seller_cases (id, listing_id, seller_id, kind, status, period_from, period_to, summary, evidence, pause_ref,
			opened_by, opened_at, created_at, updated_at) VALUES ($1, $2, $3, $4, 1, $5, $6, $7, $8, $9, $10, $11, $11, $11)`,
			id, in.ListingID, seller, in.Kind, in.PeriodFrom, in.PeriodTo, summary, evb, pauseRef, staff.ID, now)
		if db.IsUniqueViolation(err, "seller_cases_open_uq") {
			return httpx.Conflict("该挂牌已有未结案的认定程序")
		}
		if err != nil {
			return err
		}
		c, err := loadCase(ctx, tx, id, true)
		if err != nil {
			return err
		}
		n, err := s.syncHolds(ctx, tx, c)
		if err != nil {
			return err
		}
		return s.caseAudit(ctx, tx, staff, "open", c, map[string]any{"listing_id": ids.Format(ids.Listing, in.ListingID),
			"kind": enum.CaseKind(in.Kind).Code(), "period_from": in.PeriodFrom, "period_to": in.PeriodTo, "held_entries": n, "samples": len(ev.Samples)})
	})
	if err != nil {
		return nil, err
	}
	return s.AdminCase(ctx, staff, id)
}

// UpdateEvidence 草稿期改证据包（整包替换）；summary 非空时一并改立案摘要。
func (s *Service) UpdateEvidence(ctx context.Context, staff Staff, id int64, in EvidenceInput, summary *string) (*CaseDTO, error) {
	if err := requireOps(staff); err != nil {
		return nil, err
	}
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		c, err := loadCase(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if c.Status != enum.CaseDraft {
			return httpx.Conflict("证据包披露后不能再改（要补充就写在结论里，或撤销重立）")
		}
		ev, err := cleanEvidence(ctx, tx, in)
		if err != nil {
			return err
		}
		sum := c.Summary
		if summary != nil {
			if sum, err = trimLimit(*summary, 5, 2000, "立案摘要"); err != nil {
				return err
			}
		}
		evb, _ := json.Marshal(ev)
		if _, err := tx.Exec(ctx, `UPDATE seller_cases SET evidence = $2, summary = $3, updated_at = $4 WHERE id = $1`, id, evb, sum, s.now()); err != nil {
			return err
		}
		return s.caseAudit(ctx, tx, staff, "evidence", c, map[string]any{"samples": len(ev.Samples), "files": len(ev.FileKeys)})
	})
	if err != nil {
		return nil, err
	}
	return s.AdminCase(ctx, staff, id)
}

// DiscloseCase 披露证据包（至少一条样本）：卖家可见，申诉截止 = 披露后 5 个工作日；补挂立案后才入账的涉事明细；站内信通知卖家。
func (s *Service) DiscloseCase(ctx context.Context, staff Staff, id int64) (*CaseDTO, error) {
	if err := requireOps(staff); err != nil {
		return nil, err
	}
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		c, err := loadCase(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if c.Status != enum.CaseDraft {
			return httpx.Conflict("只有草稿可以披露")
		}
		if len(c.Evidence.Samples) == 0 {
			return httpx.Conflict("证据包至少要有一条样本才能披露")
		}
		now := s.now()
		deadline := market.AddWorkdays(now, CaseAppealWorkdays)
		if _, err := tx.Exec(ctx, `UPDATE seller_cases SET status = $2, disclosed_by = $3, disclosed_at = $4, appeal_deadline = $5, updated_at = $4 WHERE id = $1`,
			id, enum.CaseDisclosed, staff.ID, now, deadline); err != nil {
			return err
		}
		n, err := s.syncHolds(ctx, tx, c)
		if err != nil {
			return err
		}
		if _, err := notify.Send(ctx, tx, notify.Message{UserID: c.SellerID, Kind: notify.KindCaseDisclosed, Title: "挂牌有一条认定程序待你查看",
			Body: fmt.Sprintf("挂牌 %s（%s）有一条认定程序（%s），证据包已披露。请在 %s 前查看证据并申诉，可要求复测一次。程序进行期间，该挂牌涉事时段的收入暂停结算。",
				c.ListingShort, c.Model, caseKindLabel[c.Kind], deadline.In(clock.Shanghai).Format("1月2日 15:04")),
			Target: "/sell/cases?id=" + c.ext()}); err != nil {
			return err
		}
		return s.caseAudit(ctx, tx, staff, "disclose", c, map[string]any{"appeal_deadline": deadline, "samples": len(c.Evidence.Samples), "held_entries_added": n})
	})
	if err != nil {
		return nil, err
	}
	return s.AdminCase(ctx, staff, id)
}

// CancelCase 草稿期撤销（必填原因），解除本程序打的暂挂。
func (s *Service) CancelCase(ctx context.Context, staff Staff, id int64, reason string) (*CaseDTO, error) {
	if err := requireOps(staff); err != nil {
		return nil, err
	}
	reason, err := trimLimit(reason, 2, 1000, "撤销原因")
	if err != nil {
		return nil, err
	}
	err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		c, err := loadCase(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if c.Status != enum.CaseDraft {
			return httpx.Conflict("只有草稿可以撤销；已披露的按结论结案")
		}
		n, err := s.releaseHolds(ctx, tx, id)
		if err != nil {
			return err
		}
		now := s.now()
		if _, err := tx.Exec(ctx, `UPDATE seller_cases SET status = $2, cancel_reason = $3, cancelled_by = $4, cancelled_at = $5, updated_at = $5 WHERE id = $1`,
			id, enum.CaseCancelled, reason, staff.ID, now); err != nil {
			return err
		}
		return s.caseAudit(ctx, tx, staff, "cancel", c, map[string]any{"reason": reason, "released_holds": n})
	})
	if err != nil {
		return nil, err
	}
	return s.AdminCase(ctx, staff, id)
}

// RetestInput 是复测登记。
type RetestInput struct {
	Result      string
	Note        string
	FileKeys    []string
	PerformedAt *time.Time
}

// RegisterRetest 登记复测结果（卖家申诉时要求了复测；出结论前可重新登记覆盖）。方式按卖家协议约定，系统只记录过程与结果。
func (s *Service) RegisterRetest(ctx context.Context, staff Staff, id int64, in RetestInput) (*CaseDTO, error) {
	if err := requireOps(staff); err != nil {
		return nil, err
	}
	if _, ok := retestResults[in.Result]; !ok {
		return nil, httpx.BadRequest("result 取 confirmed（复测证实）、not_confirmed（复测未证实）或 inconclusive（无法判断）")
	}
	note, err := trimLimit(in.Note, 5, 5000, "复测说明")
	if err != nil {
		return nil, err
	}
	if in.PerformedAt != nil && in.PerformedAt.After(s.now()) {
		return nil, httpx.BadRequest("复测时间不能晚于现在")
	}
	err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		c, err := loadCase(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if c.Status != enum.CaseAppealed || !c.AppealRetest {
			return httpx.Conflict("卖家申诉时要求了复测、还没出结论的才能登记复测结果")
		}
		keys, err := staffFiles(ctx, tx, in.FileKeys, caseMaxFiles)
		if err != nil {
			return err
		}
		now := s.now()
		if _, err := tx.Exec(ctx, `UPDATE seller_cases SET retest_result = $2, retest_note = $3, retest_file_keys = $4, retest_performed_at = $5,
			retest_by = $6, retest_at = $7, updated_at = $7 WHERE id = $1`, id, in.Result, note, keys, in.PerformedAt, staff.ID, now); err != nil {
			return err
		}
		return s.caseAudit(ctx, tx, staff, "retest", c, map[string]any{"result": in.Result, "files": len(keys), "performed_at": in.PerformedAt})
	})
	if err != nil {
		return nil, err
	}
	return s.AdminCase(ctx, staff, id)
}

// ConcludeInput 是运营结论。
type ConcludeInput struct {
	Result     int16
	Basis      string
	PeriodFrom *time.Time // 只在成立时有意义：可把时段收窄，不能放大
	PeriodTo   *time.Time
}

// ConcludeCase 运营出结论（依据必填）：申诉期内卖家没申诉的不能出；卖家要求复测的要先登记复测结果。
// 超管出结论、或单管理员模式下，出结论即结案（同一事务里执行原复核通过的结案：冲正或解除暂挂，记 approval.one_step），
// 不再进「待复核」；多名员工时运营出的结论仍等超管复核。
func (s *Service) ConcludeCase(ctx context.Context, staff Staff, id int64, in ConcludeInput) (*CaseDTO, error) {
	if err := requireOps(staff); err != nil {
		return nil, err
	}
	if !enum.CaseResult(in.Result).Valid() {
		return nil, httpx.BadRequest("result 取 upheld（成立）或 dismissed（不成立）")
	}
	basis, err := trimLimit(in.Basis, 10, 5000, "结论依据")
	if err != nil {
		return nil, err
	}
	var buyers map[int64]bool
	err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		buyers = map[int64]bool{}
		c, err := loadCase(ctx, tx, id, true)
		if err != nil {
			return err
		}
		now := s.now()
		if b := c.concludeBlocker(now); b != "" {
			return httpx.Conflict(b)
		}
		var from, to *time.Time
		if in.Result == enum.CaseUpheld {
			f, t := c.PeriodFrom, c.PeriodTo
			if in.PeriodFrom != nil {
				f = *in.PeriodFrom
			}
			if in.PeriodTo != nil {
				t = *in.PeriodTo
			}
			if f.Before(c.PeriodFrom) || t.After(c.PeriodTo) {
				return httpx.BadRequest("冲正时段只能在涉事时段内收窄，不能放大")
			}
			if !f.Before(t) {
				return httpx.BadRequest("period_from 必须早于 period_to")
			}
			from, to = &f, &t
		}
		if _, err := tx.Exec(ctx, `UPDATE seller_cases SET status = $2, result = $3, basis = $4, concluded_from = $5, concluded_to = $6,
			concluded_by = $7, concluded_at = $8, pre_conclude_status = $9, reviewed_by = NULL, reviewed_at = NULL, updated_at = $8 WHERE id = $1`,
			id, enum.CaseConcluded, in.Result, basis, from, to, staff.ID, now, c.Status); err != nil {
			return err
		}
		if err := s.caseAudit(ctx, tx, staff, "conclude", c, map[string]any{"result": enum.CaseResult(in.Result).Code(), "basis": basis,
			"period_from": from, "period_to": to, "retest": c.RetestResult}); err != nil {
			return err
		}
		if staff.Role != enum.RoleSuper && !approval.OneStep(ctx, tx) {
			return nil
		}
		// 一步生效：按刚写入的结论结案
		c, err = loadCase(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if err := s.closeCase(ctx, tx, staff, c, "", buyers, now); err != nil {
			return err
		}
		return approval.RecordOneStep(ctx, tx, "seller_case.review", "seller_case", c.ext())
	})
	if err != nil {
		return nil, err
	}
	if len(buyers) > 0 {
		list := make([]int64, 0, len(buyers))
		for b := range buyers {
			list = append(list, b)
		}
		wallet.NotifyChanged(ctx, s.Redis, list...) // 冲正退回买家：提交后让钱包缓存失效
	}
	return s.AdminCase(ctx, staff, id)
}

// CaseReviewResult 是复核的结果：详情 + 需要在提交后让钱包缓存失效的买家。
type CaseReviewResult struct {
	Case   *CaseDTO
	Buyers []int64
}

// ReviewCase 超管复核（不能是出结论的人）。退回：回到出结论前的状态，运营改结论；通过：结案——不成立解除暂挂；
// 成立对结论时段内该挂牌的成交明细全额冲正（investigation，买家按原来源退回）再解除暂挂。冲正与结案在同一事务。
func (s *Service) ReviewCase(ctx context.Context, staff Staff, id int64, d Decision) (*CaseReviewResult, error) {
	if staff.Role != enum.RoleSuper {
		return nil, httpx.E(httpx.CodeForbidden, "认定程序的结论由超管复核")
	}
	if d.Decision != "approve" && d.Decision != "return" {
		return nil, httpx.BadRequest("decision 取 approve（通过）或 return（退回）")
	}
	note := strings.TrimSpace(d.Note)
	if d.Decision == "return" && utf8.RuneCountInString(note) < 2 {
		return nil, httpx.BadRequest("退回必须写明原因")
	}
	if utf8.RuneCountInString(note) > 2000 {
		return nil, httpx.BadRequest("复核意见不超过 2000 字")
	}
	buyers := map[int64]bool{}
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		c, err := loadCase(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if c.Status != enum.CaseConcluded {
			return httpx.Conflict("只有已出结论、待复核的认定程序可以复核")
		}
		if c.ConcludedBy != nil && *c.ConcludedBy == staff.ID {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "复核人不能是出结论的人"), "seller_case.review", "seller_case", c.ext()); err != nil {
				return err
			}
		}
		now := s.now()
		snap := map[string]any{"result": enum.CaseResult(*c.Result).Code(), "basis": c.Basis, "period_from": c.ConcludedFrom, "period_to": c.ConcludedTo}
		if c.ConcludedBy != nil {
			snap["concluded_by"] = ids.Format(ids.Staff, *c.ConcludedBy)
		}
		snapb, _ := json.Marshal(snap)
		dec := int16(1)
		if d.Decision == "return" {
			dec = 2
		}
		if _, err := tx.Exec(ctx, `INSERT INTO seller_case_reviews (id, case_id, decision, note, reviewer_id, conclusion, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			ids.New(), id, dec, nilIfEmpty(note), staff.ID, snapb, now); err != nil {
			return err
		}
		if d.Decision == "return" {
			back := enum.CaseAppealed
			if c.PreConclude != nil {
				back = *c.PreConclude
			}
			if _, err := tx.Exec(ctx, `UPDATE seller_cases SET status = $2, reviewed_by = $3, reviewed_at = $4, updated_at = $4 WHERE id = $1`,
				id, back, staff.ID, now); err != nil {
				return err
			}
			return s.caseAudit(ctx, tx, staff, "review", c, map[string]any{"decision": "return", "note": note, "back_to": enum.CaseStatus(back).Code()})
		}
		return s.closeCase(ctx, tx, staff, c, note, buyers, now)
	})
	if err != nil {
		return nil, err
	}
	dto, err := s.AdminCase(ctx, staff, id)
	if err != nil {
		return nil, err
	}
	res := &CaseReviewResult{Case: dto}
	for b := range buyers {
		res.Buyers = append(res.Buyers, b)
	}
	return res, nil
}

// closeCase 让已出结论的认定程序结案（与调用方同一事务）：不成立解除暂挂；成立对结论时段内该挂牌的成交明细全额冲正
// （investigation，买家按原来源退回）再解除暂挂；通知卖家、写审计（review / approve）。超管复核通过与 单管理员模式下一步生效共用。
func (s *Service) closeCase(ctx context.Context, tx pgx.Tx, staff Staff, c *caseRow, note string, buyers map[int64]bool, now time.Time) error {
	id := c.ID
	out := CaseOutcome{}
	if *c.Result == enum.CaseUpheld {
		if err := s.reverseCase(ctx, tx, c, &out, buyers); err != nil {
			return err
		}
	}
	n, err := s.releaseHolds(ctx, tx, id)
	if err != nil {
		return err
	}
	out.ReleasedHolds = n
	outb, _ := json.Marshal(out)
	if _, err := tx.Exec(ctx, `UPDATE seller_cases SET status = $2, reviewed_by = $3, reviewed_at = $4, closed_at = $4, outcome = $5, updated_at = $4 WHERE id = $1`,
		id, enum.CaseClosed, staff.ID, now, outb); err != nil {
		return err
	}
	title, body := "认定程序结论：不成立", fmt.Sprintf("挂牌 %s（%s）的认定程序（%s）经认定不成立，已结案，涉事时段暂停结算的收入已恢复。", c.ListingShort, c.Model, caseKindLabel[c.Kind])
	if *c.Result == enum.CaseUpheld {
		title = "认定程序结论：成立"
		body = fmt.Sprintf("挂牌 %s（%s）的认定程序（%s）经认定成立，已结案。证据覆盖时段内的 %d 笔成交已全额冲正、退回买家；"+
			"已结算或已转入余额的部分记为欠款，从后续应结抵扣。结论与依据见认定程序详情。", c.ListingShort, c.Model, caseKindLabel[c.Kind], out.ReversedEntries)
	}
	if _, err := notify.Send(ctx, tx, notify.Message{UserID: c.SellerID, Kind: notify.KindCaseConcluded, Title: title, Body: body,
		Target: "/sell/cases?id=" + c.ext()}); err != nil {
		return err
	}
	return s.caseAudit(ctx, tx, staff, "review", c, map[string]any{"decision": "approve", "note": note, "result": enum.CaseResult(*c.Result).Code(),
		"outcome": out})
}

// reverseCase 对结论时段内该挂牌的成交明细生成全额冲正（已全额冲正的跳过，部分冲正过的冲剩余部分），统计结果。
func (s *Service) reverseCase(ctx context.Context, tx pgx.Tx, c *caseRow, out *CaseOutcome, buyers map[int64]bool) error {
	if c.ConcludedFrom == nil || c.ConcludedTo == nil {
		return errors.New("settlement: 成立的结论缺冲正时段")
	}
	var debtBefore int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT debt FROM seller_balances WHERE seller_id = $1), 0)`, c.SellerID).Scan(&debtBefore); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT e.id`+caseEntrySQL+` AND e.status <> $5 ORDER BY e.id`,
		c.SellerID, c.ListingID, *c.ConcludedFrom, *c.ConcludedTo, enum.EntryReversed)
	if err != nil {
		return err
	}
	var eids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		eids = append(eids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, eid := range eids {
		rev, err := s.CreateReversal(ctx, tx, ReversalInput{EntryID: eid, Reason: enum.ReverseInvestigation, RefundBuyer: true,
			Remark: "认定程序成立（" + c.ext() + "），按原支付来源退回"})
		if errors.Is(err, ErrAlreadyReversed) {
			continue
		}
		if err != nil {
			return err
		}
		out.ReversedEntries++
		out.ReversedGross += rev.Gross
		out.ReversedIncome += rev.Income
		out.Refunded += rev.Refunded
		if rev.BuyerID != 0 && rev.Refunded > 0 {
			buyers[rev.BuyerID] = true
		}
	}
	var debtAfter int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT debt FROM seller_balances WHERE seller_id = $1), 0)`, c.SellerID).Scan(&debtAfter); err != nil {
		return err
	}
	out.DebtAdded = max(0, debtAfter-debtBefore)
	return nil
}

// ---- 卖家：申诉 ----

// AppealInput 是卖家申诉。
type AppealInput struct {
	Text          string
	FileKeys      []string // /api/console/files（purpose=evidence）返回的对象键
	RequestRetest bool
}

// AppealCase 卖家申诉（申诉截止前可覆盖；出结论后锁定，复核退回后截止前仍可改）。
func (s *Service) AppealCase(ctx context.Context, uid, id int64, in AppealInput) (*CaseDTO, error) {
	text, err := trimLimit(in.Text, 5, 5000, "申诉内容")
	if err != nil {
		return nil, err
	}
	keys := normalizeKeys(in.FileKeys...)
	if len(keys) > caseMaxAppealKey {
		return nil, httpx.BadRequest(fmt.Sprintf("附件最多 %d 个", caseMaxAppealKey))
	}
	err = db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		c, err := loadCase(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if c.SellerID != uid || c.Status == enum.CaseDraft || c.Status == enum.CaseCancelled {
			return httpx.NotFound("认定程序不存在")
		}
		now := s.now()
		if !c.appealOpen(now) {
			if c.Status == enum.CaseConcluded || c.Status == enum.CaseClosed {
				return httpx.Conflict("运营已出结论，申诉不能再改")
			}
			return httpx.Conflict("申诉已截止")
		}
		if len(keys) > 0 {
			if _, err := file.RequireOwned(ctx, tx, uid, enum.FileEvidence, keys); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE seller_cases SET status = $2, appeal_text = $3, appeal_file_keys = $4, appeal_retest = $5, appealed_at = $6, updated_at = $6
			WHERE id = $1`, id, enum.CaseAppealed, text, keys, in.RequestRetest, now); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorUser, ActorID: uid, Action: "case.appeal", ObjectType: "seller_case", ObjectID: c.ext(),
			After: map[string]any{"files": len(keys), "request_retest": in.RequestRetest, "resubmit": c.Status == enum.CaseAppealed}})
	})
	if err != nil {
		return nil, err
	}
	return s.SellerCase(ctx, uid, id)
}

// ---- 读 ----

func (s *Service) caseFiles(ctx context.Context, keys []string, url func(f file.File) string) ([]CaseFile, error) {
	out := []CaseFile{}
	if len(keys) == 0 {
		return out, nil
	}
	fs, err := file.ByKeys(ctx, s.DB, keys)
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		f, ok := fs[k]
		if !ok {
			continue
		}
		out = append(out, CaseFile{Key: f.Key, ID: f.ExternalID(), Name: f.Name, Size: f.Size, ContentType: f.Mime, PreviewURL: url(f)})
	}
	return out, nil
}

// SellerCaseFileURL 是卖家查看证据包、复测附件的地址（经本接口鉴权：本人、已披露、文件在该程序的证据或复测附件里）。
func SellerCaseFileURL(caseID string, f file.File) string {
	return "/api/console/sell/cases/" + caseID + "/files/" + f.ExternalID()
}

func (s *Service) buildCase(ctx context.Context, c *caseRow, admin bool, staff Staff) (*CaseDTO, error) {
	now := s.now()
	o := &CaseDTO{ID: c.ext(), Status: enum.CaseStatus(c.Status), Kind: enum.CaseKind(c.Kind), KindLabel: caseKindLabel[c.Kind],
		Listing:  CaseListing{ID: ids.Format(ids.Listing, c.ListingID), ShortCode: c.ListingShort, Name: c.ListingName, ModelCode: c.Model, Status: enum.ListingStatus(c.ListingStatus)},
		SellerID: ids.Format(ids.User, c.SellerID), PeriodFrom: c.PeriodFrom, PeriodTo: c.PeriodTo, Summary: c.Summary, OpenedAt: c.OpenedAt,
		DisclosedAt: c.DisclosedAt, AppealDeadline: c.AppealDeadline, AppealOpen: c.appealOpen(now), ClosedAt: c.ClosedAt}
	staffURL := func(f file.File) string { return file.AdminURL(f.ID) }
	evURL := staffURL
	if !admin {
		evURL = func(f file.File) string { return SellerCaseFileURL(o.ID, f) }
	}
	evFiles, err := s.caseFiles(ctx, c.Evidence.FileKeys, evURL)
	if err != nil {
		return nil, err
	}
	samples := c.Evidence.Samples
	if samples == nil {
		samples = []CaseSample{}
	}
	o.Evidence = &CaseEvidenceDTO{Samples: samples, BaselineVersion: c.Evidence.BaselineVersion, Note: c.Evidence.Note, Files: evFiles}
	if c.AppealedAt != nil {
		appealURL := staffURL
		if !admin {
			appealURL = func(f file.File) string { return file.ConsoleURL(f.ID) }
		}
		fs, err := s.caseFiles(ctx, c.AppealKeys, appealURL)
		if err != nil {
			return nil, err
		}
		o.Appeal = &CaseAppeal{Text: deref(c.AppealText), Files: fs, RequestRetest: c.AppealRetest, AppealedAt: *c.AppealedAt}
	}
	if c.RetestResult != nil && c.RetestAt != nil {
		fs, err := s.caseFiles(ctx, c.RetestKeys, evURL)
		if err != nil {
			return nil, err
		}
		o.Retest = &CaseRetest{Result: *c.RetestResult, Note: deref(c.RetestNote), Files: fs, PerformedAt: c.RetestPerformed, RegisteredAt: *c.RetestAt}
		if admin && c.RetestBy != nil {
			v := ids.Format(ids.Staff, *c.RetestBy)
			o.Retest.RegisteredBy = &v
			if o.Retest.RegisteredByName, err = staffNameOf(ctx, s.DB, *c.RetestBy); err != nil {
				return nil, err
			}
		}
	}
	o.RetestPending = c.AppealRetest && c.RetestResult == nil && c.Status != enum.CaseClosed
	showConclusion := admin || c.Status == enum.CaseClosed
	if showConclusion && c.Result != nil && c.ConcludedAt != nil {
		o.Conclusion = &CaseConclusion{Result: enum.CaseResult(*c.Result), Basis: deref(c.Basis), PeriodFrom: c.ConcludedFrom, PeriodTo: c.ConcludedTo,
			ConcludedAt: *c.ConcludedAt}
		if admin && c.ConcludedBy != nil {
			v := ids.Format(ids.Staff, *c.ConcludedBy)
			o.Conclusion.ConcludedBy = &v
			if o.Conclusion.ConcludedByName, err = staffNameOf(ctx, s.DB, *c.ConcludedBy); err != nil {
				return nil, err
			}
		}
	}
	if c.Status == enum.CaseClosed && len(c.Outcome) > 0 {
		var oc CaseOutcome
		if err := json.Unmarshal(c.Outcome, &oc); err != nil {
			return nil, err
		}
		o.Outcome = &oc
	}
	if o.Entries, err = entryStats(ctx, s.DB, c, c.PeriodFrom, c.PeriodTo); err != nil {
		return nil, err
	}
	if !admin {
		return o, nil
	}
	o.OpenedBy = ids.Format(ids.Staff, c.OpenedBy)
	o.ReviewedAt = c.ReviewedAt
	if err := s.DB.QueryRow(ctx, `SELECT `+market.AdminSellerNameSQL("$1::bigint"), c.SellerID).Scan(&o.SellerName); err != nil {
		return nil, err
	}
	if len(c.PauseRef) > 0 {
		o.PauseRef = c.PauseRef
	}
	if c.ConcludedFrom != nil && c.ConcludedTo != nil {
		st, err := entryStats(ctx, s.DB, c, *c.ConcludedFrom, *c.ConcludedTo)
		if err != nil {
			return nil, err
		}
		o.ConcludedStats = &st
	}
	rows, err := s.DB.Query(ctx, `SELECT decision, note, reviewer_id, created_at, conclusion, `+StaffNameSQL("reviewer_id")+` FROM seller_case_reviews WHERE case_id = $1 ORDER BY created_at, id`, c.ID)
	if err != nil {
		return nil, err
	}
	o.Reviews = []CaseReview{}
	for rows.Next() {
		var r CaseReview
		var dec int16
		var rid int64
		if err := rows.Scan(&dec, &r.Note, &rid, &r.CreatedAt, &r.Conclusion, &r.ReviewerName); err != nil {
			rows.Close()
			return nil, err
		}
		r.Decision, r.ReviewerID = "approve", ids.Format(ids.Staff, rid)
		if dec == 2 {
			r.Decision = "return"
		}
		o.Reviews = append(o.Reviews, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if c.Status == enum.CaseCancelled && c.CancelledAt != nil {
		o.Cancel = &CaseCancel{Reason: deref(c.CancelReason), At: *c.CancelledAt}
		if c.CancelledBy != nil {
			o.Cancel.By = ids.Format(ids.Staff, *c.CancelledBy)
			if o.Cancel.ByName, err = staffNameOf(ctx, s.DB, *c.CancelledBy); err != nil {
				return nil, err
			}
		}
	}
	ops := staff.Role == enum.RoleOperator || staff.Role == enum.RoleSuper
	blocker := c.concludeBlocker(now)
	o.Can = &CaseCan{
		EditEvidence: ops && c.Status == enum.CaseDraft,
		Disclose:     ops && c.Status == enum.CaseDraft && len(c.Evidence.Samples) > 0,
		Cancel:       ops && c.Status == enum.CaseDraft,
		Retest:       ops && c.Status == enum.CaseAppealed && c.AppealRetest,
		Conclude:     ops && blocker == "",
		Review:       staff.Role == enum.RoleSuper && c.Status == enum.CaseConcluded && (c.ConcludedBy == nil || *c.ConcludedBy != staff.ID),
	}
	// 单管理员模式：结论是自己出的也可以复核
	if !o.Can.Review && staff.Role == enum.RoleSuper && c.Status == enum.CaseConcluded && approval.SingleAdmin(ctx, s.DB) {
		o.Can.Review = true
	}
	if blocker != "" && (c.Status == enum.CaseDisclosed || c.Status == enum.CaseAppealed) {
		o.ConcludeBlocker = &blocker
	}
	return o, nil
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// AdminCase 管理端详情。
func (s *Service) AdminCase(ctx context.Context, staff Staff, id int64) (*CaseDTO, error) {
	c, err := loadCase(ctx, s.DB, id, false)
	if err != nil {
		return nil, err
	}
	return s.buildCase(ctx, c, true, staff)
}

// SellerCase 卖家详情（草稿、撤销的不可见）。
func (s *Service) SellerCase(ctx context.Context, uid, id int64) (*CaseDTO, error) {
	c, err := loadCase(ctx, s.DB, id, false)
	if err != nil {
		return nil, err
	}
	if c.SellerID != uid || c.Status == enum.CaseDraft || c.Status == enum.CaseCancelled {
		return nil, httpx.NotFound("认定程序不存在")
	}
	return s.buildCase(ctx, c, false, Staff{})
}

// CaseFilter 是列表筛选。
type CaseFilter struct {
	Status    int16  // 0 = 全部
	Queue     string // 管理端：conclude（待出结论：已申诉，或已披露且申诉已截止）/ review（待复核）
	ListingID int64
	SellerID  int64
	Active    bool // 只看未结案的（卖家挂牌详情顶部提示用）
	// NotConcludedBy：待复核队列排除这个人自己出的结论（超管不能复核自己的结论，与待办同口径）
	NotConcludedBy int64
}

func (s *Service) listCases(ctx context.Context, f CaseFilter, seller bool, p httpx.Page) ([]CaseListItem, int64, error) {
	conds := []string{"true"}
	args := []any{}
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	if seller {
		conds = append(conds, "c.status NOT IN ("+arg(enum.CaseDraft)+", "+arg(enum.CaseCancelled)+")")
	}
	if f.Status != 0 {
		conds = append(conds, "c.status = "+arg(f.Status))
	}
	switch f.Queue {
	case "":
	case "conclude":
		// 申诉期满才能出结论（卖家申诉后截止前仍可补充）
		conds = append(conds, "(c.status IN ("+arg(enum.CaseAppealed)+", "+arg(enum.CaseDisclosed)+") AND c.appeal_deadline <= "+arg(s.now())+")")
	case "review":
		conds = append(conds, "c.status = "+arg(enum.CaseConcluded))
		if f.NotConcludedBy != 0 {
			conds = append(conds, "c.concluded_by IS DISTINCT FROM "+arg(f.NotConcludedBy))
		}
	default:
		return nil, 0, httpx.BadRequest("queue 取 conclude 或 review")
	}
	if f.ListingID != 0 {
		conds = append(conds, "c.listing_id = "+arg(f.ListingID))
	}
	if f.SellerID != 0 {
		conds = append(conds, "c.seller_id = "+arg(f.SellerID))
	}
	if f.Active {
		conds = append(conds, "c.status IN (1, 2, 3, 4)")
	}
	where := " WHERE " + strings.Join(conds, " AND ")
	var total int64
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM seller_cases c`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	sellerName := "''"
	if !seller {
		sellerName = market.AdminSellerNameSQL("c.seller_id")
	}
	rows, err := s.DB.Query(ctx, `SELECT `+caseCols+`, `+sellerName+caseFrom+where+` ORDER BY c.opened_at DESC, c.id DESC LIMIT `+arg(p.PageSize)+` OFFSET `+arg(p.Offset()), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	now := s.now()
	out := []CaseListItem{}
	for rows.Next() {
		var name string
		c, err := scanCaseWith(rows, &name)
		if err != nil {
			return nil, 0, err
		}
		it := CaseListItem{ID: c.ext(), Status: enum.CaseStatus(c.Status), Kind: enum.CaseKind(c.Kind), KindLabel: caseKindLabel[c.Kind],
			Listing:  CaseListing{ID: ids.Format(ids.Listing, c.ListingID), ShortCode: c.ListingShort, Name: c.ListingName, ModelCode: c.Model, Status: enum.ListingStatus(c.ListingStatus)},
			SellerID: ids.Format(ids.User, c.SellerID), SellerName: name, PeriodFrom: c.PeriodFrom, PeriodTo: c.PeriodTo, Summary: c.Summary, OpenedAt: c.OpenedAt,
			DisclosedAt: c.DisclosedAt, AppealDeadline: c.AppealDeadline, AppealOpen: c.appealOpen(now), Appealed: c.AppealedAt != nil,
			RequestRetest: c.AppealRetest, RetestDone: c.RetestResult != nil, ClosedAt: c.ClosedAt}
		if c.Result != nil && (!seller || c.Status == enum.CaseClosed) {
			r := enum.CaseResult(*c.Result)
			it.Result = &r
		}
		if !seller && c.ConcludedBy != nil {
			v := ids.Format(ids.Staff, *c.ConcludedBy)
			it.ConcludedBy = &v
		}
		out = append(out, it)
	}
	return out, total, rows.Err()
}

// scanCaseWith 读 caseCols 外加一列文本。
func scanCaseWith(rows pgx.Rows, extra *string) (*caseRow, error) {
	var c caseRow
	var ev []byte
	err := rows.Scan(&c.ID, &c.ListingID, &c.SellerID, &c.Kind, &c.Status, &c.PeriodFrom, &c.PeriodTo, &c.Summary, &ev, &c.PauseRef,
		&c.OpenedBy, &c.OpenedAt, &c.DisclosedAt, &c.AppealDeadline, &c.AppealText, &c.AppealKeys, &c.AppealRetest, &c.AppealedAt,
		&c.RetestResult, &c.RetestNote, &c.RetestKeys, &c.RetestPerformed, &c.RetestBy, &c.RetestAt,
		&c.Result, &c.Basis, &c.ConcludedFrom, &c.ConcludedTo, &c.ConcludedBy, &c.ConcludedAt, &c.PreConclude,
		&c.ReviewedBy, &c.ReviewedAt, &c.ClosedAt, &c.Outcome, &c.CancelReason, &c.CancelledBy, &c.CancelledAt,
		&c.ListingShort, &c.ListingName, &c.Model, &c.ListingStatus, extra)
	if err != nil {
		return nil, err
	}
	if len(ev) > 0 {
		if err := json.Unmarshal(ev, &c.Evidence); err != nil {
			return nil, err
		}
	}
	return &c, nil
}

// AdminCases 管理端列表。
func (s *Service) AdminCases(ctx context.Context, f CaseFilter, p httpx.Page) ([]CaseListItem, int64, error) {
	return s.listCases(ctx, f, false, p)
}

// SellerCases 卖家列表（草稿、撤销的不显示）。
func (s *Service) SellerCases(ctx context.Context, uid int64, f CaseFilter, p httpx.Page) ([]CaseListItem, int64, error) {
	f.SellerID, f.Queue = uid, ""
	return s.listCases(ctx, f, true, p)
}

// sellerCaseFile 校验卖家能看这个附件：本人、已披露、文件在证据包或复测附件里。
func (s *Service) sellerCaseFile(ctx context.Context, uid, caseID, fileID int64) (file.File, error) {
	c, err := loadCase(ctx, s.DB, caseID, false)
	if err != nil {
		return file.File{}, err
	}
	if c.SellerID != uid || c.Status == enum.CaseDraft || c.Status == enum.CaseCancelled {
		return file.File{}, httpx.NotFound("认定程序不存在")
	}
	f, err := file.Get(ctx, s.DB, fileID)
	if err != nil {
		return file.File{}, err
	}
	for _, k := range append(append([]string{}, c.Evidence.FileKeys...), c.RetestKeys...) {
		if k == f.Key {
			return f, nil
		}
	}
	return file.File{}, httpx.NotFound("文件不存在")
}
