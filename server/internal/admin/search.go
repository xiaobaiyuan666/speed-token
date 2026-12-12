package admin

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 全局搜索：GET /api/admin/search?q=（任意后台角色，按角色只查能看的表）。
//
// 认得的输入：
//   - 用户：usr_…、11 位手机号、手机尾号 4 位、昵称或已通过的企业名称（≥ 2 个字）
//   - 实名 kyc_…；挂牌 lst_…、6 位短码（可带 @）、挂牌所属资产名称（≥ 2 个字）；上架审核 rev_…
//   - 充值订单 RC… / rco_…；退款 RF… / rcr_…；结算申请 SR… / srq_…；对账单 ST… / stm_…
//   - 争议 DS… / dsp_…；风控事件 rsk_…；内容安全命中 csh_…；违约认定 cas_…；申诉 TA… / tap_…；供应商入驻 SA… / sap_…
//   - 请求 ID req_…（调用记录 + 内容安全命中）
//
// 返回 {items: [{type, id, title, sub, at}]}，最多 20 条；id 是对应页面抽屉认的编号（?id=），前端按 type 拼落点。
// 手机号一律脱敏，不返回个人实名姓名。
const searchLimit = 20

type searchHit struct {
	Type  string     `json:"type"`
	ID    string     `json:"id"`
	Title string     `json:"title"`
	Sub   string     `json:"sub"`
	At    *time.Time `json:"at,omitempty"`
}

// 各类结果对哪些角色可见（与前端页面的 roles 一致；超管全部可见）
var searchRoles = map[string][]int16{
	"user":               {enum.RoleOperator, enum.RoleFinance},
	"kyc":                {enum.RoleOperator},
	"listing":            {enum.RoleOperator},
	"review":             {enum.RoleOperator},
	"recharge_order":     {enum.RoleFinance},
	"refund":             {enum.RoleFinance},
	"settlement_request": {enum.RoleFinance},
	"statement":          {enum.RoleFinance},
	"dispute":            {enum.RoleOperator, enum.RoleFinance},
	"risk_event":         {enum.RoleOperator, enum.RoleFinance},
	"content_hit":        {enum.RoleOperator},
	"case":               {enum.RoleOperator},
	"trust_appeal":       {enum.RoleOperator},
	"supplier_app":       {enum.RoleOperator, enum.RoleFinance},
	"request":            {enum.RoleOperator, enum.RoleFinance},
}

func searchAllowed(role int16, typ string) bool {
	if role == enum.RoleSuper {
		return true
	}
	for _, r := range searchRoles[typ] {
		if r == role {
			return true
		}
	}
	return false
}

// 业务编号：两位大写前缀 + 日期与编码（ids.NewNo / 对账单 ST+年月+随机码），只含字母数字
var (
	reBizNo     = regexp.MustCompile(`^(RC|RF|SR|ST|DS|TA|SA)[0-9A-Z]{6,30}$`)
	reShortCode = regexp.MustCompile(`^[a-z0-9]{6}$`)
)

// searchPrefixes：带前缀的对外 ID → 结果类型
var searchPrefixes = map[ids.Kind]string{
	ids.User: "user", ids.IdentityVerify: "kyc", ids.Listing: "listing", ids.ListingReview: "review",
	ids.RechargeOrder: "recharge_order", ids.RechargeRefund: "refund", ids.SettlementRequest: "settlement_request",
	ids.Statement: "statement", ids.Dispute: "dispute", ids.RiskEvent: "risk_event", ids.ContentHit: "content_hit",
	ids.SellerCase: "case", ids.TrustAppeal: "trust_appeal", ids.SupplierApp: "supplier_app",
}

