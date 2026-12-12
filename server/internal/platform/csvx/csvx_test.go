package csvx

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/httpx"
)

func TestText(t *testing.T) {
	for in, want := range map[string]string{"": "", "abc": "abc", "=1+1": "'=1+1", "+86": "'+86", "-x": "'-x", "@SUM": "'@SUM", "\tx": "'\tx", "中文": "中文"} {
		if got := Text(in); got != want {
			t.Fatalf("Text(%q) = %q want %q", in, got, want)
		}
	}
	if Yuan(-1_234_567, 6) != "-1.234567" || Yuan(12_345_678, 2) != "12.35" {
		t.Fatal("yuan")
	}
}

func TestCheckCap(t *testing.T) {
	if CheckCap(MaxRows) != nil {
		t.Fatal("exactly cap must pass")
	}
	var he *httpx.Error
	if err := CheckCap(MaxRows + 1); !errors.As(err, &he) || he.HTTPStatus() != 400 || !strings.Contains(he.Message, "分批导出") {
		t.Fatalf("over cap %v", err)
	}
}

func TestWriterStream(t *testing.T) {
	rec := httptest.NewRecorder()
	w := Start(rec, "a.csv", "明细.csv", []string{"列1", "列2"})
	for i := 0; i < FlushEvery+3; i++ {
		if err := w.Row("x", Int(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if !strings.HasPrefix(body, BOM+"列1,列2\n") || strings.Count(body, "\n") != FlushEvery+4 || w.Rows() != FlushEvery+3 {
		t.Fatalf("body lines %d", strings.Count(body, "\n"))
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, `filename="a.csv"`) || !strings.Contains(cd, "filename*=UTF-8''%E6%98%8E%E7%BB%86.csv") {
		t.Fatalf("disposition %s", cd)
	}
	if Time(time.Date(2026, 11, 17, 16, 0, 0, 0, time.UTC)) != "2026-11-18 00:00:00" {
		t.Fatal("beijing time")
	}
}
