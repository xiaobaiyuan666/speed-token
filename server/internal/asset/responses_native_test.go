package asset_test

import (
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 卖家声明资产上游原生支持 OpenAI Responses API（PATCH responses_native），直接生效、写审计。
func TestPatchResponsesNative(t *testing.T) {
	k := newKit(t)
	s := k.Seller(enum.KYCEnterprise)
	f := k.Listing(s.ID, "rsp.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, k.Clock.Now().Add(-time.Hour))
	aid := ids.Format(ids.Asset, f.AssetID)
	r := s.Do("GET", "/api/console/sell/assets/"+aid, nil)
	if r.Status != 200 || r.M(t)["responses_native"] != false || r.M(t)["responses_native_auto"] != false {
		t.Fatalf("get %d %s", r.Status, r.Body)
	}
	r = s.Do("PATCH", "/api/console/sell/assets/"+aid, map[string]any{"responses_native": true})
	if r.Status != 200 || r.M(t)["responses_native"] != true {
		t.Fatalf("patch %d %s", r.Status, r.Body)
	}
	if n := k.Count(`SELECT count(*) FROM assets WHERE id = $1 AND responses_native`, f.AssetID); n != 1 {
		t.Fatal("not saved")
	}
	if n := k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'asset.update' AND object_id = $1 AND after->>'responses_native' = 'true'`, aid); n != 1 {
		t.Fatalf("audit %d", n)
	}
	// 别人的资产 404；Anthropic 协议资产不能声明
	other := k.Seller(enum.KYCEnterprise)
	if r := other.Do("PATCH", "/api/console/sell/assets/"+aid, map[string]any{"responses_native": false}); r.Status != 404 {
		t.Fatalf("other %d", r.Status)
	}
	k.Exec(`UPDATE assets SET protocol = $2, responses_native = false WHERE id = $1`, f.AssetID, enum.ProtocolAnthropic)
	if r := s.Do("PATCH", "/api/console/sell/assets/"+aid, map[string]any{"responses_native": true}); r.Status != 400 {
		t.Fatalf("anthropic %d %s", r.Status, r.Body)
	}
	if r := s.Do("PATCH", "/api/console/sell/assets/"+aid, map[string]any{"responses_native": false}); r.Status != 200 {
		t.Fatalf("anthropic off %d %s", r.Status, r.Body)
	}
}
