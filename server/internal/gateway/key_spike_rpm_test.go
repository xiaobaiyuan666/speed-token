package gateway

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
)

func TestSpikeRPMStrictestLimit(t *testing.T) {
	g := &Gateway{}
	custom := int32(2)
	for _, tc := range []struct {
		configured      *int32
		temporary, want int64
		reason          *apiErr
	}{
		{nil, 0, defaultKeyRPM, errRateKey},
		{nil, defaultKeyRPM + 1, defaultKeyRPM, errRateKey},
		{&custom, 4, 2, errRateKeyCustom},
		{&custom, 1, 1, errRateKeySpike},
		{nil, 1, 1, errRateKeySpike},
	} {
		got, e := g.keyRPM(context.Background(), &caller{RPMLimit: tc.configured, SpikeRPM: tc.temporary})
		if got != tc.want || e != tc.reason {
			t.Fatalf("%+v: %d %v", tc, got, e)
		}
	}
}

func TestSpikeRPMExpiresWithoutWorker(t *testing.T) {
	w := newWorld(t)
	w.simpleModel("m-spike", "ok")
	now := w.fixNow().Truncate(time.Second)
	w.g.setNow(func() time.Time { return now })
	_, secret, kid := w.buyerKey(rich, keySpec{})
	w.exec(`UPDATE api_keys SET rpm_limit=5 WHERE id=$1`, kid)
	w.exec(`UPDATE system_settings SET value='3' WHERE key='key_spike_rpm'`)
	w.g.settings.Invalidate()
	until := now.Add(time.Hour)
	w.exec(`INSERT INTO api_key_spike_limits(api_key_id,event_id,rpm,expires_at) VALUES($1,$2,2,$3)`, kid, ids.New(), until)
	request := func(previous int, want int, reason string) {
		t.Helper()
		k := redisx.Key("gw", "rpm", "key:"+ids.Encode(kid), fmt.Sprint(now.Unix()/60))
		t.Cleanup(func() { w.rdb.Del(context.Background(), k) })
		w.rdb.Set(w.ctx, k, previous, time.Minute)
		r := w.do("POST", "/v1/chat/completions", chatBody("m-spike", nil), bearer(secret))
		if r.Status != want || !strings.Contains(r.Body, reason) {
			t.Fatalf("after %d requests want %d %s, got %d %s", previous, want, reason, r.Status, r.Body)
		}
		if want == 429 && (r.code() != "rate_limit_exceeded" || r.Header.Get("Retry-After") == "") {
			t.Fatalf("rate response %s %v", r.Body, r.Header)
		}
	}
	request(1, 200, "")
	request(2, 429, "临时 RPM")
	w.exec(`UPDATE system_settings SET value='1' WHERE key='key_spike_rpm'`)
	w.g.settings.Invalidate()
	request(1, 429, "临时 RPM")
	w.exec(`UPDATE system_settings SET value='0' WHERE key='key_spike_rpm'`)
	w.g.settings.Invalidate()
	request(2, 200, "")
	w.exec(`UPDATE system_settings SET value='3' WHERE key='key_spike_rpm'`)
	w.g.settings.Invalidate()
	// 客户在临时限速期间调低自己的限制，网关实时取最严。
	w.exec(`UPDATE api_keys SET rpm_limit=1 WHERE id=$1`, kid)
	request(1, 429, "设置的每分钟")
	w.exec(`UPDATE api_keys SET rpm_limit=4 WHERE id=$1`, kid)
	now = until
	request(3, 200, "")
	request(4, 429, "设置的每分钟")
}