// searchKind 判断输入属于哪一种（纯函数，单测覆盖）：返回 "id:<type>"、"no:<前缀>"、"request"、"phone"、"tail"、"short"、"text" 或 ""（不认识）
func searchKind(q string) string {
	if q == "" {
		return ""
	}
	if strings.HasPrefix(q, string(ids.Request)+"_") {
		return "request"
	}
	if i := strings.IndexByte(q, '_'); i > 0 {
		if typ, ok := searchPrefixes[ids.Kind(strings.ToLower(q[:i]))]; ok {
			return "id:" + typ
		}
	}
	if up := strings.ToUpper(q); reBizNo.MatchString(up) {
		return "no:" + up[:2]
	}
	if isDigits(q) {
		switch len(q) {
		case 11:
			return "phone"
		case 4:
			return "tail"
		case 6:
			return "short"
		}
		return ""
	}
	if s := strings.TrimPrefix(q, "@"); reShortCode.MatchString(s) && s != q {
		return "short"
	}
	if utf8.RuneCountInString(q) < 2 {
		return ""
	}
	if reShortCode.MatchString(q) {
		return "short+text"
	}
	return "text"
}

// GET /api/admin/search?q=
func (h *handler) search(w http.ResponseWriter, r *http.Request) error {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if utf8.RuneCountInString(q) > 64 {
		return httpx.BadRequest("搜索内容最长 64 个字")
	}
	st := staffOf(r)
	role := int16(0)
	if st != nil {
		role = st.Role
	}
	s := &searcher{h: h, ctx: r.Context(), role: role}
	if err := s.run(q); err != nil {
		return err
	}
	if s.out == nil {
		s.out = []searchHit{}
	}
	httpx.OK(w, map[string]any{"items": s.out})
	return nil
}

type searcher struct {
	h    *handler
	ctx  context.Context
	role int16
	out  []searchHit
}

func (s *searcher) full() bool { return len(s.out) >= searchLimit }

// query 执行一条查询，每行扫描成一个结果；类型不可见或已满时跳过
func (s *searcher) query(typ, sql string, scan func(row interface{ Scan(...any) error }) (searchHit, error), args ...any) error {
	if s.full() || !searchAllowed(s.role, typ) {
		return nil
	}
	rows, err := s.h.d.DB.Query(s.ctx, sql+` LIMIT `+itoa(searchLimit-len(s.out)), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		x, err := scan(rows)
		if err != nil {
			return err
		}
		x.Type = typ
		if x.At != nil {
			t := x.At.UTC()
			x.At = &t
		}
		s.out = append(s.out, x)
	}
	return rows.Err()
}

func (s *searcher) run(q string) error {
	kind := searchKind(q)
	switch {
	case kind == "":
		return nil
	case kind == "request":
		return s.requests(q)
	case strings.HasPrefix(kind, "id:"):
		typ := strings.TrimPrefix(kind, "id:")
		i := strings.IndexByte(q, '_')
		id, err := ids.Parse(ids.Kind(strings.ToLower(q[:i])), strings.ToLower(q[:i])+q[i:])
		if err != nil {
			return nil // 前缀对、编码不对：当作没有结果
		}
		return s.byID(typ, id)
	case strings.HasPrefix(kind, "no:"):
		return s.byNo(strings.TrimPrefix(kind, "no:"), strings.ToUpper(q))
	case kind == "phone":
		return s.users(`u.phone = $1`, q)
	case kind == "tail":
		return s.users(`right(u.phone, 4) = $1`, q)
	case kind == "short":
		return s.listings(`l.short_code = $1`, strings.TrimPrefix(q, "@"))
	case kind == "short+text":
		if err := s.listings(`l.short_code = $1`, q); err != nil {
			return err
		}
		return s.text(q)
	default:
		return s.text(q)
	}
}

func (s *searcher) text(q string) error {
	like := "%" + escapeLike(q) + "%"
	if err := s.users(`(u.nickname ILIKE $1 OR EXISTS (SELECT 1 FROM identity_verifications iv WHERE iv.user_id = u.id
		AND iv.status = `+itoa(int(enum.KYCApproved))+` AND iv.kind = `+itoa(int(enum.IdentityEnterprise))+` AND iv.real_name ILIKE $1))`, like); err != nil {
		return err
	}
	return s.listings(`(a.name ILIKE $1 OR l.model_code ILIKE $1)`, like)
}

