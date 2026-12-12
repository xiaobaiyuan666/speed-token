package admin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"speedtoken/server/internal/admin/initimport"
	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/storage"
)

func withStorage(t *testing.T) func(*app.Deps) {
	return func(d *app.Deps) {
		st, err := storage.NewLocalDir(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		d.Storage = st
	}
}

// realImport 是一份「正式数据」形状的导入文件（不带示例标记）。
func realImport(tag string) string {
	return `{
	"price_unit": "CNY_PER_1M_TOKENS",
	"note": "首批目录 ` + tag + `",
	"models": [{"model_code": "qwen-max-` + tag + `", "aliases": ["qwen-max-latest-` + tag + `"], "display_name": "通义千问 Max", "vendor": "阿里云",
		"origin": "domestic", "ref_price_in": "2.4", "ref_price_out": "9.6", "ref_source": "https://help.aliyun.com/model-studio/models",
		"ref_date": "2026-11-01", "count_method": "tokenizer", "tokenizer": "qwen"}],
	"endpoints": [{"vendor": "阿里云", "host": "dashscope-` + tag + `.aliyuncs.com", "protocol": "openai",
		"api_base": "https://dashscope-` + tag + `.aliyuncs.com/compatible-mode/v1", "model_codes": ["qwen-max-` + tag + `"]}],
	"platform_fee": {"rate_percent": "7.5", "min_rate_percent": "3", "note": "首期"},
	"agreements": [{"kind": "user_service", "version": "2026.11-` + tag + `", "content": "# 用户服务协议\n\n正式文本。\n\n{{clause.ai_content_label}}"},
		{"kind": "privacy", "version": "2026.11-` + tag + `", "content": "# 隐私政策\n\n正式文本。\n\n{{clause.tax_reporting}}\n\n{{clause.content_safety}}"}],
	"disclosures": [{"code": "relay_privacy", "version": "2026.11-` + tag + `", "content": "来源为「中转」的挂牌，请求内容会经过卖家的中转站及其上游。"}]
}`
}

func (e *testEnv) submitImport(raw, by string) (*initimport.Submitted, error) {
	e.t.Helper()
	f, err := initimport.Parse([]byte(raw), e.t.TempDir())
	if err != nil {
		e.t.Fatal(err)
	}
	return initimport.Submit(context.Background(), e.pool, initimport.SubmitInput{SourceName: "init.json", Raw: []byte(raw), File: f, RequestedBy: by,
		Options: initimport.Options{Now: e.clock.Now()}})
}

func TestInitImportFlow(t *testing.T) {
	e := newEnv(t, withStorage(t))
	ops := e.mkStaff(enum.RoleOperator, true)
	opsc := e.login(ops)
	sup, supc := e.as(enum.RoleSuper)
	raw := realImport(e.tag)

	// 发起人必须是在用后台账号
	if _, err := e.submitImport(raw, "nobody"+e.tag); err == nil || !strings.Contains(err.Error(), "不是后台账号") {
		t.Fatalf("unknown requester: %v", err)
	}
	sub, err := e.submitImport(raw, ops.Username)
	if err != nil {
		t.Fatal(err)
	}
	if sub.Summary != (initimport.Summary{Models: 1, Endpoints: 1, PlatformFee: true, Agreements: 2, Disclosures: 1}) || len(sub.Digest) != 64 {
		t.Fatalf("submitted %+v", sub)
	}
	// 发起不写业务表；审计操作人是系统、via=cli
	if n := e.count(`SELECT count(*) FROM models_catalog WHERE model_code = $1`, "qwen-max-"+e.tag); n != 0 {
		t.Fatal("submit must not write catalog")
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'init_import.request' AND object_id = $1 AND actor_type = 3
		AND after->>'via' = 'cli' AND after->>'requested_by' = $2`, sub.Ref, ops.Ref); n != 1 {
		t.Fatalf("request audit %d", n)
	}
	// 同一时间只能有一批待复核
	if _, err := e.submitImport(realImport(e.tag+"b"), ops.Username); !errors.Is(err, initimport.ErrPendingExists) {
		t.Fatalf("second pending: %v", err)
	}

	// 运营能看、不能复核
	var list struct {
		Items []initImportDTO `json:"items"`
		Total int64           `json:"total"`
	}
	opsc.expect("GET", "/api/admin/init-imports?status=pending", nil, 200).decode(t, &list)
	if list.Total != 1 || list.Items[0].ID != sub.Ref || list.Items[0].Payload != nil || list.Items[0].RequestedByName == nil {
		t.Fatalf("list %+v", list)
	}
	var detail initImportDTO
	opsc.expect("GET", "/api/admin/init-imports/"+sub.Ref, nil, 200).decode(t, &detail)
	if !strings.Contains(string(detail.Payload), "qwen-max-"+e.tag) || detail.Digest != sub.Digest {
		t.Fatalf("detail %+v", detail)
	}
	opsc.expect("POST", "/api/admin/init-imports/"+sub.Ref+"/review", map[string]any{"approve": true}, 403)
	// 驳回必须写意见
	supc.expect("POST", "/api/admin/init-imports/"+sub.Ref+"/review", map[string]any{"approve": false}, 400)

	var done initImportDTO
	supc.expect("POST", "/api/admin/init-imports/"+sub.Ref+"/review", map[string]any{"approve": true, "opinion": "已核对官网价格与法务定稿"}, 200).decode(t, &done)
	if done.Status != enum.ApprovalStatus(enum.ApprovalApproved) || done.ReviewedBy == nil || *done.ReviewedBy != sup.Ref {
		t.Fatalf("approved %+v", done)
	}
	var res initimport.Result
	if err := json.Unmarshal(done.Result, &res); err != nil || len(res.Models) != 1 || len(res.Endpoints) != 1 || res.FeeRule == "" ||
		len(res.Agreements) != 2 || len(res.Disclosures) != 1 {
		t.Fatalf("result %s %v", done.Result, err)
	}

	// 各业务表：与逐条复核的结果相同
	if n := e.count(`SELECT count(*) FROM models_catalog WHERE model_code = $1 AND status = $2 AND NOT meter_rebill
		AND ref_price_in = 2400000 AND ref_price_cache_read = 2400000 AND low_balance_threshold > 0 AND $3 = ANY (aliases)`,
		"qwen-max-"+e.tag, enum.CatalogEnabled, "qwen-max-latest-"+e.tag); n != 1 {
		t.Fatal("model not written")
	}
	if n := e.count(`SELECT count(*) FROM official_endpoints WHERE host = $1 AND status = $2 AND created_by = $3 AND reviewed_by = $4
		AND last_requested_by = $3 AND pending_action IS NULL`, "dashscope-"+e.tag+".aliyuncs.com", enum.EndpointEnabled, ops.ID, sup.ID); n != 1 {
		t.Fatal("endpoint not written as reviewed")
	}
	if n := e.count(`SELECT count(*) FROM service_fee_rules WHERE scope = 1 AND status = 2 AND rate_ppm = 75000 AND min_rate_ppm = 30000
		AND created_by = $1 AND reviewed_by = $2 AND effective_from <= now() AND effective_to IS NULL`, ops.ID, sup.ID); n != 1 {
		t.Fatal("fee rule not approved")
	}
	if n := e.count(`SELECT count(*) FROM agreements a JOIN files f ON f.key = a.content_key WHERE a.version = $1`, "2026.11-"+e.tag); n != 2 {
		t.Fatalf("agreements %d", n)
	}
	if n := e.count(`SELECT count(*) FROM disclosure_versions WHERE code = 'relay_privacy' AND version = $1 AND created_by = $2`, "2026.11-"+e.tag, ops.ID); n != 1 {
		t.Fatal("disclosure not written")
	}
	for _, action := range []string{"catalog.model_create", "catalog.endpoint_review", "fee_rule.approve", "agreement.create", "disclosure.create"} {
		if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = $1 AND actor_id = $2 AND after->>'init_import' = $3`, action, sup.ID, sub.Ref); n < 1 {
			t.Errorf("audit %s missing", action)
		}
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'init_import.approve' AND object_id = $1 AND actor_id = $2`, sub.Ref, sup.ID); n != 1 {
		t.Fatal("approve audit")
	}
	// 已复核的不能再复核
	supc.expect("POST", "/api/admin/init-imports/"+sub.Ref+"/review", map[string]any{"approve": true}, 409)

	// 再导入同一份：发起时就查出与库里重复
	_, err = e.submitImport(raw, ops.Username)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	for _, w := range []string{"已在模型目录里", "已存在", "协议 user_service 的版本"} {
		if !strings.Contains(msg, w) {
			t.Errorf("dup submit should mention %q: %v", w, err)
		}
	}
}

// 发起人是超管时，也不能复核自己发起的那批。
func TestInitImportSelfReview(t *testing.T) {
	e := newEnv(t, withStorage(t))
	sup, supc := e.as(enum.RoleSuper)
	sub, err := e.submitImport(realImport(e.tag), sup.Username)
	if err != nil {
		t.Fatal(err)
	}
	supc.expect("POST", "/api/admin/init-imports/"+sub.Ref+"/review", map[string]any{"approve": true}, 403)
	// 驳回也一样（发起人不能自己关单，交给另一位超管）
	supc.expect("POST", "/api/admin/init-imports/"+sub.Ref+"/review", map[string]any{"approve": false, "opinion": "撤回"}, 403)
	_, other := e.as(enum.RoleSuper)
	var x initImportDTO
	other.expect("POST", "/api/admin/init-imports/"+sub.Ref+"/review", map[string]any{"approve": false, "opinion": "价格出处不全"}, 200).decode(t, &x)
	if x.Status != enum.ApprovalStatus(enum.ApprovalRejected) || x.ReviewOpinion == nil {
		t.Fatalf("rejected %+v", x)
	}
	if n := e.count(`SELECT count(*) FROM models_catalog WHERE model_code = $1`, "qwen-max-"+e.tag); n != 0 {
		t.Fatal("rejected batch must not write")
	}
	// 驳回后可以重新发起
	if _, err := e.submitImport(realImport(e.tag), sup.Username); err != nil {
		t.Fatal(err)
	}
}

// 发起后库里有了冲突（别人在管理端建了同名模型）：复核通过整批不写、单子保持待复核。
func TestInitImportConflictAtReview(t *testing.T) {
	e := newEnv(t, withStorage(t))
	ops := e.mkStaff(enum.RoleOperator, true)
	_, supc := e.as(enum.RoleSuper)
	sub, err := e.submitImport(realImport(e.tag), ops.Username)
	if err != nil {
		t.Fatal(err)
	}
	e.exec(`INSERT INTO models_catalog (model_code, display_name, vendor, origin, ref_price_in, ref_price_out, ref_price_cache_read,
		ref_price_cache_write, count_method, low_balance_threshold, status)
		VALUES ($1, 'x', 'x', 1, 1000000, 1000000, 1000000, 1000000, 2, 0, 1)`, "qwen-max-"+e.tag)
	r := supc.do("POST", "/api/admin/init-imports/"+sub.Ref+"/review", map[string]any{"approve": true})
	if r.Status != 409 || !strings.Contains(string(r.Body), "已在模型目录里") {
		t.Fatalf("conflict %d %s", r.Status, r.Body)
	}
	if n := e.count(`SELECT count(*) FROM init_import_requests WHERE id = (SELECT max(id) FROM init_import_requests) AND status = 1`); n != 1 {
		t.Fatal("should stay pending")
	}
	if n := e.count(`SELECT count(*) FROM official_endpoints`) + e.count(`SELECT count(*) FROM service_fee_rules`) + e.count(`SELECT count(*) FROM agreements`); n != 0 {
		t.Fatalf("nothing should be written, got %d rows", n)
	}
}

// 已有生效的平台默认费率：导入的费率接在它后面（旧规则截止），与超管复核财务单的结果相同。
func TestInitImportFeeReplacesCurrent(t *testing.T) {
	e := newEnv(t, withStorage(t))
	ops := e.mkStaff(enum.RoleOperator, true)
	_, supc := e.as(enum.RoleSuper)
	e.exec(`INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status) VALUES (1, 1, 0, 80000, 30000, now() - interval '1 day', 2)`)
	sub, err := e.submitImport(`{"price_unit":"CNY_PER_1M_TOKENS","platform_fee":{"rate_percent":"6","min_rate_percent":"2"}}`, ops.Username)
	if err != nil {
		t.Fatal(err)
	}
	supc.expect("POST", "/api/admin/init-imports/"+sub.Ref+"/review", map[string]any{"approve": true}, 200)
	if n := e.count(`SELECT count(*) FROM service_fee_rules WHERE id = 1 AND effective_to IS NOT NULL`); n != 1 {
		t.Fatal("old rule should be closed")
	}
	if n := e.count(`SELECT count(*) FROM service_fee_rules WHERE status = 2 AND rate_ppm = 60000 AND effective_to IS NULL`); n != 1 {
		t.Fatal("new rule should be current")
	}
	// 已有更晚生效的规则：发起时就拒绝
	e.exec(`UPDATE service_fee_rules SET effective_to = now() + interval '30 day' WHERE status = 2 AND effective_to IS NULL`)
	e.exec(`INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status) VALUES (2, 1, 0, 90000, 30000, now() + interval '30 day', 2)`)
	if _, err := e.submitImport(`{"price_unit":"CNY_PER_1M_TOKENS","platform_fee":{"rate_percent":"6","min_rate_percent":"2"}}`, ops.Username); err == nil ||
		!strings.Contains(err.Error(), "更晚生效") {
		t.Fatalf("later rule: %v", err)
	}
}

// 生产配置下复核时不接受示例数据（开发环境发起的示例单不能在生产库里被通过）。
func TestInitImportExampleRejectedInProd(t *testing.T) {
	e := newEnv(t, withStorage(t))
	ops := e.mkStaff(enum.RoleOperator, true)
	_, supc := e.as(enum.RoleSuper)
	raw := `{"example": true, "price_unit":"CNY_PER_1M_TOKENS","disclosures":[{"code":"relay_privacy","version":"example-1","content":"` + initimport.ExampleMarker + `文案"}]}`
	f, err := initimport.Parse([]byte(raw), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := initimport.Submit(context.Background(), e.pool, initimport.SubmitInput{SourceName: "x.json", Raw: []byte(raw), File: f, RequestedBy: ops.Username}); err == nil {
		t.Fatal("example must be rejected without AllowExample")
	}
	sub, err := initimport.Submit(context.Background(), e.pool, initimport.SubmitInput{SourceName: "x.json", Raw: []byte(raw), File: f, RequestedBy: ops.Username,
		Options: initimport.Options{AllowExample: true}})
	if err != nil {
		t.Fatal(err)
	}
	e.d.Config.Env = "prod"
	r := supc.do("POST", "/api/admin/init-imports/"+sub.Ref+"/review", map[string]any{"approve": true})
	if r.Status != 409 || !strings.Contains(string(r.Body), "示例") {
		t.Fatalf("prod review of example: %d %s", r.Status, r.Body)
	}
}

// 服务器上直接复核（speedtoken import-init --approve <单号> --by <账号名>）走同一套复核逻辑：
// 复核人须是在用超管；四眼模式下不能复核自己发起的；单管理员模式下可以；审计操作人记该超管、via = cli；写入结果与管理端「通过」相同。
func TestInitImportApproveCLI(t *testing.T) {
	e := newEnv(t, withStorage(t))
	ctx := context.Background()
	ops := e.mkStaff(enum.RoleOperator, true)
	sup, _ := e.as(enum.RoleSuper)
	sub, err := e.submitImport(realImport(e.tag), sup.Username)
	if err != nil {
		t.Fatal(err)
	}
	in := func(by string) initimport.ApproveInput {
		return initimport.ApproveInput{Ref: sub.Ref, By: by, Opinion: "服务器核对无误", Storage: e.d.Storage, Now: e.clock.Now()}
	}
	for _, c := range []struct{ by, want string }{{"nobody-" + e.tag, "不是后台账号"}, {ops.Username, "不是超管"}} {
		if _, err := initimport.ApproveCLI(ctx, e.pool, e.pool, in(c.by)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: %v", c.by, err)
		}
	}
	bad := in(sup.Username)
	bad.Ref = "x_1"
	if _, err := initimport.ApproveCLI(ctx, e.pool, e.pool, bad); err == nil || !strings.Contains(err.Error(), "单号") {
		t.Fatalf("bad ref %v", err)
	}
	// 四眼（dbtest 默认关单管理员模式）：发起人不能自己复核
	if _, err := initimport.ApproveCLI(ctx, e.pool, e.pool, in(sup.Username)); err == nil || !strings.Contains(err.Error(), "复核人不能是发起人") {
		t.Fatalf("self review %v", err)
	}
	dbtest.SingleAdmin(t, e.pool, true)
	x, err := initimport.ApproveCLI(ctx, e.pool, e.pool, in(sup.Username))
	if err != nil {
		t.Fatal(err)
	}
	if x.Status != enum.ApprovalApproved || x.ReviewedBy == nil || *x.ReviewedBy != sup.ID {
		t.Fatalf("approved %+v", x)
	}
	if n := e.count(`SELECT count(*) FROM models_catalog WHERE model_code = $1`, "qwen-max-"+e.tag); n != 1 {
		t.Fatal("model not written")
	}
	if n := e.count(`SELECT count(*) FROM agreements WHERE version = $1`, "2026.11-"+e.tag); n != 2 {
		t.Fatalf("agreements %d", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = 'init_import.approve' AND object_id = $1 AND after->>'via' = 'cli'
		AND actor_type = $2 AND actor_id = $3`, sub.Ref, enum.ActorStaff, sup.ID); n != 1 {
		t.Fatalf("approve audit %d", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_logs WHERE action = $1 AND object_id = $2 AND actor_id = $3`, approval.AuditAction, sub.Ref, sup.ID); n != 1 {
		t.Fatalf("single admin audit %d", n)
	}
	// 复核意见不自动生成（导入单号只记在审计 after.init_import 里）
	if n := e.count(`SELECT count(*) FROM official_endpoints WHERE host = $1 AND review_note IS NULL`, "dashscope-"+e.tag+".aliyuncs.com"); n != 1 {
		t.Fatalf("endpoint review note %d", n)
	}
	// 已复核的单再执行一次：冲突
	if _, err := initimport.ApproveCLI(ctx, e.pool, e.pool, in(sup.Username)); err == nil || !strings.Contains(err.Error(), "已复核") {
		t.Fatalf("again %v", err)
	}
}
