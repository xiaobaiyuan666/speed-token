package kycprovider

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestFakeFace(t *testing.T) {
	f := FakeFace{PublicBase: "http://x/"}
	ctx := context.Background()
	if _, err := f.StartFace(ctx, FaceRequest{RealName: "刷脸不可用", IDNo: "1"}); !errors.Is(err, ErrFaceUnavailable) {
		t.Fatalf("unavailable %v", err)
	}
	s, err := f.StartFace(ctx, FaceRequest{RealName: "张三", IDNo: "1"})
	if err != nil || !strings.HasPrefix(s.URL, "http://x/api/dev/kycface/fakeface-") {
		t.Fatalf("start %+v %v", s, err)
	}
	if ok, _ := f.QueryFace(ctx, s.CertifyID); ok {
		t.Fatal("not passed yet")
	}
	FakeFacePass(s.CertifyID)
	if ok, _ := f.QueryFace(ctx, s.CertifyID); !ok {
		t.Fatal("passed")
	}
	fail, _ := f.StartFace(ctx, FaceRequest{RealName: "刷脸失败", IDNo: "1"})
	FakeFacePass(fail.CertifyID)
	if ok, _ := f.QueryFace(ctx, fail.CertifyID); ok {
		t.Fatal("fail never passes")
	}
}