const searchUserSQL = `SELECT u.id, u.phone, NULLIF(btrim(u.nickname), ''),
	(SELECT iv.real_name FROM identity_verifications iv WHERE iv.user_id = u.id AND iv.kind = 2 AND iv.status = 3 ORDER BY iv.decided_at DESC NULLS LAST LIMIT 1),
	u.created_at FROM users u WHERE `

func (s *searcher) users(cond string, arg any) error {
	return s.query("user", searchUserSQL+cond+` ORDER BY u.id DESC`, func(row interface{ Scan(...any) error }) (searchHit, error) {
		var x searchHit
		var id int64
		var phone string
		var nick, ent *string
		var at time.Time
		if err := row.Scan(&id, &phone, &nick, &ent, &at); err != nil {
			return x, err
		}
		x.ID = ids.Format(ids.User, id)
		masked := auth.MaskPhone(phone)
		switch {
		case ent != nil:
			x.Title = *ent
		case nick != nil:
			x.Title = *nick
		default:
			x.Title = masked
		}
		x.Sub = masked + " · " + x.ID
		x.At = &at
		return x, nil
	}, arg)
}

const searchListingSQL = `SELECT l.id, l.short_code, l.model_code, COALESCE(a.name, ''), l.created_at
	FROM listings l LEFT JOIN assets a ON a.id = l.asset_id WHERE `

func (s *searcher) listings(cond string, arg any) error {
	return s.query("listing", searchListingSQL+cond+` ORDER BY l.id DESC`, func(row interface{ Scan(...any) error }) (searchHit, error) {
		var x searchHit
		var id int64
		var short, model, name string
		var at time.Time
		if err := row.Scan(&id, &short, &model, &name, &at); err != nil {
			return x, err
		}
		x.ID = ids.Format(ids.Listing, id)
		x.Title = model + "@" + short
		x.Sub = name
		x.At = &at
		return x, nil
	}, arg)
}

// simple：查一张表的「编号 + 说明 + 时间」，id 列按 kind 格式化（kind 为空时直接用文本编号）
func (s *searcher) simple(typ, sql string, kind ids.Kind, title string, arg any) error {
	return s.query(typ, sql, func(row interface{ Scan(...any) error }) (searchHit, error) {
		var x searchHit
		var id int64
		var no, sub string
		var at time.Time
		if err := row.Scan(&id, &no, &sub, &at); err != nil {
			return x, err
		}
		if kind != "" {
			x.ID = ids.Format(kind, id)
		} else {
			x.ID = no
		}
		if no == "" {
			no = x.ID
		}
		x.Title = title + " " + no
		x.Sub = sub
		x.At = &at
		return x, nil
	}, arg)
}

