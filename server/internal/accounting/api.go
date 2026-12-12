package accounting

import (
	"bytes"
	"context"
	"encoding/csv"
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
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 管理端「会计分录」接口（04 P37；财务、超管）。

// DayDTO 是一天的生成记录。
type DayDTO struct {
	Day         string     `json:"day"`
	Cutoff      time.Time  `json:"cutoff"`
	Partial     bool       `json:"partial"`
	Vouchers    int        `json:"vouchers"`
	Lines       int        `json:"lines"`
	Debit       int64      `json:"debit_micros"`
	Credit      int64      `json:"credit_micros"`
	SourceRows  int64      `json:"source_rows"`
	GeneratedBy *string    `json:"generated_by"`
	GeneratedAt time.Time  `json:"generated_at"`
	CheckOK     *bool      `json:"check_ok"`
	CheckedAt   *time.Time `json:"checked_at"`
}

const dayCols = `day::text, cutoff, partial, vouchers, lines, debit, credit, source_rows, generated_by, generated_at, check_ok, checked_at`

func scanDay(row pgx.Row) (*DayDTO, error) {
	var d DayDTO
	var by *int64
	if err := row.Scan(&d.Day, &d.Cutoff, &d.Partial, &d.Vouchers, &d.Lines, &d.Debit, &d.Credit, &d.SourceRows, &by, &d.GeneratedAt,
		&d.CheckOK, &d.CheckedAt); err != nil {
		return nil, err
	}
	if by != nil {
		v := ids.Format(ids.Staff, *by)
		d.GeneratedBy = &v
	}
	return &d, nil
}

func getDay(ctx context.Context, q db.Querier, day time.Time) (*DayDTO, error) {
	return scanDay(q.QueryRow(ctx, `SELECT `+dayCols+` FROM acct_days WHERE day = $1::date`, day.Format(time.DateOnly)))
}

func staffID(r *http.Request) (int64, error) {
	ss := auth.StaffSession(r.Context())
	if ss == nil {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	return ss.SubjectID, nil
}

func parseDate(s, name string) (time.Time, error) {
	d, err := time.Parse(time.DateOnly, strings.TrimSpace(s))
	if err != nil {
		return time.Time{}, httpx.BadRequest(name + " 格式为 YYYY-MM-DD")
	}
	return d, nil
}

// parseRange 读 from、to（北京时间日期，含两端）；没给时默认本月 1 日到今天。maxDays 限制跨度。
func parseRange(r *http.Request, now time.Time, maxDays int) (time.Time, time.Time, error) {
	q := r.URL.Query()
	today := bjDay(now)
	from := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	to := today
	var err error
	if v := q.Get("from"); v != "" {
		if from, err = parseDate(v, "from"); err != nil {
			return from, to, err
		}
	}
	if v := q.Get("to"); v != "" {
		if to, err = parseDate(v, "to"); err != nil {
			return from, to, err
		}
	}
	if to.Before(from) {
		return from, to, httpx.BadRequest("结束日期不能早于开始日期")
	}
	if int(to.Sub(from).Hours()/24)+1 > maxDays {
		return from, to, httpx.BadRequest(fmt.Sprintf("一次最多查 %d 天", maxDays))
	}
	return from, to, nil
}

// ---- 概况与日表 ----

// GET /api/admin/accounting/status
func (s *Service) handleStatus(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	out := map[string]any{"vat_rate_ppm": s.vatRate(ctx), "biz_types": bizList(), "max_rebuild_days": MaxRebuildDays}
	err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		first, err := s.firstDay(ctx, tx)
		if err != nil {
			return err
		}
		if !first.IsZero() {
			out["first_day"] = first.Format(time.DateOnly)
		} else {
			out["first_day"] = nil
		}
		var last *string
		if err := tx.QueryRow(ctx, `SELECT max(day)::text FROM acct_days`).Scan(&last); err != nil {
			return err
		}
		out["last_day"] = last
		if last != nil {
			var detail []byte
			var ok *bool
			var at *time.Time
			if err := tx.QueryRow(ctx, `SELECT check_ok, check_detail, checked_at FROM acct_days WHERE day = $1::date`, *last).Scan(&ok, &detail, &at); err != nil {
				return err
			}
			var res *CheckResult
			if len(detail) > 0 {
				res = &CheckResult{}
				_ = json.Unmarshal(detail, res)
			}
			out["last_check"] = res
		} else {
			out["last_check"] = nil
		}
		return nil
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

func bizList() []map[string]string {
	out := []map[string]string{}
	for _, b := range BizTypes() {
		out = append(out, map[string]string{"code": b.Code(), "label": b.Label()})
	}
	return out
}

// GET /api/admin/accounting/days?from&to（最多 400 天，新的在前）
func (s *Service) handleDays(w http.ResponseWriter, r *http.Request) error {
	from, to, err := parseRange(r, s.now(), 400)
	if err != nil {
		return err
	}
	rows, err := s.d.DB.Query(r.Context(), `SELECT `+dayCols+` FROM acct_days WHERE day >= $1::date AND day <= $2::date ORDER BY day DESC`,
		from.Format(time.DateOnly), to.Format(time.DateOnly))
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []DayDTO{}
	for rows.Next() {
		d, err := scanDay(rows)
		if err != nil {
			return err
		}
		out = append(out, *d)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": out})
	return nil
}

// ---- 科目 ----

// SubjectDTO 是一个科目。
type SubjectDTO struct {
	Role      string    `json:"role"`
	Code      string    `json:"code"`
	Name      string    `json:"name"`
	Category  string    `json:"category"`  // asset | liability | equity | cost | pnl
	Direction string    `json:"direction"` // debit | credit
	Note      string    `json:"note"`
	UpdatedBy *string   `json:"updated_by"`
	UpdatedAt time.Time `json:"updated_at"`
}

var categoryCode = map[int16]string{1: "asset", 2: "liability", 3: "equity", 4: "cost", 5: "pnl"}

type subject struct {
	code, name string
	direction  int16
	sort       int
}

func loadSubjects(ctx context.Context, q db.Querier) ([]SubjectDTO, map[string]subject, error) {
	rows, err := q.Query(ctx, `SELECT role, code, name, category, direction, sort, note, updated_by, updated_at FROM acct_subjects ORDER BY sort, role`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var list []SubjectDTO
	m := map[string]subject{}
	for rows.Next() {
		var x SubjectDTO
		var cat, dir int16
		var sort int
		var by *int64
		if err := rows.Scan(&x.Role, &x.Code, &x.Name, &cat, &dir, &sort, &x.Note, &by, &x.UpdatedAt); err != nil {
			return nil, nil, err
		}
		x.Category = categoryCode[cat]
		x.Direction = "debit"
		if dir == directionCredit {
			x.Direction = "credit"
		}
		if by != nil {
			v := ids.Format(ids.Staff, *by)
			x.UpdatedBy = &v
		}
		list = append(list, x)
		m[x.Role] = subject{code: x.Code, name: x.Name, direction: dir, sort: sort}
	}
	return list, m, rows.Err()
}

// GET /api/admin/accounting/subjects
func (s *Service) handleSubjects(w http.ResponseWriter, r *http.Request) error {
	list, _, err := loadSubjects(r.Context(), s.d.DB)
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": list})
	return nil
}

var reSubjectCode = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.\-]{0,31}$`)

// PUT /api/admin/accounting/subjects/{role}（改科目代码、名称；不用重新生成凭证）
func (s *Service) handleSubjectUpdate(w http.ResponseWriter, r *http.Request) error {
	actor, err := staffID(r)
	if err != nil {
		return err
	}
	role := r.PathValue("role")
	var req struct {
		Code string `json:"code"`
		Name string `json:"name"`
	}
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	req.Code, req.Name = strings.TrimSpace(req.Code), strings.TrimSpace(req.Name)
	if !reSubjectCode.MatchString(req.Code) {
		return httpx.BadRequest("科目代码 1～32 位，只能用数字、字母、点和横线（例如 220201 或 2202.01）")
	}
	if n := utf8.RuneCountInString(req.Name); n < 1 || n > 60 {
		return httpx.BadRequest("科目名称 1～60 字")
	}
	ctx := r.Context()
	var out SubjectDTO
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		var oldCode, oldName string
		if err := tx.QueryRow(ctx, `SELECT code, name FROM acct_subjects WHERE role = $1 FOR UPDATE`, role).Scan(&oldCode, &oldName); err != nil {
			if db.IsNoRows(err) {
				return httpx.NotFound("科目不存在")
			}
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE acct_subjects SET code = $2, name = $3, updated_by = $4, updated_at = now() WHERE role = $1`,
			role, req.Code, req.Name, actor); err != nil {
			if db.IsUniqueViolation(err, "") {
				return httpx.Conflict("科目代码 " + req.Code + " 已被另一个科目使用")
			}
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "accounting.subject_update", ObjectType: "acct_subject", ObjectID: role,
			Before: map[string]string{"code": oldCode, "name": oldName}, After: map[string]string{"code": req.Code, "name": req.Name}}); err != nil {
			return err
		}
		list, _, err := loadSubjects(ctx, tx)
		for _, x := range list {
			if x.Role == role {
				out = x
			}
		}
		return err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// ---- 凭证 ----

// LineDTO 是一行分录。
type LineDTO struct {
	LineNo      int    `json:"line_no"`
	Role        string `json:"role"`
	SubjectCode string `json:"subject_code"`
	SubjectName string `json:"subject_name"`
	Memo        string `json:"memo"`
	Debit       int64  `json:"debit_micros"`
	Credit      int64  `json:"credit_micros"`
}

// VoucherDTO 是一张凭证。
type VoucherDTO struct {
	ID         string    `json:"id"`
	No         string    `json:"voucher_no"` // 记-0001（按月从 1 起，按日期、业务类型排）
	Period     string    `json:"period"`     // YYYY-MM
	Day        string    `json:"day"`
	BizType    string    `json:"biz_type"`
	BizLabel   string    `json:"biz_label"`
	Summary    string    `json:"summary"`
	Debit      int64     `json:"debit_micros"`
	Credit     int64     `json:"credit_micros"`
	SourceRows int       `json:"source_rows"`
	Partial    bool      `json:"partial"` // 所在那天还没结束（只生成到当时），之后按全天重算，金额与凭证号可能变
	Lines      []LineDTO `json:"lines"`
}

type voucherFilter struct {
	from, to time.Time
	biz      BizType
	role     string
	skip     []string // 不取的日子（YYYY-MM-DD；导出时跳过还会变的日子）
}

func parseVoucherFilter(r *http.Request, now time.Time, maxDays int) (voucherFilter, error) {
	var f voucherFilter
	var err error
	if f.from, f.to, err = parseRange(r, now, maxDays); err != nil {
		return f, err
	}
	q := r.URL.Query()
	if v := q.Get("biz_type"); v != "" {
		b, ok := ParseBiz(v)
		if !ok {
			return f, httpx.BadRequest("biz_type 不对")
		}
		f.biz = b
	}
	f.role = q.Get("subject")
	return f, nil
}

// queryVouchers 按条件取凭证（含分录）。凭证号按整月编，不受筛选影响。limit ≤ 0 表示不分页。
func queryVouchers(ctx context.Context, q db.Querier, f voucherFilter, limit, offset int) ([]VoucherDTO, int64, error) {
	monthStart := time.Date(f.from.Year(), f.from.Month(), 1, 0, 0, 0, 0, time.UTC)
	skip := f.skip
	if skip == nil {
		skip = []string{} // NULL 会让 NOT (… = ANY) 把所有行滤掉
	}
	args := []any{monthStart.Format(time.DateOnly), f.from.Format(time.DateOnly), f.to.Format(time.DateOnly), int16(f.biz), f.role, skip}
	base := `WITH n AS (SELECT v.*, row_number() OVER (PARTITION BY date_trunc('month', v.day) ORDER BY v.day, v.biz_type) AS no
			FROM acct_vouchers v WHERE v.day >= $1::date AND v.day <= $3::date)
		SELECT %s FROM n WHERE n.day >= $2::date AND ($4 = 0 OR n.biz_type = $4) AND NOT (n.day::text = ANY($6::text[]))
		  AND ($5 = '' OR EXISTS (SELECT 1 FROM acct_voucher_lines l WHERE l.voucher_id = n.id AND l.role = $5))`
	var total int64
	if err := q.QueryRow(ctx, fmt.Sprintf(base, "count(*)"), args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	sql := fmt.Sprintf(base, "n.id, n.no, n.day::text, n.biz_type, n.summary, n.debit, n.credit, n.source_rows, "+
		"COALESCE((SELECT d.partial FROM acct_days d WHERE d.day = n.day), false)") + ` ORDER BY n.day, n.biz_type`
	if limit > 0 {
		sql += fmt.Sprintf(" LIMIT %d OFFSET %d", limit, offset)
	}
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, 0, err
	}
	var out []VoucherDTO
	var idList []int64
	for rows.Next() {
		var v VoucherDTO
		var id, no int64
		var biz int16
		if err := rows.Scan(&id, &no, &v.Day, &biz, &v.Summary, &v.Debit, &v.Credit, &v.SourceRows, &v.Partial); err != nil {
			rows.Close()
			return nil, 0, err
		}
		v.ID, v.No, v.Period = ids.Format(ids.AcctVoucher, id), fmt.Sprintf("记-%04d", no), v.Day[:7]
		v.BizType, v.BizLabel, v.Lines = BizType(biz).Code(), BizType(biz).Label(), []LineDTO{}
		out = append(out, v)
		idList = append(idList, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(idList) == 0 {
		return []VoucherDTO{}, total, nil
	}
	_, subj, err := loadSubjects(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	pos := map[int64]int{}
	for i, id := range idList {
		pos[id] = i
	}
	lr, err := q.Query(ctx, `SELECT voucher_id, line_no, role, memo, debit, credit FROM acct_voucher_lines WHERE voucher_id = ANY($1) ORDER BY voucher_id, line_no`, idList)
	if err != nil {
		return nil, 0, err
	}
	defer lr.Close()
	for lr.Next() {
		var vid int64
		var l LineDTO
		if err := lr.Scan(&vid, &l.LineNo, &l.Role, &l.Memo, &l.Debit, &l.Credit); err != nil {
			return nil, 0, err
		}
		l.SubjectCode, l.SubjectName = subj[l.Role].code, subj[l.Role].name
		i := pos[vid]
		out[i].Lines = append(out[i].Lines, l)
	}
	return out, total, lr.Err()
}

// GET /api/admin/accounting/vouchers?from&to&biz_type&subject&page&page_size（最多 366 天）
func (s *Service) handleVouchers(w http.ResponseWriter, r *http.Request) error {
	f, err := parseVoucherFilter(r, s.now(), 366)
	if err != nil {
		return err
	}
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	list, total, err := queryVouchers(ctx, s.d.DB, f, p.PageSize, p.Offset())
	if err != nil {
		return err
	}
	resp := map[string]any{"items": list, "total": total, "page": p.Page, "page_size": p.PageSize}
	// 选了科目时附上该科目在期间内的借贷合计
	if f.role != "" {
		var dr, cr int64
		if err := s.d.DB.QueryRow(ctx, `SELECT COALESCE(sum(l.debit), 0)::bigint, COALESCE(sum(l.credit), 0)::bigint FROM acct_voucher_lines l
			JOIN acct_vouchers v ON v.id = l.voucher_id WHERE v.day >= $1::date AND v.day <= $2::date AND l.role = $3 AND ($4 = 0 OR v.biz_type = $4)`,
			f.from.Format(time.DateOnly), f.to.Format(time.DateOnly), f.role, int16(f.biz)).Scan(&dr, &cr); err != nil {
			return err
		}
		resp["subject_total"] = map[string]int64{"debit_micros": dr, "credit_micros": cr}
	}
	httpx.OK(w, resp)
	return nil
}

// ---- 导出 ----

// bom 是 UTF-8 字节序标记（Excel、金蝶、用友按它识别 UTF-8）。
const bom = "\xEF\xBB\xBF"

// fen 把微元四舍五入到分（远离零）。
func fen(m int64) int64 {
	if m < 0 {
		return -((-m + 5_000) / 10_000)
	}
	return (m + 5_000) / 10_000
}

func fenText(f int64) string {
	if f == 0 {
		return ""
	}
	neg := f < 0
	if neg {
		f = -f
	}
	s := fmt.Sprintf("%d.%02d", f/100, f%100)
	if neg {
		s = "-" + s
	}
	return s
}

// exportFormats 是三种列头。每列取值见 exportRow。
var exportFormats = map[string][]string{
	"generic": {"凭证日期", "会计年度", "会计期间", "凭证字", "凭证号", "分录号", "摘要", "科目编码", "科目名称", "币别", "汇率", "借方金额", "贷方金额", "附件数", "制单人", "业务类型"},
	"kingdee": {"日期", "会计年度", "期间", "凭证字", "凭证号", "分录号", "摘要", "科目编码", "科目名称", "币别", "汇率", "原币金额", "借方金额", "贷方金额", "制单人"},
	"yonyou":  {"制单日期", "凭证类别", "凭证号", "附单据数", "摘要", "科目编码", "科目名称", "借方金额", "贷方金额", "币种", "汇率", "制单人"},
}

type exportLine struct {
	code, name, memo string
	dr, cr           int64 // 分
}

// exportLines 把一张凭证的分录取整到分，借贷差补一行尾差（「导出取整差」）。
func exportLines(v VoucherDTO, subj map[string]subject) []exportLine {
	var out []exportLine
	var dr, cr int64
	for _, l := range v.Lines {
		e := exportLine{code: l.SubjectCode, name: l.SubjectName, memo: l.Memo, dr: fen(l.Debit), cr: fen(l.Credit)}
		if e.dr == 0 && e.cr == 0 {
			continue // 不足半分的行
		}
		dr, cr = dr+e.dr, cr+e.cr
		out = append(out, e)
	}
	if d := dr - cr; d != 0 {
		r := subj[RoleRounding]
		e := exportLine{code: r.code, name: r.name, memo: "导出取整差"}
		if d > 0 {
			e.cr = d
		} else {
			e.dr = -d
		}
		out = append(out, e)
	}
	return out
}

func exportRow(format string, v VoucherDTO, i int, l exportLine) []string {
	day := v.Day
	year, period := day[:4], strings.TrimLeft(day[5:7], "0")
	no := strings.TrimPrefix(v.No, "记-")
	memo := day[5:] + " " + l.memo
	amt := l.dr
	if amt == 0 {
		amt = l.cr
	}
	switch format {
	case "kingdee":
		return []string{day, year, period, "记", no, fmt.Sprint(i), memo, l.code, l.name, "人民币", "1", fenText(amt), fenText(l.dr), fenText(l.cr), "系统"}
	case "yonyou":
		return []string{day, "记", no, "0", memo, l.code, l.name, fenText(l.dr), fenText(l.cr), "人民币", "1", "系统"}
	}
	return []string{day, year, period, "记", no, fmt.Sprint(i), memo, l.code, l.name, "人民币", "1", fenText(l.dr), fenText(l.cr), "0", "系统", v.BizLabel}
}

// SkippedDay 是导出时跳过的一天。
type SkippedDay struct {
	Day    string `json:"day"`
	Reason string `json:"reason"`
}

// unstableDays 是 [from, to] 里凭证以后还会变、导出时跳过的日子：
// 当天未结束（只生成到当时，之后任务按全天重算，金额会变、当天多出的业务类型插进当天顺序，凭证号也可能挪）；
// 有台账但还没生成；以及同一个月里排在这些日子之后的日子（凭证号按整月从 1 起连续编，前面补上凭证后面的号都会往后挪）。
// 最早有台账那天之前没有生成记录的日子本来就没有凭证，不算。
func (s *Service) unstableDays(ctx context.Context, from, to time.Time) ([]SkippedDay, error) {
	monthStart := time.Date(from.Year(), from.Month(), 1, 0, 0, 0, 0, time.UTC)
	out := []SkippedDay{}
	err := db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		first, err := s.firstDay(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT g::date, d.day IS NOT NULL, COALESCE(d.partial, false) FROM generate_series($1::date, $2::date, interval '1 day') g
			LEFT JOIN acct_days d ON d.day = g::date ORDER BY 1`, monthStart.Format(time.DateOnly), to.Format(time.DateOnly))
		if err != nil {
			return err
		}
		defer rows.Close()
		var month time.Month
		broken := ""
		for rows.Next() {
			var day time.Time
			var exists, partial bool
			if err := rows.Scan(&day, &exists, &partial); err != nil {
				return err
			}
			day = day.UTC()
			if day.Month() != month {
				month, broken = day.Month(), ""
			}
			ds := day.Format(time.DateOnly)
			reason := ""
			switch {
			case exists && partial:
				reason = "当天还没结束（只生成到当时），之后系统会按全天重算，金额和凭证号可能变"
			case !exists && !first.IsZero() && !day.Before(first):
				reason = "还没生成"
			}
			if reason != "" && broken == "" {
				broken = ds
			} else if reason == "" && broken != "" {
				reason = "本月 " + broken + " 还没按全天生成，补上后这天的凭证号会往后挪"
			}
			if reason != "" && !day.Before(from) {
				out = append(out, SkippedDay{Day: ds, Reason: reason})
			}
		}
		return rows.Err()
	})
	return out, err
}

func skippedList(sk []SkippedDay) []string {
	out := make([]string, 0, len(sk))
	for _, x := range sk {
		out = append(out, x.Day)
	}
	return out
}

// GET /api/admin/accounting/export/check?from&to&biz_type&subject（导出前预检：能导出多少张、跳过哪些日子；页面据此提示）
func (s *Service) handleExportCheck(w http.ResponseWriter, r *http.Request) error {
	f, err := parseVoucherFilter(r, s.now(), 366)
	if err != nil {
		return err
	}
	ctx := r.Context()
	sk, err := s.unstableDays(ctx, f.from, f.to)
	if err != nil {
		return err
	}
	f.skip = skippedList(sk)
	_, total, err := queryVouchers(ctx, s.d.DB, f, 1, 0)
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"from": f.from.Format(time.DateOnly), "to": f.to.Format(time.DateOnly), "vouchers": total, "skipped": sk})
	return nil
}

// unstableMemo 是 include_unstable=1 时未定稿日子分录摘要的前缀。
const unstableMemo = "【未定稿】"

// GET /api/admin/accounting/export?from&to&biz_type&subject&format=generic|kingdee|yonyou[&include_unstable=1]（通用凭证 CSV，UTF-8 带 BOM；最多 366 天）。
// 默认只导出已按全天生成、凭证号不会再变的日子（unstableDays 跳过的不导，跳过的天数放在 X-Acct-Skipped-Days）。
// include_unstable=1 只供核对（页面不提供）：跳过的日子也导出，摘要前加「【未定稿，数字会变】」，文件名带「含未定稿」，不要导入财务软件。
func (s *Service) handleExport(w http.ResponseWriter, r *http.Request) error {
	f, err := parseVoucherFilter(r, s.now(), 366)
	if err != nil {
		return err
	}
	sk, err := s.unstableDays(r.Context(), f.from, f.to)
	if err != nil {
		return err
	}
	unstable := map[string]bool{}
	withUnstable := r.URL.Query().Get("include_unstable") == "1"
	if withUnstable {
		for _, x := range sk {
			unstable[x.Day] = true
		}
	} else {
		f.skip = skippedList(sk)
	}
	format := r.URL.Query().Get("format")
	if format == "" {
		format = "generic"
	}
	header, ok := exportFormats[format]
	if !ok {
		return httpx.BadRequest("format 取 generic、kingdee 或 yonyou")
	}
	ctx := r.Context()
	data, n, err := voucherCSV(ctx, s.d.DB, f, format, header, unstable)
	if err != nil {
		return err
	}
	if err := audit.Write(ctx, s.d.DB, audit.Entry{Action: "accounting.export", ObjectType: "acct_voucher", ObjectID: f.from.Format(time.DateOnly) + "~" + f.to.Format(time.DateOnly),
		After: map[string]any{"format": format, "vouchers": n, "biz_type": f.biz.Code(), "subject": f.role, "skipped_days": len(sk), "include_unstable": withUnstable}}); err != nil {
		return err
	}
	name := fmt.Sprintf("凭证_%s_%s_%s.csv", f.from.Format("20060102"), f.to.Format("20060102"), format)
	if withUnstable && len(sk) > 0 {
		name = strings.TrimSuffix(name, ".csv") + "_含未定稿.csv"
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="vouchers.csv"; filename*=UTF-8''%s`, urlEscape(name)))
	if !withUnstable {
		w.Header().Set("X-Acct-Skipped-Days", fmt.Sprint(len(sk)))
	}
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
	return nil
}

// voucherCSV 生成凭证 CSV（UTF-8 带 BOM），返回内容与凭证张数（导出接口与月度导出包共用）。
func voucherCSV(ctx context.Context, q db.Querier, f voucherFilter, format string, header []string, unstable map[string]bool) ([]byte, int, error) {
	list, _, err := queryVouchers(ctx, q, f, 0, 0)
	if err != nil {
		return nil, 0, err
	}
	_, subj, err := loadSubjects(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	var buf bytes.Buffer
	buf.WriteString(bom)
	cw := csv.NewWriter(&buf)
	_ = cw.Write(header)
	for _, v := range list {
		for i, l := range exportLines(v, subj) {
			if unstable[v.Day] {
				l.memo = unstableMemo + l.memo
			}
			_ = cw.Write(exportRow(format, v, i+1, l))
		}
	}
	cw.Flush()
	return buf.Bytes(), len(list), cw.Error()
}

func urlEscape(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// ---- 试算平衡表 ----

// TrialRow 是试算平衡表的一行（金额按科目方向放在借方或贷方列）。
type TrialRow struct {
	Role          string `json:"role"`
	Code          string `json:"subject_code"`
	Name          string `json:"subject_name"`
	OpeningDebit  int64  `json:"opening_debit_micros"`
	OpeningCredit int64  `json:"opening_credit_micros"`
	Debit         int64  `json:"debit_micros"`
	Credit        int64  `json:"credit_micros"`
	ClosingDebit  int64  `json:"closing_debit_micros"`
	ClosingCredit int64  `json:"closing_credit_micros"`
}

// TrialBalance 是月度试算平衡表。
type TrialBalance struct {
	Month    string     `json:"month"`
	Rows     []TrialRow `json:"rows"`
	Total    TrialRow   `json:"total"`
	Balanced bool       `json:"balanced"`
	Complete bool       `json:"complete"` // 这个月每天都按全天生成了
}

func sides(net int64) (int64, int64) {
	if net >= 0 {
		return net, 0
	}
	return 0, -net
}

// trialBalance 算某月的试算平衡表。
func trialBalance(ctx context.Context, q db.Querier, month time.Time) (*TrialBalance, error) {
	first := time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, time.UTC)
	last := first.AddDate(0, 1, -1)
	list, _, err := loadSubjects(ctx, q)
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT l.role,
		COALESCE(sum(l.debit - l.credit) FILTER (WHERE v.day < $1::date), 0)::bigint,
		COALESCE(sum(l.debit) FILTER (WHERE v.day >= $1::date), 0)::bigint,
		COALESCE(sum(l.credit) FILTER (WHERE v.day >= $1::date), 0)::bigint
		FROM acct_voucher_lines l JOIN acct_vouchers v ON v.id = l.voucher_id WHERE v.day <= $2::date GROUP BY 1`,
		first.Format(time.DateOnly), last.Format(time.DateOnly))
	if err != nil {
		return nil, err
	}
	type agg struct{ open, dr, cr int64 }
	m := map[string]agg{}
	for rows.Next() {
		var role string
		var a agg
		if err := rows.Scan(&role, &a.open, &a.dr, &a.cr); err != nil {
			rows.Close()
			return nil, err
		}
		m[role] = a
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	tb := &TrialBalance{Month: first.Format("2006-01"), Rows: []TrialRow{}}
	for _, sub := range list {
		a, ok := m[sub.Role]
		if !ok {
			continue
		}
		row := TrialRow{Role: sub.Role, Code: sub.Code, Name: sub.Name, Debit: a.dr, Credit: a.cr}
		row.OpeningDebit, row.OpeningCredit = sides(a.open)
		row.ClosingDebit, row.ClosingCredit = sides(a.open + a.dr - a.cr)
		tb.Rows = append(tb.Rows, row)
		t := &tb.Total
		t.OpeningDebit, t.OpeningCredit = t.OpeningDebit+row.OpeningDebit, t.OpeningCredit+row.OpeningCredit
		t.Debit, t.Credit = t.Debit+row.Debit, t.Credit+row.Credit
		t.ClosingDebit, t.ClosingCredit = t.ClosingDebit+row.ClosingDebit, t.ClosingCredit+row.ClosingCredit
	}
	t := tb.Total
	tb.Balanced = t.OpeningDebit == t.OpeningCredit && t.Debit == t.Credit && t.ClosingDebit == t.ClosingCredit
	var full int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM acct_days WHERE day >= $1::date AND day <= $2::date AND NOT partial`,
		first.Format(time.DateOnly), last.Format(time.DateOnly)).Scan(&full); err != nil {
		return nil, err
	}
	tb.Complete = full == last.Day()
	return tb, nil
}

// GET /api/admin/accounting/trial-balance?month=YYYY-MM[&format=csv]
func (s *Service) handleTrialBalance(w http.ResponseWriter, r *http.Request) error {
	ms := r.URL.Query().Get("month")
	month := bjDay(s.now())
	if ms != "" {
		m, err := time.Parse("2006-01", ms)
		if err != nil {
			return httpx.BadRequest("month 格式为 YYYY-MM")
		}
		month = m
	}
	ctx := r.Context()
	tb, err := trialBalance(ctx, s.d.DB, month)
	if err != nil {
		return err
	}
	if r.URL.Query().Get("format") != "csv" {
		httpx.OK(w, tb)
		return nil
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="trial-balance.csv"; filename*=UTF-8''%s`, urlEscape("试算平衡表_"+tb.Month+".csv")))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(trialCSV(tb))
	return nil
}

// trialCSV 生成试算平衡表 CSV（UTF-8 带 BOM）。
func trialCSV(tb *TrialBalance) []byte {
	var buf bytes.Buffer
	buf.WriteString(bom)
	cw := csv.NewWriter(&buf)
	_ = cw.Write([]string{"科目编码", "科目名称", "期初借方", "期初贷方", "本期借方", "本期贷方", "期末借方", "期末贷方"})
	y := func(m int64) string { return fenText(fen(m)) }
	for _, x := range append(tb.Rows, TrialRow{Name: "合计", OpeningDebit: tb.Total.OpeningDebit, OpeningCredit: tb.Total.OpeningCredit, Debit: tb.Total.Debit,
		Credit: tb.Total.Credit, ClosingDebit: tb.Total.ClosingDebit, ClosingCredit: tb.Total.ClosingCredit}) {
		_ = cw.Write([]string{x.Code, x.Name, y(x.OpeningDebit), y(x.OpeningCredit), y(x.Debit), y(x.Credit), y(x.ClosingDebit), y(x.ClosingCredit)})
	}
	if !tb.Complete { // 这个月还有日子没按全天生成（含当天未结束），数字以后会变
		_ = cw.Write([]string{"", "注：这个月还有日子没按全天生成（含当天未结束），以上数字之后会变，月结后再导出"})
	}
	cw.Flush()
	return buf.Bytes()
}

// ---- 重新生成与核对 ----

// POST /api/admin/accounting/rebuild {"from":"YYYY-MM-DD","to":"YYYY-MM-DD"}（最多 92 天；到今天为止，今天标「当天未结束」）
func (s *Service) handleRebuild(w http.ResponseWriter, r *http.Request) error {
	actor, err := staffID(r)
	if err != nil {
		return err
	}
	var req struct {
		From      string `json:"from"`
		To        string `json:"to"`
		Confirmed bool   `json:"confirm_exported"` // 范围里有已导出的月份时须确认（重新生成后须整月重导）
	}
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	from, err := parseDate(req.From, "from")
	if err != nil {
		return err
	}
	to, err := parseDate(req.To, "to")
	if err != nil {
		return err
	}
	ctx := r.Context()
	if !req.Confirmed {
		if months, err := exportedMonths(ctx, s.d.DB, from, to); err != nil {
			return err
		} else if len(months) > 0 {
			return httpx.E(httpx.CodeConflict, fmt.Sprintf("%s 的凭证已经导出过。重新生成后该月会标「导出后有改动，须整月重导」，财务软件里也要整月重导。确认要重新生成请再提交一次（confirm_exported = true）",
				strings.Join(months, "、")))
		}
	}
	days, res, err := s.Rebuild(ctx, from, to, actor)
	var re *ErrRange
	switch {
	case errors.Is(err, ErrFutureDay):
		return httpx.BadRequest("只能生成到今天")
	case errors.As(err, &re):
		return httpx.BadRequest(re.Error())
	case err != nil:
		return err
	}
	if err := audit.Write(ctx, s.d.DB, audit.Entry{Action: "accounting.rebuild", ObjectType: "acct_day", ObjectID: req.From + "~" + req.To,
		After: map[string]any{"days": len(days), "check_ok": res != nil && res.OK}}); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"days": days, "check": res})
	return nil
}

// POST /api/admin/accounting/check（立即核对截止到最近一个已生成的日子）
func (s *Service) handleCheck(w http.ResponseWriter, r *http.Request) error {
	res, err := s.CheckLatest(r.Context())
	if err != nil {
		return err
	}
	if res == nil {
		return httpx.Conflict("还没有生成过任何一天的凭证")
	}
	httpx.OK(w, res)
	return nil
}
