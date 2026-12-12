package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 每小时引擎核对用到的两个只读解析——全部 deployment 列表、/user/info 顶层 keys 的哈希。
func TestModelListAndUserKeys(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/model/info" && r.URL.Query().Get("litellm_model_id") == "":
			_, _ = w.Write([]byte(`{"data":[{"model_name":"m","litellm_params":{},"model_info":{"id":"lst_a","blocked":true}},
				{"model_name":"m","litellm_params":{},"model_info":{"id":"lst_b"}}]}`))
		case r.URL.Path == "/user/info" && r.URL.Query().Get("user_id") == "usr_k":
			_, _ = w.Write([]byte(`{"user_id":"usr_k","user_info":{"user_id":"usr_k","max_budget":1},"keys":[{"token":"h1"},{"token":"h2"}]}`))
		case r.URL.Path == "/user/info" && r.URL.Query().Get("user_id") == "usr_nokeys":
			_, _ = w.Write([]byte(`{"user_id":"usr_nokeys","user_info":{"user_id":"usr_nokeys","max_budget":1}}`))
		case r.URL.Path == "/user/info" && r.URL.Query().Get("user_id") == "usr_notoken":
			_, _ = w.Write([]byte(`{"user_id":"usr_notoken","user_info":{"user_id":"usr_notoken","max_budget":1},"keys":[{"key_alias":"x"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "mk")
	ctx := context.Background()
	list, err := c.ModelList(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("list %v %v", list, err)
	}
	if b, ok := list[0].Blocked(); !ok || !b {
		t.Fatal("blocked")
	}
	if _, ok := list[1].Blocked(); ok {
		t.Fatal("blocked unknown")
	}
	u, err := c.UserInfo(ctx, "usr_k")
	if err != nil || !u.KeysKnown || len(u.KeyHashes) != 2 || u.KeyHashes[1] != "h2" {
		t.Fatalf("keys %+v %v", u, err)
	}
	if u, _ := c.UserInfo(ctx, "usr_nokeys"); u.KeysKnown {
		t.Fatal("no keys field must be unknown")
	}
	if u, _ := c.UserInfo(ctx, "usr_notoken"); u.KeysKnown {
		t.Fatal("key without token must be unknown")
	}
	if _, err := New(srv.URL, "").ModelList(ctx); err != ErrNoMasterKey {
		t.Fatalf("no master key %v", err)
	}
}
