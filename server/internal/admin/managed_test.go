package admin

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 平台托管账号：只有 managed_by_platform 的账号能从管理端进入（真实用户 404）；要当场两步验证；交接码只存哈希、60 秒。
func TestManagedEnter(t *testing.T) {
	e := newEnv(t, withChannels)
	ctx := context.Background()
	me, c := e.as(enum.RoleSuper)
	managed, real := ids.New(), ids.New()
	e.exec(`INSERT INTO users (id, phone, managed_by_platform) VALUES ($1, $2, true)`, managed, "9"+strings.Repeat("0", 6)+ids.Encode(managed)[:4])
	e.exec(`INSERT INTO users (id, phone) VALUES ($1, $2)`, real, "1390000"+ids.Encode(real)[:4])
	_ = e.rdb.Del(ctx, "speedtoken:admin:reveal_fail:"+me.Ref).Err()

	r := c.expect("GET", "/api/admin/managed-accounts", nil, 200)
	if !strings.Contains(string(r.Body), ids.Format(ids.User, managed)) || strings.Contains(string(r.Body), ids.Format(ids.User, real)) {
		t.Fatalf("列表只列托管账号: %s", r.Body)
	}
	c.expect("POST", "/api/admin/managed-accounts/"+ids.Format(ids.User, real)+"/enter", map[string]string{"otp": e.otp(me.Secret, 30*time.Second)}, 404)
	c.expect("POST", "/api/admin/managed-accounts/"+ids.Format(ids.User, managed)+"/enter", map[string]string{"otp": "000000"}, 400)
	r = c.expect("POST", "/api/admin/managed-accounts/"+ids.Format(ids.User, managed)+"/enter", map[string]string{"otp": e.otp(me.Secret, 30*time.Second)}, 200)
	var out struct {
		URL string `json:"url"`
	}
	r.decode(t, &out)
	_, tok, ok := strings.Cut(out.URL, "/auth/handoff#")
	if !ok || len(tok) != 64 {
		t.Fatalf("url %q", out.URL)
	}
	v, err := e.rdb.Get(ctx, auth.HandoffKey(tok)).Result()
	if err != nil || !strings.HasPrefix(v, strconv.FormatInt(managed, 10)+":") {
		t.Fatalf("redis %q %v", v, err)
	}
	if ttl := e.rdb.TTL(ctx, auth.HandoffKey(tok)).Val(); ttl <= 0 || ttl > auth.HandoffTTL {
		t.Fatalf("ttl %v", ttl)
	}
	if e.count(`SELECT count(*) FROM audit_logs WHERE action = 'user.managed_enter'`) != 1 {
		t.Fatal("进入要写审计")
	}
}
