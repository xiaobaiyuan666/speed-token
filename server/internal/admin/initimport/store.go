package initimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/account"
	"speedtoken/server/internal/catalog"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/formal"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/storage"
	"speedtoken/server/internal/pricing"
)

func pricingValidate(rate, min int64) error { return pricing.ValidatePlatformRule(rate, min) }

// errMsg 取错误的中文说明（httpx.Error 只取 Message）。
func errMsg(err error) string {
	var he *httpx.Error
	if errors.As(err, &he) {
		return he.Message
	}
	return err.Error()
}

// CheckDB 做依赖数据库的校验：与库里已有的模型名或别名、端点（主机 + 协议）、协议版本、披露版本重复；
// 端点引用的模型既不在本批也不在目录里；平台默认费率的生效时间不晚于已生效的最新一条。发起与复核通过时各查一次。
func CheckDB(ctx context.Context, q db.Querier, p *Plan, now time.Time) error {
	var bad Problems
	add := func(format string, a ...any) { bad = append(bad, fmt.Sprintf(format, a...)) }

	var names []string
	inBatch := map[string]bool{}
	for _, m := range p.Models {
		names = append(names, m.Code)
		names = append(names, m.Aliases...)
		inBatch[m.Code] = true
	}
	taken, err := catalog.TakenModelNames(ctx, q, names)
	if err != nil {
		return err
	}
	for _, n := range taken {
		add("模型名或别名 %q 已在模型目录里（导入只新增，不覆盖已有模型；要改请在管理端「模型目录」编辑）", n)
	}

	var refs []string
	for _, e := range p.Endpoints {
		ok, err := catalog.EndpointExists(ctx, q, e.Host, e.Protocol)
		if err != nil {
			return err
		}
		if ok {
			add("官方端点 %s（%s）已存在", e.Host, enum.Protocol(e.Protocol).Code())
		}
		for _, c := range e.ModelCodes {
			if !inBatch[c] {
				refs = append(refs, c)
			}
		}
	}
	unknown, err := catalog.UnknownModels(ctx, q, dedup(refs))
	if err != nil {
		return err
	}
	if len(unknown) > 0 {
		add("官方端点引用的模型既不在本批、也不在模型目录里：%s", strings.Join(unknown, "、"))
	}

	if f := p.Fee; f != nil {
		from := now
		if f.From != nil && f.From.After(now) {
			from = *f.From
		}
		var later bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM service_fee_rules WHERE scope = $1 AND scope_id = 0 AND status = $2 AND effective_from >= $3)`,
			enum.FeeScopePlatform, enum.ApprovalApproved, from).Scan(&later); err != nil {
			return err
		}
		if later {
			add("已有更晚生效的平台默认费率，导入的费率不能插到它前面（调整 effective_from，或在管理端「费率与限价」走正常流程）")
		}
	}

	for _, a := range p.Agreements {
		var ok bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agreements WHERE kind = $1 AND version = $2)`, int16(a.Kind), a.Version).Scan(&ok); err != nil {
			return err
		}
		if ok {
			add("协议 %s 的版本 %s 已存在", a.Code, a.Version)
		}
	}
	for _, d := range p.Disclosures {
		var ok bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM disclosure_versions WHERE code = $1 AND version = $2)`, d.Code, d.Version).Scan(&ok); err != nil {
			return err
		}
		if ok {
			add("披露文案 %s 的版本 %s 已存在", d.Code, d.Version)
		}
	}
	if len(bad) > 0 {
		return bad
	}
	return nil
}

func dedup(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// ErrPendingExists 表示已有一批待复核的导入。
var ErrPendingExists = errors.New("已有一批待复核的数据导入，请先复核通过或驳回后再发起导入")

// SubmitInput 是发起导入的输入（`speedtoken import-init`）。
type SubmitInput struct {
	SourceName  string
	Raw         []byte // 文件原文（算摘要）
	File        *File  // Parse 的结果（content_file 已内联）
	RequestedBy string // 发起人后台账号名（必须是在用账号；复核人必须是另一位超管）
	Options     Options
}

// Submitted 是发起结果。
type Submitted struct {
	ID      int64
	Ref     string
	Digest  string
	Summary Summary
}

// Validate 只做校验（Build + CheckDB），不写库：`import-init --dry-run`。
func Validate(ctx context.Context, q db.Querier, f *File, opt Options) (*Plan, error) {
	p, err := Build(f, opt)
	if err != nil {
		return nil, err
	}
	if err := CheckDB(ctx, q, p, opt.Now); err != nil {
		return nil, err
	}
	return p, nil
}

// Submit 校验并写一张待复核单。审计操作人记为系统（after.via = "cli"），after.requested_by 是发起人。
func Submit(ctx context.Context, b db.Beginner, in SubmitInput) (*Submitted, error) {
	if in.Options.Now.IsZero() {
		in.Options.Now = time.Now().UTC()
	}
	out := &Submitted{Digest: Digest(in.Raw)}
	err := db.InTx(ctx, b, func(tx pgx.Tx) error {
		var staffID int64
		var status int16
		err := tx.QueryRow(ctx, `SELECT id, status FROM staff WHERE username = $1`, strings.ToLower(strings.TrimSpace(in.RequestedBy))).Scan(&staffID, &status)
		if db.IsNoRows(err) {
			return fmt.Errorf("发起人 %q 不是后台账号（先用 admin-create 或管理端建好账号）", in.RequestedBy)
		}
		if err != nil {
			return err
		}
		if status != enum.StaffActive {
			return fmt.Errorf("发起人 %q 已停用", in.RequestedBy)
		}
		p, err := Validate(ctx, tx, in.File, in.Options)
		if err != nil {
			return err
		}
		out.Summary = p.Summary()
		payload, err := json.Marshal(in.File)
		if err != nil {
			return err
		}
		out.ID = ids.New()
		out.Ref = ids.Format(ids.InitImport, out.ID)
		_, err = tx.Exec(ctx, `INSERT INTO init_import_requests (id, source_name, digest, payload, summary, note, status, requested_by, requested_at)
			VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), $7, $8, $9)`,
			out.ID, in.SourceName, out.Digest, payload, out.Summary, strings.TrimSpace(in.File.Note), enum.ApprovalPending, staffID, in.Options.Now)
		if db.IsUniqueViolation(err, "init_import_requests_pending_uq") {
			return ErrPendingExists
		}
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorSystem, Action: "init_import.request", ObjectType: "init_import",
			ObjectID: out.Ref, After: map[string]any{"via": "cli", "requested_by": ids.Format(ids.Staff, staffID),
				"source_name": in.SourceName, "digest": out.Digest, "summary": out.Summary, "example": in.File.Example}})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Request 是一张待复核单。
type Request struct {
	ID            int64
	SourceName    string
	Digest        string
	Payload       json.RawMessage
	Summary       Summary
	Note          *string
	Status        int16
	RequestedBy   int64
	RequestedAt   time.Time
	ReviewedBy    *int64
	ReviewedAt    *time.Time
	ReviewOpinion *string
	Result        json.RawMessage
}

// Cols 是 init_import_requests 的查询列（与 Scan 对应）。
const Cols = `id, source_name, digest, payload, summary, note, status, requested_by, requested_at, reviewed_by, reviewed_at, review_opinion, result`

// Scan 读一行。
func Scan(row pgx.Row) (*Request, error) {
	var r Request
	var summary []byte
	if err := row.Scan(&r.ID, &r.SourceName, &r.Digest, &r.Payload, &summary, &r.Note, &r.Status, &r.RequestedBy, &r.RequestedAt,
		&r.ReviewedBy, &r.ReviewedAt, &r.ReviewOpinion, &r.Result); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(summary, &r.Summary); err != nil {
		return nil, err
	}
	return &r, nil
}

// Result 是通过后写入的各业务行。
type Result struct {
	Models      []string `json:"models"`
	Endpoints   []string `json:"endpoints"`
	FeeRule     string   `json:"fee_rule,omitempty"`
	Agreements  []string `json:"agreements"`
	Disclosures []string `json:"disclosures"`
}

// ReviewInput 是复核动作。
type ReviewInput struct {
	ID           int64
	ReviewerID   int64 // 超管（路由已限定角色）
	Approve      bool
	Opinion      string
	Storage      storage.Store // 协议正文写对象存储
	AllowExample bool          // 只在开发环境为真
	Now          time.Time
	Via          string // 非空时写进复核审计 after.via（服务器命令行为 "cli"）
}

// Review 复核一张待复核单：复核人不能是发起人；通过时重新解析、校验（库里可能已有变化），在同一事务里写入全部内容，
// 有任何冲突整批不写、单子保持待复核（复核人可以驳回后让运营改文件重新发起）。
func Review(ctx context.Context, b db.Beginner, in ReviewInput) (*Request, error) {
	var out *Request
	err := db.InTx(ctx, b, func(tx pgx.Tx) error {
		cur, err := Scan(tx.QueryRow(ctx, `SELECT `+Cols+` FROM init_import_requests WHERE id = $1 FOR UPDATE`, in.ID))
		if db.IsNoRows(err) {
			return httpx.NotFound("导入单不存在")
		}
		if err != nil {
			return err
		}
		if cur.Status != enum.ApprovalPending {
			return httpx.Conflict("该导入单已复核")
		}
		if cur.RequestedBy == in.ReviewerID {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "复核人不能是发起人"), "init_import.review", "init_import", ids.Format(ids.InitImport, in.ID)); err != nil {
				return err
			}
		}
		ref := ids.Format(ids.InitImport, in.ID)
		if !in.Approve {
			if _, err := tx.Exec(ctx, `UPDATE init_import_requests SET status = $2, reviewed_by = $3, reviewed_at = $4, review_opinion = $5 WHERE id = $1`,
				in.ID, enum.ApprovalRejected, in.ReviewerID, in.Now, in.Opinion); err != nil {
				return err
			}
			if out, err = Scan(tx.QueryRow(ctx, `SELECT `+Cols+` FROM init_import_requests WHERE id = $1`, in.ID)); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "init_import.reject", ObjectType: "init_import", ObjectID: ref,
				After: withVia(map[string]any{"opinion": in.Opinion, "requested_by": ids.Format(ids.Staff, cur.RequestedBy)}, in.Via)})
		}

		var f File
		if err := json.Unmarshal(cur.Payload, &f); err != nil {
			return fmt.Errorf("init_import %s: payload: %w", ref, err)
		}
		p, err := Build(&f, Options{AllowExample: in.AllowExample, Now: in.Now})
		if err != nil {
			return httpx.Conflict(errMsg(err))
		}
		if err := CheckDB(ctx, tx, p, in.Now); err != nil {
			var pr Problems
			if errors.As(err, &pr) {
				return httpx.Conflict(pr.Error())
			}
			return err
		}
		res, err := apply(ctx, tx, p, ref, cur.RequestedBy, in)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE init_import_requests SET status = $2, reviewed_by = $3, reviewed_at = $4, review_opinion = NULLIF($5, ''), result = $6
			WHERE id = $1`, in.ID, enum.ApprovalApproved, in.ReviewerID, in.Now, in.Opinion, res); err != nil {
			return err
		}
		if out, err = Scan(tx.QueryRow(ctx, `SELECT `+Cols+` FROM init_import_requests WHERE id = $1`, in.ID)); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "init_import.approve", ObjectType: "init_import", ObjectID: ref,
			After: withVia(map[string]any{"opinion": in.Opinion, "requested_by": ids.Format(ids.Staff, cur.RequestedBy), "digest": cur.Digest,
				"summary": p.Summary(), "result": res}, in.Via)})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func withVia(m map[string]any, via string) map[string]any {
	if via != "" {
		m["via"] = via
	}
	return m
}

