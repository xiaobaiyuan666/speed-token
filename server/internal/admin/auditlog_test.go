package admin

import (
	"context"
	"net/url"
	"testing"
	"time"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func TestAuditQuery(t *testing.T) {
	e := newEnv(t)
	me, sup := e.as(enum.RoleSuper)
	ctx := httpx.WithMeta(context.Background(), &httpx.Meta{ClientIP: "10.1.2.3", RequestID: "req_x", UserAgent: "ua"})
	uid := ids.New()
	for _, en := range []audit.Entry{
		{ActorType: enum.ActorStaff, ActorID: me.ID, Action: "listing.force_pause", ObjectType: "listing", ObjectID: "lst_1", After: map[string]any{"reason": "违规"}},
		{ActorType: enum.ActorStaff, ActorID: me.ID, Action: "wallet.adjust", ObjectType: "user", ObjectID: "usr_9", After: map[string]any{"opinion": "复核通过"}},
		{ActorType: enum.ActorUser, ActorID: uid, Action: "key.create", ObjectType: "api_key", ObjectID: "key_1"},
		{ActorType: enum.ActorSystem, Action: "listing.auto_approve", ObjectType: "listing", ObjectID: "lst_2"},
	} {
		if err := audit.Write(ctx, e.pool, en); err != nil {
			t.Fatal(err)
		}
	}
	type page struct {
		Items []auditDTO `json:"items"`
		Total int64      `json:"total"`
	}
	var p page
	sup.expect("GET", "/api/admin/audit?actor="+me.Ref+"&action=listing.*", nil, 200).decode(t, &p)
	if p.Total != 1 || p.Items[0].Action != "listing.force_pause" || p.Items[0].Reason == nil || *p.Items[0].Reason != "违规" ||
		p.Items[0].ActorName == nil || *p.Items[0].ActorName != me.Username || p.Items[0].IP == nil || *p.Items[0].IP != "10.1.2.3" ||
		p.Items[0].ActorType != enum.ActorType(enum.ActorStaff) || *p.Items[0].ActorID != me.Ref {
		t.Fatalf("staff+prefix %+v", p)
	}
	sup.expect("GET", "/api/admin/audit?action=wallet.adjust", nil, 200).decode(t, &p)
	if p.Total != 1 || *p.Items[0].Reason != "复核通过" {
		t.Fatalf("opinion as reason %+v", p.Items)
	}
	sup.expect("GET", "/api/admin/audit?actor="+ids.Format(ids.User, uid), nil, 200).decode(t, &p)
	if p.Total != 1 || p.Items[0].ActorName != nil {
		t.Fatalf("user actor %+v", p)
	}
	sup.expect("GET", "/api/admin/audit?actor=system", nil, 200).decode(t, &p)
	if p.Total != 1 || p.Items[0].ActorID != nil {
		t.Fatalf("system %+v", p)
	}
	sup.expect("GET", "/api/admin/audit?object_type=listing&object_id=lst_2", nil, 200).decode(t, &p)
	if p.Total != 1 {
		t.Fatalf("object %d", p.Total)
	}
	sup.expect("GET", "/api/admin/audit?actor_type=user", nil, 200).decode(t, &p)
	if p.Total != 1 {
		t.Fatalf("actor_type %d", p.Total)
	}
	// 时间窗与分页（含本测试登录产生的 staff.login 审计）
	from := url.QueryEscape(time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))
	sup.expect("GET", "/api/admin/audit?page_size=2&from="+from, nil, 200).decode(t, &p)
	if len(p.Items) != 2 || p.Total < 5 || !p.Items[0].CreatedAt.After(p.Items[1].CreatedAt.Add(-time.Nanosecond)) {
		t.Fatalf("paging %+v", p)
	}
	to := url.QueryEscape(time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))
	sup.expect("GET", "/api/admin/audit?to="+to, nil, 200).decode(t, &p)
	if p.Total != 0 || p.Items == nil {
		t.Fatalf("empty list must be [] %+v", p)
	}
	for _, q := range []string{"actor=bogus", "actor=stf_bad", "actor_type=robot", "from=yesterday", "from=" + from + "&to=" + to, "page=0"} {
		sup.expect("GET", "/api/admin/audit?"+q, nil, 400)
	}
}
