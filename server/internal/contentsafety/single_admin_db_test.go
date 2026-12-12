package contentsafety

import (
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/moderation"
)

// 单管理员模式：申请人可以自己批准查看正文（写 approval.single_admin_self，审批审计带 single_admin），
// 「查看申请」页签含自己发起的；看一次、kms.decrypt 审计照旧。开关关着时自批 403（TestViewTwoPersonDB）。
func TestViewSingleAdminDB(t *testing.T) {
	f := newFx(t)
	now := f.clk.Now()
	id := f.hit(now.Add(-time.Hour), "req-single")
	hp := "/api/admin/content-hits/" + ids.Format(ids.ContentHit, id)

	var v ViewRequest
	f.ok(f.opA, "POST", hp+"/view-requests", ViewRequestBody{Reason: "协查核实"}, &v)
	rp := "/api/admin/content-hits/view-requests/" + v.ID + "/review"
	if code, _, _ := f.call(f.opA, "POST", rp, ViewReviewBody{Decision: "approve"}); code != 403 {
		t.Fatalf("off: self approve %d", code)
	}

	f.exec(`UPDATE system_settings SET value = 'true' WHERE key = $1`, approval.Key)
	var pend httpx.List[ViewRequest]
	f.ok(f.opA, "GET", "/api/admin/content-hits/view-requests?status=pending&reviewable=1", nil, &pend)
	if pend.Total != 1 || !pend.Items[0].CanReview {
		t.Fatalf("own pending should be reviewable %+v", pend)
	}
	f.ok(f.opA, "POST", rp, ViewReviewBody{Decision: "approve"}, &v)
	if v.Status != "approved" || !v.CanReveal || v.ReviewerID != ids.Format(ids.Staff, f.opA) {
		t.Fatalf("self approve %+v", v)
	}
	code, b, _ := f.call(f.opA, "POST", hp+"/reveal", RevealBody{ViewRequestID: v.ID})
	if code != 200 || !strings.Contains(string(b), moderation.MarkerHit) {
		t.Fatalf("reveal %d %s", code, b)
	}
	if n := f.int(`SELECT count(*) FROM audit_logs WHERE action = $1 AND object_id = $2 AND after->>'rule' = 'content_hit.view_review'`, approval.AuditAction, v.ID); n != 1 {
		t.Fatalf("single admin audit %d", n)
	}
	if n := f.int(`SELECT count(*) FROM audit_logs WHERE action = 'content_hit.view_review' AND object_id = $1 AND (after->>'single_admin')::bool`, v.ID); n != 1 {
		t.Fatalf("review audit %d", n)
	}
	if n := f.int(`SELECT count(*) FROM audit_logs WHERE action = 'kms.decrypt' AND object_id = $1`, ids.Format(ids.ContentHit, id)); n != 1 {
		t.Fatalf("kms.decrypt %d", n)
	}

	// 单管理员模式下填写理由即批准（一次点击），有效期内看一次；理由仍必填，审计照记
	if code, _, _ := f.call(f.opA, "POST", hp+"/view-requests", ViewRequestBody{Reason: " "}); code != 400 {
		t.Fatalf("reason required %d", code)
	}
	var v2 ViewRequest
	f.ok(f.opA, "POST", hp+"/view-requests", ViewRequestBody{Reason: "再次核实"}, &v2)
	if v2.Status != "approved" || !v2.CanReveal || v2.ReviewerID != ids.Format(ids.Staff, f.opA) || v2.ExpiresAt == nil {
		t.Fatalf("one-step view %+v", v2)
	}
	if code, b, _ := f.call(f.opA, "POST", hp+"/reveal", RevealBody{ViewRequestID: v2.ID}); code != 200 || !strings.Contains(string(b), moderation.MarkerHit) {
		t.Fatalf("one-step reveal %d %s", code, b)
	}
	if code, _, _ := f.call(f.opA, "POST", hp+"/reveal", RevealBody{ViewRequestID: v2.ID}); code != 409 {
		t.Fatalf("view once %d", code)
	}
	if n := f.int(`SELECT count(*) FROM audit_logs WHERE action = 'approval.one_step' AND object_id = $1`, v2.ID); n != 1 {
		t.Fatalf("one-step audit %d", n)
	}
}