// ApproveInput 是在服务器上直接复核通过（`speedtoken import-init --approve <单号> --by <账号名>`）的输入。
type ApproveInput struct {
	Ref          string // 导入单号 imp_…
	By           string // 复核人后台账号名：必须是在用的超管
	Opinion      string
	Storage      storage.Store // 协议正文写对象存储（与 api 进程同一份存储）
	AllowExample bool          // 只在开发环境为真
	Now          time.Time
}

// ApproveCLI 走与管理端「通过」完全相同的复核逻辑（Review）：复核人按账号名找到、须是在用的超管；
// 复核人就是发起人时按单管理员模式开关放行或拒绝（approval.Self）。各条审计的操作人记为该超管（不是系统），
// init_import.approve 的 after.via = "cli"。
func ApproveCLI(ctx context.Context, b db.Beginner, q db.Querier, in ApproveInput) (*Request, error) {
	id, err := ids.Parse(ids.InitImport, strings.TrimSpace(in.Ref))
	if err != nil {
		return nil, fmt.Errorf("导入单号 %q 格式不对（形如 imp_…）", in.Ref)
	}
	var staffID int64
	var status, role int16
	err = q.QueryRow(ctx, `SELECT id, status, role FROM staff WHERE username = $1`, strings.ToLower(strings.TrimSpace(in.By))).Scan(&staffID, &status, &role)
	if db.IsNoRows(err) {
		return nil, fmt.Errorf("复核人 %q 不是后台账号", in.By)
	}
	if err != nil {
		return nil, err
	}
	if status != enum.StaffActive {
		return nil, fmt.Errorf("复核人 %q 已停用", in.By)
	}
	if role != enum.RoleSuper {
		return nil, fmt.Errorf("复核人 %q 不是超管：数据导入只能由超管复核", in.By)
	}
	if in.Now.IsZero() {
		in.Now = time.Now().UTC()
	}
	ctx = auth.WithStaff(ctx, &auth.Session{Realm: "staff", SubjectID: staffID, Role: role})
	return Review(ctx, b, ReviewInput{ID: id, ReviewerID: staffID, Approve: true, Opinion: in.Opinion, Storage: in.Storage,
		AllowExample: in.AllowExample, Now: in.Now, Via: "cli"})
}

