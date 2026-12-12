package account

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/platform/signing"
)

// 运营主体公示、协议正文占位渲染、敏感个人信息单独同意记录。
//
//	GET  /api/agreements/operator                 运营主体（页脚、协议、对账单与账单抬头、开票方展示用；公开）
//	POST /api/console/account/sensitive-consents  实名页、收款账户页弹窗同意后记一行（个人信息保护法第 28、29 条）

// placeholderRe 匹配 {{operator.name}}、{{clause.tax_reporting}} 这类占位。
var placeholderRe = regexp.MustCompile(`\{\{\s*(operator|clause)\.([a-z_][a-z0-9_]*)\s*\}\}`)

// operatorUnknown 是运营主体某项（快照与当前设置都）未填时，正文里独立出现的占位渲染成的文字（不再出现「（待填）」）。
const operatorUnknown = "（以平台公示为准）"

// labeledOperatorRe 匹配「统一社会信用代码：{{operator.uscc}}；」这类「标签：占位」段（含其后的分隔符）；该项为空时整段省略。
var labeledOperatorRe = regexp.MustCompile(`[\p{Han}A-Za-z]{2,12}[：:]\s*\{\{\s*operator\.([a-z_][a-z0-9_]*)\s*\}\}\s*[；;，,、]?`)

// RenderAgreement 把协议正文里的 {{operator.*}}、{{clause.*}} 换成运营主体与补充条款（条款文案里的 {{operator.*}} 再换一次）。
// 未知的占位保持原样（便于运营发现漏配）。运营主体某项为空时：「标签：占位」段整段省略（如「住所：{{operator.address}}；」），
// 独立出现的占位写「（以平台公示为准）」；不再渲染「（待填）」。
func RenderAgreement(body string, op settings.OperatorEntity, clauses map[string]string) string {
	fields := map[string]string{"name": op.Name, "uscc": op.USCC, "address": op.Address, "phone": op.Phone, "email": op.Email}
	opField := func(k string) (string, bool) {
		v, ok := fields[k]
		if ok && v == "" {
			v = operatorUnknown
		}
		return v, ok
	}
	dropEmpty := func(s string) string {
		removed := false
		s = labeledOperatorRe.ReplaceAllStringFunc(s, func(m string) string {
			k := labeledOperatorRe.FindStringSubmatch(m)[1]
			if v, ok := fields[k]; ok && v == "" {
				removed = true
				return ""
			}
			return m
		})
		if removed {
			for _, r := range [][2]string{{"；）", "）"}, {"，）", "）"}, {"、）", "）"}, {"；)", ")"}, {"（）", ""}, {"()", ""}} {
				s = strings.ReplaceAll(s, r[0], r[1])
			}
		}
		return s
	}
	var repl func(s string, depth int) string
	repl = func(s string, depth int) string {
		return placeholderRe.ReplaceAllStringFunc(dropEmpty(s), func(m string) string {
			g := placeholderRe.FindStringSubmatch(m)
			if g[1] == "operator" {
				if v, ok := opField(g[2]); ok {
					return v
				}
				return m
			}
			v, ok := clauses[g[2]]
			if !ok || depth > 0 {
				return m
			}
			return repl(v, depth+1)
		})
	}
	return repl(body, 0)
}

// withCurrentOperator 是协议正文的运营主体取值：登记快照里非空的项照旧冻结；快照里为空的项取当前系统设置
// （运营主体后补的统一社会信用代码、住所、联系方式，不用为此重新登记协议版本）。运营主体是经营者身份与联系方式的公示信息，
// 不是双方约定的条款；补充条款（clauses）是协议条款，仍只按快照渲染。
func withCurrentOperator(snap, cur settings.OperatorEntity) settings.OperatorEntity {
	pick := func(a, b string) string {
		if a != "" {
			return a
		}
		return b
	}
	return settings.OperatorEntity{Name: pick(snap.Name, cur.Name), USCC: pick(snap.USCC, cur.USCC), Address: pick(snap.Address, cur.Address),
		Phone: pick(snap.Phone, cur.Phone), Email: pick(snap.Email, cur.Email)}
}

// RequiredClauses 是各类协议正文必须引用的补充条款占位：
// 用户服务协议写 AI 生成内容标识条款；卖家协议、隐私政策写涉税信息报送告知（国务院令第 810 号）；
// 隐私政策另写内容安全告知（检查、受托方阿里云、命中加密留存 6 个月）。
// 条款文案在系统设置 agreement_clauses，正文只放占位；登记新版本（管理端、初始化导入）时校验。
var RequiredClauses = map[enum.AgreementKind][]string{
	enum.AgreementKind(enum.AgreementUserService): {"ai_content_label"},
	enum.AgreementKind(enum.AgreementSeller):      {"tax_reporting"},
	enum.AgreementKind(enum.AgreementPrivacy):     {"tax_reporting", "content_safety"}, // content_safety：内容安全告知
}

