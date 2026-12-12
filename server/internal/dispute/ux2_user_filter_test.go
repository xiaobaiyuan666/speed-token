package dispute

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 管理端争议列表 ?user_id= 按用户筛，买家或卖家任一方是该用户都列出；格式不对 400。
func TestAdminListByUser(t *testing.T) {
	e := setup(t)
	d, err := e.d.Create(e.Ctx, e.buyer, CreateInput{RequestIDs: []string{e.r1}, Reason: enum.DisputeQuality, Statement: "x"})
	if err != nil {
		t.Fatal(err)
	}
	var other int64 = 987654321 // 与本争议无关的用户编号
	list := func(q string, want int) string {
		req := httptest.NewRequest("GET", "/api/admin/disputes?"+q, nil)
		req = req.WithContext(auth.WithStaff(context.Background(), &auth.Session{SubjectID: 9, Role: enum.RoleSuper}))
		rec := httptest.NewRecorder()
		httpx.Handle(e.d.handleList(AsAdmin)).ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s: %d %s", q, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	for _, u := range []int64{e.buyer, e.seller} {
		if b := list("user_id="+ids.Format(ids.User, u), 200); !strings.Contains(b, `"total":1`) || !strings.Contains(b, d.ID) {
			t.Fatalf("user %d: %s", u, b)
		}
	}
	if b := list("user_id="+ids.Format(ids.User, other), 200); !strings.Contains(b, `"total":0`) {
		t.Fatalf("other: %s", b)
	}
	list("user_id=bogus", 400)
}
