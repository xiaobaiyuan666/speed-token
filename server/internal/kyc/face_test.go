package kyc

import (
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/kycprovider"
)

// 个人实名在「支付宝身份验证」可用时走刷脸：提交 → 刷脸中（不进管理端队列）→ 通过 → 自动实名；
// 超时 → 未完成（系统驳回、可重新提交）；用户取消；每天最多 3 次；发起失败 → 转人工；企业不受影响。
func TestFaceFlow(t *testing.T) {
	e := newEnv(t, kycprovider.ManualOnly{})
	e.d.KYCFace = kycprovider.FakeFace{}
	op := e.staff(enum.RoleOperator)

	// 状态里告诉前端走刷脸
	a := e.user("13800009401")
	var st stateDTO
	if c, _ := e.do(a, "GET", "/api/console/account/kyc", nil, &st); c != 200 || !st.IndividualFace || !st.IndividualAuto {
		t.Fatalf("state face=%v auto=%v", st.IndividualFace, st.IndividualAuto)
	}

	// 1) 提交 → 刷脸中，返回跳转地址；不进管理端待审列表与计数
	var rec recordDTO
	if c, ec := e.do(a, "POST", "/api/console/account/kyc", individual(newResidentID()), &rec); c != 201 || int16(rec.Status) != enum.KYCPending ||
		rec.Face == nil || rec.Face.State != "pending" || rec.FaceURL == "" {
		t.Fatalf("submit %d %s %+v", c, ec, rec)
	}
	var list adminList
	if c, _ := e.do(op, "GET", "/api/admin/kyc?status=pending", nil, &list); c != 200 || list.List.Total != 0 || list.Counts["pending"] != 0 {
		t.Fatalf("face pending must not be in admin queue: total=%d counts=%v", list.List.Total, list.Counts)
	}
	// 还没刷：查状态仍是刷脸中，给地址
	var fs faceStatusDTO
	if c, _ := e.do(a, "GET", "/api/console/account/kyc/face", nil, &fs); c != 200 || fs.Face == nil || fs.Face.State != "pending" || fs.URL == "" || fs.Remaining != FaceDailyMax-1 {
		t.Fatalf("status pending %+v", fs)
	}
	// 2) 支付宝里刷完（开发假刷脸点通过）→ 查状态时自动实名
	var certify string
	if err := e.d.DB.QueryRow(e.ctx, `SELECT face_certify_id FROM identity_verifications WHERE user_id = $1`, a.uid).Scan(&certify); err != nil || certify == "" {
		t.Fatalf("certify id %q %v", certify, err)
	}
	if !kycprovider.FakeFacePass(certify) {
		t.Fatal("fake pass")
	}
	if c, _ := e.do(a, "GET", "/api/console/account/kyc/face", nil, &fs); c != 200 || fs.Status != enum.KYCStatus(enum.KYCApproved) || fs.Face.State != "passed" {
		t.Fatalf("status passed %+v", fs)
	}
	if kt, _, _ := e.userRow(a.uid); kt != enum.KYCIndividual {
		t.Fatalf("kyc_type %d", kt)
	}
	var auto bool
	if err := e.d.DB.QueryRow(e.ctx, `SELECT auto_approved FROM identity_verifications WHERE user_id = $1`, a.uid).Scan(&auto); err != nil || !auto {
		t.Fatalf("auto_approved %v %v", auto, err)
	}

	// 3) 没刷完：30 分钟后 worker 补查 → 未完成、系统驳回，可重新提交
	b := e.user("13800009402")
	fail := individual(newResidentID())
	fail["real_name"] = "刷脸失败"
	if c, ec := e.do(b, "POST", "/api/console/account/kyc", fail, &rec); c != 201 || rec.Face == nil || rec.Face.State != "pending" {
		t.Fatalf("submit b %d %s", c, ec)
	}
	if n, err := FacePoll(e.ctx, e.d); err != nil || n != 0 {
		t.Fatalf("poll before timeout n=%d err=%v", n, err)
	}
	e.clk.Advance(FaceTimeout + time.Second)
	if n, err := FacePoll(e.ctx, e.d); err != nil || n != 1 {
		t.Fatalf("poll after timeout n=%d err=%v", n, err)
	}
	if c, _ := e.do(b, "GET", "/api/console/account/kyc/face", nil, &fs); c != 200 || fs.Status != enum.KYCStatus(enum.KYCRejected) || fs.Face.State != "incomplete" || fs.Opinion == nil {
		t.Fatalf("timeout status %+v", fs)
	}
	// 4) 重新提交，再取消；第 4 次提交被每日上限拦下
	if c, _ := e.do(b, "POST", "/api/console/account/kyc", individual(newResidentID()), &rec); c != 201 {
		t.Fatalf("resubmit %d", c)
	}
	if c, ec := e.do(b, "POST", "/api/console/account/kyc/face/cancel", nil, nil); c != 200 {
		t.Fatalf("cancel %d %s", c, ec)
	}
	if c, _ := e.do(b, "POST", "/api/console/account/kyc", individual(newResidentID()), &rec); c != 201 {
		t.Fatalf("third %d", c)
	}
	if c, _ := e.do(b, "POST", "/api/console/account/kyc/face/cancel", nil, nil); c != 200 {
		t.Fatalf("cancel 2 %d", c)
	}
	if c, ec := e.do(b, "POST", "/api/console/account/kyc", individual(newResidentID()), nil); c != 429 {
		t.Fatalf("daily limit %d %s", c, ec)
	}

	// 5) 发起失败（渠道不可用）→ 转人工，进管理端队列
	cu := e.user("13800009403")
	bad := individual(newResidentID())
	bad["real_name"] = "刷脸不可用"
	var urec recordDTO // 新变量：face_url 为空时 JSON 里没有这个键，复用旧变量会留着上一次的值
	if c, _ := e.do(cu, "POST", "/api/console/account/kyc", bad, &urec); c != 201 || urec.Face == nil || urec.Face.State != "unavailable" || urec.FaceURL != "" {
		t.Fatalf("unavailable %+v", urec)
	}
	if c, _ := e.do(op, "GET", "/api/admin/kyc?status=pending", nil, &list); c != 200 || list.List.Total != 1 {
		t.Fatalf("unavailable should be in admin queue: %d", list.List.Total)
	}

	// 6) 企业实名不走刷脸
	ent := map[string]any{"kind": "enterprise", "real_name": "刷脸测试科技有限公司", "id_no": newUSCC(), "legal_person_name": "李四",
		"operator_name": "王五", "operator_phone": "13900000002", "operator_email": "a@b.cn", "materials": []string{e.file(cu, "kyc/2026/11/face.png")}}
	d := e.user("13800009404")
	ent["materials"] = []string{e.file(d, "kyc/2026/11/face-d.png")}
	var erec recordDTO
	if c, ec := e.do(d, "POST", "/api/console/account/kyc", ent, &erec); c != 201 || erec.Face != nil {
		t.Fatalf("enterprise %d %s face=%+v", c, ec, erec.Face)
	}
}