// apply 按各业务接口同一套规则写入（审计操作人是复核人，after 带 init_import 单号）。
func apply(ctx context.Context, tx pgx.Tx, p *Plan, ref string, requestedBy int64, in ReviewInput) (*Result, error) {
	res := &Result{Models: []string{}, Endpoints: []string{}, Agreements: []string{}, Disclosures: []string{}}
	for _, m := range p.Models {
		if err := catalog.InsertModel(ctx, tx, m.Model); err != nil {
			return nil, err
		}
		got, err := catalog.Get(ctx, tx, m.Code)
		if err != nil {
			return nil, err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "catalog.model_create", ObjectType: "model", ObjectID: m.Code,
			After: map[string]any{"model": catalog.ModelSnapshot(got), "init_import": ref}}); err != nil {
			return nil, err
		}
		res.Models = append(res.Models, m.Code)
	}
	if len(p.Models) > 0 {
		// 导入的模型名或别名对上的「待收录模型」标为已加入目录（与管理端建模型同一规则）
		if err := catalog.CloseAddedGaps(ctx, tx, in.Now); err != nil {
			return nil, err
		}
	}
	for _, e := range p.Endpoints {
		id, err := catalog.InsertReviewedEndpoint(ctx, tx, e, requestedBy, in.ReviewerID, "", in.Now) // 复核意见留空：导入单号只记审计 after.init_import
		if err != nil {
			return nil, err
		}
		eref := ids.Format(ids.Endpoint, id)
		if err := audit.Write(ctx, tx, audit.Entry{Action: "catalog.endpoint_review", ObjectType: "official_endpoint", ObjectID: eref,
			After: map[string]any{"decision": "approve", "action": catalog.PendingCreate, "requested_by": ids.Format(ids.Staff, requestedBy),
				"result": catalog.EndpointSnapshot(e), "init_import": ref}}); err != nil {
			return nil, err
		}
		res.Endpoints = append(res.Endpoints, eref)
	}
	if f := p.Fee; f != nil {
		from := in.Now
		if f.From != nil {
			from = *f.From
		}
		id, err := pricing.InsertApprovedPlatformRule(ctx, tx, f.RatePPM, f.MinRatePPM, from, requestedBy, in.ReviewerID, formal.Clean(f.Note), "", in.Now)
		if err != nil {
			return nil, err
		}
		res.FeeRule = ids.Format(ids.FeeRule, id)
		if err := audit.Write(ctx, tx, audit.Entry{Action: "fee_rule.approve", ObjectType: "service_fee_rule", ObjectID: res.FeeRule,
			After: map[string]any{"scope": "platform", "rate_ppm": f.RatePPM, "min_rate_ppm": f.MinRatePPM, "init_import": ref,
				"created_by": ids.Format(ids.Staff, requestedBy)}}); err != nil {
			return nil, err
		}
	}
	for _, a := range p.Agreements {
		from := in.Now
		if a.From != nil && a.From.After(in.Now) {
			from = *a.From
		}
		id, key, err := account.InsertAgreement(ctx, in.Storage, tx, a.Kind, a.Version, a.Content, from, requestedBy, in.Now)
		if err != nil {
			return nil, err
		}
		aref := ids.Format(ids.Agreement, id)
		if err := audit.Write(ctx, tx, audit.Entry{Action: "agreement.create", ObjectType: "agreement", ObjectID: aref,
			After: map[string]any{"kind": a.Code, "version": a.Version, "content_key": key, "effective_from": from, "init_import": ref}}); err != nil {
			return nil, err
		}
		res.Agreements = append(res.Agreements, aref)
	}
	for _, d := range p.Disclosures {
		from := in.Now
		if d.From != nil && d.From.After(in.Now) {
			from = *d.From
		}
		id := ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO disclosure_versions (id, code, version, content, effective_from, created_by) VALUES ($1, $2, $3, $4, $5, $6)`,
			id, d.Code, d.Version, d.Content, from, requestedBy); err != nil {
			if db.IsUniqueViolation(err, "") {
				return nil, httpx.Conflict("披露文案 " + d.Code + " 的版本 " + d.Version + " 已存在")
			}
			return nil, err
		}
		dref := ids.Format(ids.Disclosure, id)
		if err := audit.Write(ctx, tx, audit.Entry{Action: "disclosure.create", ObjectType: "disclosure", ObjectID: dref,
			After: map[string]any{"code": d.Code, "version": d.Version, "effective_from": from, "init_import": ref}}); err != nil {
			return nil, err
		}
		res.Disclosures = append(res.Disclosures, dref)
	}
	return res, nil
}
