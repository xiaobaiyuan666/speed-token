package wechatpay

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// 验签失败计数的已知（kind, reason）组合在进程启动时就以 0 出现，第一次失败 increase() 才算得出 0 → 1。
func TestVerifyFailedSeriesPrecreated(t *testing.T) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(verifyFailedTotal)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			var kind, reason string
			for _, lp := range m.GetLabel() {
				switch lp.GetName() {
				case "kind":
					kind = lp.GetValue()
				case "reason":
					reason = lp.GetValue()
				}
			}
			have[kind+"/"+reason] = true
		}
	}
	for _, k := range []string{"pay", "refund"} {
		for _, r := range []string{ReasonSignature, ReasonTimestamp, ReasonMerchantMismatch, ReasonDecrypt, ReasonSignTest, ReasonUnknownSerial} {
			if !have[k+"/"+r] {
				t.Errorf("series kind=%s reason=%s not pre-created", k, r)
			}
		}
	}
}
