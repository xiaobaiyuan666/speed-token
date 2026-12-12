package devseed

import (
	"context"
	"io"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/storage"
)

// 协议占位正文：缺的才写，已有的（运营上传过的）不覆盖。
func TestSeedAgreementContent(t *testing.T) {
	ctx := context.Background()
	st, err := storage.NewLocalDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Put(ctx, agreementSeeds[0].key, strings.NewReader("运营上传的正文"), 0); err != nil {
		t.Fatal(err)
	}
	n, err := seedAgreementContent(ctx, st)
	if err != nil || n != len(agreementSeeds)-1 {
		t.Fatalf("written %d err %v", n, err)
	}
	read := func(key string) string {
		rc, err := st.Open(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		b, _ := io.ReadAll(rc)
		return string(b)
	}
	if read(agreementSeeds[0].key) != "运营上传的正文" {
		t.Fatal("existing content overwritten")
	}
	if got := read(agreementSeeds[1].key); !strings.Contains(got, agreementSeeds[1].title) || !strings.Contains(got, "占位") {
		t.Fatalf("placeholder %q", got)
	}
	if n, err := seedAgreementContent(ctx, st); err != nil || n != 0 {
		t.Fatalf("second run %d %v", n, err)
	}
}
