package gateway

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

func TestRoutePreview(t *testing.T) {
	w := newWorld(t)
	w.g.snaps.ttl = time.Hour
	uid, _, kid := w.buyerKey(rich, keySpec{})
	cookies, _ := w.session(uid)
	const model = "m-preview"
	l := w.simpleModel(model, "ok")
	w.listing(listingSpec{Model: model, Seller: uid})
	same := w.listing(listingSpec{Model: model, Seller: w.seller})
	other := w.listing(listingSpec{Model: model, Seller: w.user(), Official: true})
	w.listing(listingSpec{Model: model, Seller: w.user(), Blocked: true})
	preview := func(id int64, name, extra string, status int) routeSummary {
		t.Helper()
		r := w.console("GET", "/api/console/buy/keys/"+ids.Format(ids.APIKey, id)+"/route-preview?model="+url.QueryEscape(name)+extra, nil, cookies, "")
		if r.Status != status || !strings.Contains(r.Header.Get("Cache-Control"), "no-store") {
			t.Fatalf("preview status %d: %s", r.Status, r.Body)
		}
		var res routeSummary
		if status == 200 {
			if err := json.Unmarshal([]byte(r.Body), &res); err != nil {
				t.Fatal(err)
			}
		}
		return res
	}
	const chat = "&call_type=chat"
	pin := model + "@" + l.Short
	if v := preview(kid, model+":stable", chat, 200); v.Listings != 3 || v.Sellers != 2 {
		t.Fatalf("seller deduplication: %+v", v)
	}
	if v := preview(kid, pin, chat, 200); v.Listings != 1 || v.Sellers != 1 || v.BackupListings != 0 {
		t.Fatalf("strict pin: %+v", v)
	}
	smart := chat + "&fallback=smart"
	if v := preview(kid, pin, smart, 200); v.BackupListings != 2 || v.OtherSellers != 1 {
		t.Fatalf("smart pin: %+v", v)
	}
	for _, bad := range []string{"&input_tokens=0", "&input_tokens=-1", "&max_tokens=1.5", "&max_tokens=2147483648", "&vision=yes", "&tools=1&tools=1", "&typo=1"} {
		preview(kid, model, chat+bad, 400)
	}
	preview(kid, model, "&call_type=embeddings&tools=1", 400)
	w.exec(`UPDATE listings SET declared_context_len=6000,declared_max_output=300,cap_tools=2,cap_vision=3 WHERE id=$1`, l.ID)
	w.exec(`UPDATE listings SET cap_tools=3 WHERE id=$1`, same.ID)
	w.g.snaps.Invalidate()
	if v := preview(kid, model, chat+"&tools=1&input_tokens=6000&max_tokens=300", 200); v.Listings != 1 || v.Unconfirmed != 0 {
		t.Fatalf("fits exactly: %+v", v)
	}
	for _, more := range []string{"&vision=1", "&input_tokens=6001", "&max_tokens=301"} {
		if v := preview(kid, model, chat+"&tools=1"+more, 200); v.Listings != 1 || v.Unconfirmed != 1 {
			t.Fatalf("only compatible alternative %s: %+v", more, v)
		}
	}
	if v := preview(kid, pin, smart+"&tools=1&vision=1", 200); !v.PinConflict || v.BackupListings != 1 || v.Unconfirmed != 1 {
		t.Fatalf("pin bypasses capability filter, alternatives do not: %+v", v)
	}
	if v := preview(kid, pin, smart+"&max_tokens=301", 200); v.ErrorCode == "" || v.BackupListings != 0 || !strings.Contains(v.Message, "300") {
		t.Fatalf("pin over limit: %+v", v)
	}
	if v := preview(kid, model, "&call_type=responses&max_tokens=4097", 200); v.ErrorCode == "" || !strings.Contains(v.Message, "max_output_tokens") {
		t.Fatalf("model limit: %+v", v)
	}
	w.setRoutes(kid, model, "none", rt{same, 1, 1})
	if v := preview(kid, model, chat+"&tools=1", 200); v.ErrorCode == "" || v.Listings != 0 {
		t.Fatalf("cannot broaden custom routes: %+v", v)
	}
	if v := preview(kid, pin, smart, 200); v.BackupListings != 1 || v.OtherSellers != 0 {
		t.Fatalf("same seller: %+v", v)
	}
	w.exec(`UPDATE listings SET engine_state = $1 WHERE id=$2`, enum.EngineNotSynced, same.ID)
	if v := preview(kid, pin, smart, 200); v.BackupListings != 0 || !strings.Contains(v.BackupError, "除指定报价外") || v.Listings != 1 {
		t.Fatalf("stale snapshot: %+v", v)
	}
	w.setRoutes(kid, model, "smart", rt{same, 1, 1})
	if v := preview(kid, model, chat, 200); v.Listings != 2 || v.Sellers != 2 {
		t.Fatalf("custom to smart: %+v", v)
	}
	_, official := w.key(uid, keySpec{Official: true})
	if v := preview(official, model, chat, 200); v.Listings != 1 || v.Sellers != 1 {
		t.Fatalf("official only: %+v", v)
	}
	if v := preview(official, pin, chat, 200); v.ErrorCode == "" || v.Listings != 0 {
		t.Fatalf("conflict: %+v", v)
	}
	if v := preview(official, model+"@"+other.Short, "&call_type=embeddings", 200); v.ErrorCode != errKindChatOnly.Code {
		t.Fatalf("wrong kind: %+v", v)
	}
	limit := int64(1)
	_, exhausted := w.key(uid, keySpec{QuotaLimit: &limit, QuotaUsed: limit})
	if v := preview(exhausted, model, chat, 200); v.ErrorCode != errQuota.Code {
		t.Fatalf("quota: %+v", v)
	}
	_, deleted := w.key(uid, keySpec{Status: enum.KeyDeleted})
	_, foreign := w.key(w.user(), keySpec{})
	preview(foreign, model, chat, 404)
	preview(deleted, model, chat, 404)
	preview(kid, model, "&call_type=invalid", 400)
	preview(kid, model, chat+"&fallback=other", 400)
	if len(w.fe.requests()) != 0 {
		t.Fatal("preview sent an inference request")
	}
	var used int64
	if err := w.pool.QueryRow(w.ctx, `SELECT quota_used FROM api_keys WHERE id=$1`, kid).Scan(&used); err != nil || used != 0 {
		t.Fatalf("quota changed: %d %v", used, err)
	}
}