// 各表按主键或业务编号查；sub 只放认单用的少量信息（不含个人姓名、手机号明文）
var searchTables = map[string]struct {
	title string
	kind  ids.Kind // 抽屉认的编号；空 = 用业务编号（充值订单）
	idSQL string   // WHERE 主键 = $1
	noSQL string   // WHERE 业务编号 = $1
}{
	"kyc":                {"实名申请", ids.IdentityVerify, `SELECT v.id, CASE v.kind WHEN 2 THEN '企业' ELSE '个人' END, '', v.created_at FROM identity_verifications v WHERE v.id = $1`, ""},
	"review":             {"上架审核", ids.ListingReview, `SELECT r.id, l.model_code || '@' || l.short_code, '', r.created_at FROM listing_reviews r JOIN listings l ON l.id = r.listing_id WHERE r.id = $1`, ""},
	"recharge_order":     {"充值订单", "", `SELECT o.id, o.order_no, '', o.created_at FROM recharge_orders o WHERE o.id = $1`, `SELECT o.id, o.order_no, '', o.created_at FROM recharge_orders o WHERE o.order_no = $1`},
	"refund":             {"退款", ids.RechargeRefund, `SELECT f.id, f.refund_no, o.order_no, f.created_at FROM recharge_refunds f JOIN recharge_orders o ON o.id = f.order_id WHERE f.id = $1`, `SELECT f.id, f.refund_no, o.order_no, f.created_at FROM recharge_refunds f JOIN recharge_orders o ON o.id = f.order_id WHERE f.refund_no = $1`},
	"settlement_request": {"结算申请", ids.SettlementRequest, `SELECT x.id, x.request_no, '', x.created_at FROM settlement_requests x WHERE x.id = $1`, `SELECT x.id, x.request_no, '', x.created_at FROM settlement_requests x WHERE x.request_no = $1`},
	"statement":          {"对账单", ids.Statement, `SELECT x.id, x.statement_no, to_char(x.period_start AT TIME ZONE 'Asia/Shanghai', 'YYYY-MM'), x.created_at FROM statements x WHERE x.id = $1`, `SELECT x.id, x.statement_no, to_char(x.period_start AT TIME ZONE 'Asia/Shanghai', 'YYYY-MM'), x.created_at FROM statements x WHERE x.statement_no = $1`},
	"dispute":            {"争议", ids.Dispute, `SELECT x.id, x.dispute_no, '', x.created_at FROM disputes x WHERE x.id = $1`, `SELECT x.id, x.dispute_no, '', x.created_at FROM disputes x WHERE x.dispute_no = $1`},
	"risk_event":         {"风控事件", ids.RiskEvent, `SELECT x.id, '', '', x.created_at FROM risk_events x WHERE x.id = $1`, ""},
	"content_hit":        {"内容安全命中", ids.ContentHit, `SELECT x.id, x.model_code, x.request_id, x.created_at FROM content_hits x WHERE x.id = $1`, ""},
	"case":               {"违约认定", ids.SellerCase, `SELECT x.id, l.model_code || '@' || l.short_code, '', x.created_at FROM seller_cases x JOIN listings l ON l.id = x.listing_id WHERE x.id = $1`, ""},
	"trust_appeal":       {"申诉", ids.TrustAppeal, `SELECT x.id, x.appeal_no, '', x.created_at FROM trust_appeals x WHERE x.id = $1`, `SELECT x.id, x.appeal_no, '', x.created_at FROM trust_appeals x WHERE x.appeal_no = $1`},
	"supplier_app":       {"供应商入驻", ids.SupplierApp, `SELECT x.id, x.app_no, '', x.created_at FROM supplier_applications x WHERE x.id = $1`, `SELECT x.id, x.app_no, '', x.created_at FROM supplier_applications x WHERE x.app_no = $1`},
}

var searchNoTypes = map[string]string{"RC": "recharge_order", "RF": "refund", "SR": "settlement_request", "ST": "statement", "DS": "dispute", "TA": "trust_appeal", "SA": "supplier_app"}

func (s *searcher) byID(typ string, id int64) error {
	switch typ {
	case "user":
		return s.users(`u.id = $1`, id)
	case "listing":
		return s.listings(`l.id = $1`, id)
	}
	t, ok := searchTables[typ]
	if !ok {
		return nil
	}
	return s.simple(typ, t.idSQL, t.kind, t.title, id)
}

func (s *searcher) byNo(prefix, no string) error {
	typ := searchNoTypes[prefix]
	t, ok := searchTables[typ]
	if !ok || t.noSQL == "" {
		return nil
	}
	return s.simple(typ, t.noSQL, t.kind, t.title, no)
}

// requests：请求 ID 查调用记录（买家可见的请求 ID 或某次尝试的 call id）与内容安全命中
func (s *searcher) requests(q string) error {
	if err := s.query("request", `SELECT COALESCE(u.base_request_id, u.litellm_call_id), u.model_code, u.request_time
		FROM usage_records u WHERE u.base_request_id = $1 OR u.litellm_call_id = $1 ORDER BY u.request_time DESC`, func(row interface{ Scan(...any) error }) (searchHit, error) {
		var x searchHit
		var rid, model string
		var at time.Time
		if err := row.Scan(&rid, &model, &at); err != nil {
			return x, err
		}
		x.ID, x.Title, x.Sub, x.At = rid, "调用记录 "+rid, model, &at
		return x, nil
	}, q); err != nil {
		return err
	}
	return s.simple("content_hit", `SELECT x.id, x.model_code, x.request_id, x.created_at FROM content_hits x WHERE x.request_id = $1 ORDER BY x.id DESC`, ids.ContentHit, "内容安全命中", q)
}
