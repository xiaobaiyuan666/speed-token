package apikey

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// Playground 专用 Key 用调用方给的明文建（库里只存哈希），列表里可见、created_via = playground；
// 不能重置；「你已有的 Key」推荐（LatestUsable）不选它。
func TestPlaygroundKey(t *testing.T) {
	f := newTfx(t)
	uid, ck, csrf := f.user()
	secret := "sk-st-" + strings.Repeat("ab", 32)
	var k *Key
	err := db.InTx(context.Background(), f.pool, func(tx pgx.Tx) error {
		var err error
		k, err = CreatePlaygroundTx(f.ctx, tx, uid, secret, true, "", "", nil)
		return err
	})
	if err != nil || k.CreatedVia != enum.KeyViaPlayground || k.Name != PlaygroundKeyName || k.KeyTail != "abab" {
		t.Fatalf("create %+v %v", k, err)
	}
	var hashOK bool
	if err := f.pool.QueryRow(f.ctx, `SELECT key_hash = $2 FROM api_keys WHERE id = $1`, k.ID, Hash(secret)).Scan(&hashOK); err != nil || !hashOK {
		t.Fatalf("hash %v %v", hashOK, err)
	}
	if acked, err := DisclosureAcked(f.ctx, f.pool, uid); err != nil || !acked {
		t.Fatalf("ack %v %v", acked, err)
	}
	id := ids.Format(ids.APIKey, k.ID)
	r := f.call("GET", "/api/console/buy/keys", nil, ck, csrf)
	if r.Status != 200 || !strings.Contains(r.Body, `"created_via":"playground"`) {
		t.Fatalf("list %d %s", r.Status, r.Body)
	}
	if r := f.call("POST", "/api/console/buy/keys/"+id+"/rotate", nil, ck, csrf); r.Status != 409 {
		t.Fatalf("rotate %d %s", r.Status, r.Body)
	}
	if b, err := LatestUsable(f.ctx, f.pool, uid); err != nil || b != nil {
		t.Fatalf("latest usable must skip playground key: %+v %v", b, err)
	}
	// 停用、删除照常
	if r := f.call("POST", "/api/console/buy/keys/"+id+"/disable", nil, ck, csrf); r.Status != 200 {
		t.Fatalf("disable %d %s", r.Status, r.Body)
	}
	if r := f.call("DELETE", "/api/console/buy/keys/"+id, nil, ck, csrf); r.Status >= 300 {
		t.Fatalf("delete %d %s", r.Status, r.Body)
	}
}
