package crypto

import (
	"context"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// st_kms_decrypt_total：信封层每次解开数据密钥计一次，用途隔离拦下的记 denied。
func TestDecryptCounter(t *testing.T) {
	ctx := context.Background()
	k, _ := newKMS(t)
	full := NewEnvelope(k)
	s, err := full.SealFor(ctx, PurposeUpstreamKey, []byte("sk-x"), "asset:1")
	if err != nil {
		t.Fatal(err)
	}
	c := func(p, r string) float64 { return testutil.ToFloat64(decryptTotal.WithLabelValues(p, r)) }
	ok0, denied0 := c("upstream_key", "ok"), c("upstream_key", "denied")
	if _, err := full.OpenFor(ctx, PurposeUpstreamKey, s, "asset:1"); err != nil {
		t.Fatal(err)
	}
	api := NewScoped(k, PurposeEngineUserKey)
	if _, err := api.OpenFor(ctx, PurposeUpstreamKey, s, "asset:1"); err != ErrDecryptNotPermitted {
		t.Fatalf("scoped open: %v", err)
	}
	if c("upstream_key", "ok")-ok0 != 1 || c("upstream_key", "denied")-denied0 != 1 {
		t.Fatalf("ok %v denied %v", c("upstream_key", "ok")-ok0, c("upstream_key", "denied")-denied0)
	}
	if purposeLabel("") != "unscoped" || purposeLabel("weird") != "other" {
		t.Fatal("purpose label")
	}
}
