package market

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/market/testfx"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

func storeFavoriteRequest(h *handlers, uid int64, ref, body string) resp {
	method := "GET"
	if ref != "" {
		method = "PUT"
	}
	r := httptest.NewRequest(method, "/api/console/buy/stores", strings.NewReader(body))
	r.SetPathValue("seller_ref", ref)
	if uid != 0 {
		r = r.WithContext(testfx.UserCtx(r.Context(), uid))
	}
	w := httptest.NewRecorder()
	httpx.Handle(h.storeFavorites).ServeHTTP(w, r)
	return resp{Code: w.Code, Raw: w.Body.String(), Header: w.Header()}
}

func TestStoreFavorites(t *testing.T) {
	w := build(t)
	ctx, p := context.Background(), w.d.DB
	a, b, self := SellerRef(w.s1), SellerRef(w.s2), SellerRef(w.s3)
	const save, remove = `{"saved":true}`, `{"saved":false}`
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := p.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	check := func(uid int64, ref, body string, status int, want ...storeFavorite) {
		t.Helper()
		r := storeFavoriteRequest(w.h, uid, ref, body)
		if r.Code != status || r.Header.Get("Cache-Control") != "private, no-store" {
			t.Fatalf("want %d, got %d %s", status, r.Code, r.Raw)
		}
		if status != 200 {
			return
		}
		var got struct {
			Items []storeFavorite `json:"items"`
		}
		dec := json.NewDecoder(strings.NewReader(r.Raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&got); err != nil || got.Items == nil || !slices.Equal(got.Items, want) {
			t.Fatalf("want %+v got %s %v", want, r.Raw, err)
		}
	}
	check(0, "", "", 401)
	check(0, a, save, 401)
	check(w.s1, a, save, 400)
	check(w.buyer, "bad", save, 400)
	for _, body := range []string{`{}`, `{"saved":null}`, `{"saved":"true"}`, `{"saved":true,"user_id":1}`} {
		check(w.buyer, a, body, 400)
	}
	check(w.buyer, SellerRef(12345), save, 404)
	check(w.buyer, "", "", 200)
	first := storeFavorite{a, "云栈-主", true, 1}
	second := storeFavorite{b, "海上云", true, 2}
	check(w.buyer, a, save, 200, first)
	w.d.Clock.(*clock.Fake).Advance(time.Second)
	exec(`UPDATE users SET nickname='海上云' WHERE id=$1`, w.s2)
	check(w.buyer, b, save, 200, second, first)
	w.d.Clock.(*clock.Fake).Advance(time.Second)
	check(w.buyer, a, save, 200, second, first)
	check(w.s1, "", "", 200)
	check(w.s1, b, remove, 200)
	check(w.buyer, "", "", 200, second, first)
	check(w.s2, self, save, 200, storeFavorite{self, "SpeedToken 自营", true, 1})
	exec(`UPDATE users SET status=$1 WHERE id=$2`, enum.UserDisabled, w.s2)
	check(w.s1, b, save, 404)
	check(w.buyer, "", "", 200, storeFavorite{Ref: b}, first)
	exec(`UPDATE users SET status=$1,can_sell=false WHERE id=$2`, enum.UserActive, w.s2)
	check(w.s1, b, save, 404)
	check(w.buyer, "", "", 200, storeFavorite{Ref: b}, first)
	exec(`UPDATE users SET can_sell=true WHERE id=$1`, w.s2)
	exec(`UPDATE seller_profiles SET status=$1 WHERE user_id=$2`, enum.SellerFrozen, w.s2)
	check(w.s1, b, save, 404)
	check(w.buyer, "", "", 200, storeFavorite{Ref: b}, first)
	exec(`UPDATE models_catalog SET status=2 WHERE model_code='gpt-4o'`)
	check(w.s3, a, save, 404)
	check(w.buyer, "", "", 200, storeFavorite{Ref: b}, storeFavorite{Ref: a})
	check(w.buyer, b, remove, 200, storeFavorite{Ref: a})
	check(w.buyer, b, remove, 200, storeFavorite{Ref: a})
	exec(`UPDATE models_catalog SET status=1 WHERE model_code='gpt-4o'`)
	check(w.buyer, "", "", 200, first)
	exec(`UPDATE listings SET status=$1 WHERE id=$2`, enum.ListingDelisted, w.lA)
	check(w.s3, a, save, 404)
	check(w.buyer, a, remove, 200)
	exec(`UPDATE users SET status=$1 WHERE id=$2`, enum.UserDisabled, w.buyer)
	check(w.buyer, self, save, 403)
}

func TestStoreFavoritesLimit(t *testing.T) {
	w := build(t)
	// 还剩一个名额时，两台设备同时收藏不同店铺。
	_, err := w.d.DB.Exec(context.Background(), `
		WITH people AS (
			INSERT INTO users(id,phone) SELECT 160000+i, '138'||lpad(i::text,8,'0') FROM generate_series(1,199) i RETURNING id
		), sellers AS (
			INSERT INTO seller_profiles(user_id) SELECT id FROM people RETURNING user_id
		)
		INSERT INTO user_store_favorites(user_id,seller_id) SELECT $1,user_id FROM sellers`, w.buyer)
	if err != nil {
		t.Fatal(err)
	}
	put := func(uid int64) resp { return storeFavoriteRequest(w.h, w.buyer, SellerRef(uid), `{"saved":true}`) }
	c := make(chan resp, 2)
	go func() { c <- put(w.s1) }()
	go func() { c <- put(w.s2) }()
	x, y := <-c, <-c
	if x.Code == 409 {
		x, y = y, x
	}
	if x.Code != 200 || y.Code != 409 {
		t.Fatalf("%d %d", x.Code, y.Code)
	}
	var got struct{ Items []storeFavorite }
	if err := json.Unmarshal([]byte(x.Raw), &got); err != nil || len(got.Items) != 200 {
		t.Fatal(err, len(got.Items))
	}
	for _, fav := range got.Items {
		if fav.Visible {
			if again := storeFavoriteRequest(w.h, w.buyer, fav.Ref, `{"saved":true}`); again.Code != 200 {
				t.Fatal(again.Raw)
			}
			return
		}
	}
	t.Fatal("missing saved shop")
}
