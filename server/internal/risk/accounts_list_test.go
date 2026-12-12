package risk

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/risk/acctgroup"
	"speedtoken/server/internal/settlement/settletest"
)

// 关联账户列表的「相连原因」只算当前仍有效的信号：员工被移出（解绑本人账号）后不再显示「员工本人账号」，
// 被判为公共信号的立即不算；详情的变化记录保留历史。没有名称的成员用账号 ID 而不是被丢掉。
func TestGroupCategoriesCurrentOnly(t *testing.T) {
	k := settletest.New(t)
	r := New(k.S, nil)
	sctx := auth.WithStaff(context.Background(), &auth.Session{SubjectID: 1, Role: enum.RoleSuper})
	getJSON := func(h httpx.HandlerFunc, path string, pv map[string]string, out any) {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil).WithContext(sctx)
		for kk, v := range pv {
			req.SetPathValue(kk, v)
		}
		rec := httptest.NewRecorder()
		httpx.Handle(h).ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s %d %s", path, rec.Code, rec.Body)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
	listRow := func(gid int64) GroupRow {
		t.Helper()
		var out struct {
			Items []GroupRow `json:"items"`
		}
		getJSON(r.handleGroups, "/api/admin/account-groups?status=all", nil, &out)
		for _, g := range out.Items {
			if g.ID == ids.Format(ids.AccountGroup, gid) {
				return g
			}
		}
		t.Fatalf("group %d not in list %+v", gid, out.Items)
		return GroupRow{}
	}
	detail := func(gid int64) GroupDetail {
		t.Helper()
		var d GroupDetail
		getJSON(r.handleGroup, "/", map[string]string{"id": ids.Format(ids.AccountGroup, gid)}, &d)
		return d
	}

	e := k.User(0, "", false)
	f := k.User(0, "", false)
	x := k.User(0, "", false)
	k.Exec(`UPDATE users SET phone = 'p' || right(id::text, 5) WHERE id = $1`, x) // 没有可展示名称
	sig(k, e, enum.SignalPhone, "ph-cat-e")
	sig(k, e, enum.SignalDevice, "dev-cat")
	sig(k, x, enum.SignalDevice, "dev-cat")
	st := insertStaff(k, 1)
	k.Exec(`INSERT INTO staff_identities (staff_id, phone_hash, phone_tail, linked_user_id, updated_by) VALUES ($1, 'ph-cat-e', '0000', $2, $1)`, st, f)
	stNode := acctgroup.Node{Kind: acctgroup.NodeStaff, ID: st}
	refreshNodes(t, k, r, false, stNode, un(x))
	g := groupOf(k, e)
	if g == 0 || groupOf(k, f) != g || groupOf(k, x) != g {
		t.Fatalf("setup groups e=%d f=%d x=%d", g, groupOf(k, f), groupOf(k, x))
	}
	row := listRow(g)
	if want := []string{acctgroup.CatDevice, acctgroup.CatPhone, acctgroup.CatUser}; !slices.Equal(row.Categories, want) {
		t.Fatalf("categories before %v want %v", row.Categories, want)
	}
	if !slices.Contains(row.Members, ids.Format(ids.User, x)) {
		t.Fatalf("unnamed member should show account id: %v", row.Members)
	}

	// 设备判为公共信号：还没重算，列表也立即不算这个信号
	k.Exec(`INSERT INTO account_signal_exclusions (signal_key, category, reason, created_by) VALUES ('device:dev-cat', 'device', '公共设备', $1)`, insertStaff(k, 3))
	if row := listRow(g); !slices.Equal(row.Categories, []string{acctgroup.CatPhone, acctgroup.CatUser}) {
		t.Fatalf("excluded signal still listed %v", row.Categories)
	}

	// 员工解绑本人账号 → f 被移出组；「员工本人账号」不再显示，详情变化记录里仍有当初的并入原因
	k.Exec(`UPDATE staff_identities SET linked_user_id = NULL WHERE staff_id = $1`, st)
	refreshNodes(t, k, r, false, stNode, un(f), un(x))
	if groupOf(k, f) == g {
		t.Fatal("f should have left")
	}
	row = listRow(g)
	if !slices.Equal(row.Categories, []string{acctgroup.CatPhone}) {
		t.Fatalf("categories after removal %v", row.Categories)
	}
	d := detail(g)
	if !slices.Equal(d.Group.Categories, row.Categories) {
		t.Fatalf("detail categories %v list %v", d.Group.Categories, row.Categories)
	}
	var joinedUser, left bool
	for _, ev := range d.Events {
		var det struct {
			Via []string `json:"via"`
		}
		_ = json.Unmarshal(ev.Detail, &det)
		if ev.Action == "joined" && slices.Contains(det.Via, acctgroup.CatUser) {
			joinedUser = true
		}
		if ev.Action == "left" {
			left = true
		}
	}
	if !joinedUser || !left {
		t.Fatalf("history should keep joined-via-user and left events: %+v", d.Events)
	}
}