// MissingClauses 返回正文没有引用的必需条款占位（如 {{clause.tax_reporting}}）；都有时返回空。
func MissingClauses(kind enum.AgreementKind, body string) []string {
	have := map[string]bool{}
	for _, g := range placeholderRe.FindAllStringSubmatch(body, -1) {
		if g[1] == "clause" {
			have[g[2]] = true
		}
	}
	var out []string
	for _, c := range RequiredClauses[kind] {
		if !have[c] {
			out = append(out, "{{clause."+c+"}}")
		}
	}
	return out
}

// missingClausesErr 是登记协议版本时缺必需条款占位的 400。
func missingClausesErr(kind enum.AgreementKind, body string) error {
	if m := MissingClauses(kind, body); len(m) > 0 {
		return httpx.BadRequest(kind.Code() + " 正文缺少补充条款占位 " + strings.Join(m, "、") + "（AI 生成内容标识、涉税信息报送告知须写进协议）")
	}
	return nil
}

// renderParams 解析 agreement_render_params.params（{"operator": operator_entity, "clauses": agreement_clauses}）；
// 与 settings.Store.Operator 一样去空白。全称为空时不在这里补默认全称：调用方先用 withCurrentOperator 取当前设置，
// 仍为空再用默认全称。
func renderParams(b []byte) (settings.OperatorEntity, map[string]string) {
	var p struct {
		Operator settings.OperatorEntity `json:"operator"`
		Clauses  map[string]string       `json:"clauses"`
	}
	_ = json.Unmarshal(b, &p)
	op := p.Operator
	op.Name, op.USCC, op.Address = strings.TrimSpace(op.Name), strings.TrimSpace(op.USCC), strings.TrimSpace(op.Address)
	op.Phone, op.Email = strings.TrimSpace(op.Phone), strings.TrimSpace(op.Email)
	if p.Clauses == nil {
		p.Clauses = map[string]string{}
	}
	return op, p.Clauses
}

// GET /api/agreements/operator：{"name","uscc","address","phone","email","site":{…},"offline_payee":{…}|null}，未填的项为空串。
// site 是站点信息（ICP、公安备案号、增值电信许可证号、亮照链接、投诉方式、规则中心；页脚运行时读，后台改了不用重新构建）。
// offline_payee 是平台对公收款账户（公开在计费细则与对公转账说明里；未配置为 null）。
func (h *handlers) operatorInfo(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "public, max-age=60")
	httpx.OK(w, struct {
		settings.OperatorEntity
		Site         settings.SiteInfo      `json:"site"`
		OfflinePayee *settings.OfflinePayee `json:"offline_payee"`
	}{h.d.Settings.Operator(r.Context()), h.d.Settings.Site(r.Context()), h.d.Settings.Payee(r.Context())})
	return nil
}

// 敏感个人信息单独同意的场景（定义在 platform/signing，kyc、settlement 提交时校验）。
const (
	ConsentSceneKYC    = signing.ConsentSceneKYC    // 实名认证（身份证件号码、证件影像、法定代表人证件）
	ConsentScenePayout = signing.ConsentScenePayout // 收款账户（银行账号）
)

type sensitiveConsentReq struct {
	Scene   string `json:"scene"`   // kyc / payout
	Version string `json:"version"` // 弹窗同意文本的版本（前端常量）
}

// POST /api/console/account/sensitive-consents：记一条单独同意（场景、文本版本、时间、IP、UA），返回 {"id","consented_at"}。
// 前端在提交前弹窗，用户点「同意」后先调本接口再提交；实名、收款账户提交接口在服务端校验这条记录
// （signing.RequireSensitiveConsent：未撤回、当前版本、30 分钟内），没有就返回 403 sensitive_consent_required。
// version 必须是服务端当前版本（signing.ConsentVersions）：页面缓存了旧文案的返回 409，提示刷新后重新阅读，
// 免得记下一条旧版本的同意、提交时又被拒而反复弹窗。
func (h *handlers) createSensitiveConsent(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	var req sensitiveConsentReq
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	var scene int16
	switch strings.TrimSpace(req.Scene) {
	case "kyc":
		scene = ConsentSceneKYC
	case "payout":
		scene = ConsentScenePayout
	default:
		return httpx.BadRequest("scene 取 kyc 或 payout")
	}
	ver, err := ParseSummaryVersion(req.Version)
	if err != nil || ver == nil {
		return httpx.BadRequest("version 必填：1–32 位，只含字母、数字、点、下划线、横线")
	}
	if *ver != signing.ConsentVersions[scene] {
		return httpx.Conflict("同意文本已更新，请刷新页面后重新阅读并同意")
	}
	ctx := r.Context()
	now := h.now()
	ip, ua := RequestIPUA(ctx)
	id := ids.New()
	if _, err := h.d.DB.Exec(ctx, `INSERT INTO sensitive_pi_consents (id, user_id, scene, version, consented_at, ip, user_agent)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, uid, scene, *ver, now, ip, ua); err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"id": ids.Format(ids.Consent, id), "consented_at": now})
	return nil
}