func TestMessagesSmartRetryAfterNativeFailure(t *testing.T) {
	w := newWorld(t)
	_, secret, _ := w.buyerKey(rich, keySpec{})
	const model = "m-native-retry"
	good := w.simpleModel(model, "ok")
	native := w.listing(listingSpec{Model: model, Seller: w.user(), Protocol: enum.ProtocolAnthropic})
	w.fe.add(model, native, "e500")
	for _, tc := range []struct {
		smart, conversion bool
		status, n         int
	}{
		{false, true, 502, 1}, {true, false, 502, 1}, {true, true, 200, 2},
	} {
		w.g.ProtocolFallback = tc.conversion
		h := bearer(secret)
		if tc.smart {
			h["X-ST-Fallback"] = "smart"
		}
		before := len(w.fe.requests())
		r := w.do("POST", "/v1/messages", msgBody(model+"@"+native.Short, nil), h)
		if r.Status != tc.status || len(w.fe.requests())-before != tc.n || (tc.status == 200 && w.fe.last().Model != good.Ext) {
			t.Fatalf("smart=%t conversion=%t: %d %s routes=%v", tc.smart, tc.conversion, r.Status, r.Body, w.fe.models())
		}
	}
}

func TestRequestFit(t *testing.T) {
	w := newWorld(t)
	const m = "m-fit"
	alt := w.simpleModel(m, "ok")
	native := w.listing(listingSpec{Model: m, Seller: w.user(), Protocol: enum.ProtocolAnthropic})
	w.fe.add(m, native, "ok")
	_, secret, kid := w.buyerKey(rich, keySpec{})
	w.exec(`UPDATE listings SET declared_max_output=100,cap_tools=2 WHERE id=$1`, native.ID)
	w.g.snaps.Invalidate()
	w.g.ProtocolFallback = true
	h := bearer(secret)
	for _, tc := range []struct {
		max  int
		want string
	}{{100, native.Ext}, {101, alt.Ext}} {
		r := w.do("POST", "/v1/messages", msgBody(m, map[string]any{"max_tokens": tc.max}), h)
		if r.Status != 200 || w.fe.last().Model != tc.want {
			t.Fatalf("messages max=%d: %d %s %v", tc.max, r.Status, r.Body, w.fe.models())
		}
	}
	w.g.ProtocolFallback = false
	before := len(w.fe.requests())
	r := w.do("POST", "/v1/messages", msgBody(m, map[string]any{"max_tokens": 101}), h)
	if r.Status != 503 || len(w.fe.requests()) != before {
		t.Fatalf("strict native: %d %s", r.Status, r.Body)
	}
	w.g.ProtocolFallback = true
	tools := map[string]any{"max_tokens": 101, "tools": []map[string]any{{"type": "function", "function": map[string]any{"name": "f", "parameters": map[string]any{}}}}}
	for _, custom := range []bool{false, true} {
		if custom {
			w.setRoutes(kid, m, "none", rt{native, 1, 1}, rt{alt, 2, 1})
		}
		r := w.do("POST", "/v1/chat/completions", chatBody(m, tools), h)
		if r.Status != 200 || w.listingOf(r) != alt.Short {
			t.Fatalf("tools custom=%t: %d %s", custom, r.Status, r.Body)
		}
	}
}

func TestRequestFitCombinedCaps(t *testing.T) {
	a := &Listing{CapTools: capVerified, CapVision: capUnsupported}
	b := &Listing{CapVision: capVerified, CapJSON: capUnsupported}
	c := &Listing{CapJSON: capVerified}
	n := needCaps{tools: true, vision: true, json: true}
	got, e := capFilter([]*Listing{a, b, c}, n)
	if e != nil || len(got) != 1 || got[0] != c {
		t.Fatal(got, e)
	}
	for _, in := range [][]*Listing{{a, b}, {b, a}} {
		if _, e := capFilter(in, n); e != errCapJSON {
			t.Fatal(e)
		}
	}
}

func TestRequestFitNativeResponses(t *testing.T) {
	w := newRspWorld(t)
	const m = "m-fit-rsp"
	converted := w.simpleModel(m, "ok")
	w.nativeListing(m, "ok")
	w.exec(`UPDATE listings SET cap_tools=2 WHERE id=$1`, converted.ID)
	w.g.snaps.Invalidate()
	_, key, _ := w.buyerKey(rich, keySpec{})
	r := w.do("POST", "/v1/responses", rspBody(m, map[string]any{"previous_response_id": "resp_1", "tools": []map[string]any{{"type": "function", "name": "f", "parameters": map[string]any{"type": "object"}}}}), bearer(key))
	if r.Status != 200 || w.fe.last().Path != "/v1/responses" {
		t.Fatalf("stateful: %d %s", r.Status, r.Body)
	}
}
