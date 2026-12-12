package pricing_test

import (
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/pricing"
)

// 向量、重排模型只用输入价，输出价存 0、不校验。
func TestValidateEmbedLike(t *testing.T) {
	for _, kind := range []int16{enum.ModelEmbedding, enum.ModelRerank} {
		m := &pricing.Model{Code: "e", Kind: kind, Ref: money.Prices{In: 1_000_000}, CapRatio: 1_000_000, FloorRatio: 200_000}
		c, err := pricing.Validate(m, pricing.PriceInput{In: 500_000, Out: 0})
		if err != nil || c.Prices.In != 500_000 || c.Prices.Out != 0 || c.Prices.CacheRead != 500_000 || c.CacheSupported || c.BelowFloor {
			t.Fatalf("kind %d: %+v %v", kind, c, err)
		}
		// 卖家填了输出价也忽略
		if c, err := pricing.Validate(m, pricing.PriceInput{In: 500_000, Out: 9_000_000}); err != nil || c.Prices.Out != 0 {
			t.Fatalf("out ignored: %+v %v", c, err)
		}
		for _, bad := range []pricing.PriceInput{{In: 0}, {In: 1_000_100}, {In: 500_050}} {
			if _, err := pricing.Validate(m, bad); err == nil {
				t.Fatalf("%+v should fail", bad)
			}
		}
		if c, _ := pricing.Validate(m, pricing.PriceInput{In: 100_000}); !c.BelowFloor {
			t.Fatal("below floor flagged")
		}
	}
	chat := &pricing.Model{Code: "c", Ref: money.Prices{In: 1_000_000, Out: 2_000_000}, CapRatio: 1_000_000, FloorRatio: 200_000}
	if _, err := pricing.Validate(chat, pricing.PriceInput{In: 500_000}); err == nil {
		t.Fatal("chat still needs output price")
	}
}
