package gateway

import (
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 按卖家声明的上下文长度 / 最大输出排除挂牌。

func TestLimitFilterPure(t *testing.T) {
	ls := []*Listing{
		{ID: 1, ShortCode: "aaaaaa"}, // 没声明：不限
		{ID: 2, ShortCode: "bbbbbb", DeclaredCtx: 1000, DeclaredMaxOut: 500},
		{ID: 3, ShortCode: "cccccc", DeclaredCtx: 8000, DeclaredMaxOut: 4000},
	}
	idsOf := func(c []*Listing) []int64 {
		var out []int64
		for _, l := range c {
			out = append(out, l.ID)
		}
		return out
	}
	if got, e := limitFilter(ls, enum.CallChat, 2000, 0); e != nil || len(got) != 2 || got[0].ID != 1 || got[1].ID != 3 {
		t.Fatalf("ctx: %v %v", idsOf(got), e)
	}
	if got, e := limitFilter(ls, enum.CallChat, 10, 1000); e != nil || len(got) != 2 || got[0].ID != 1 || got[1].ID != 3 {
		t.Fatalf("max out: %v %v", idsOf(got), e)
	}
	// 没给输出上限：不按声明最大输出筛
	if got, _ := limitFilter(ls, enum.CallChat, 10, 0); len(got) != 3 {
		t.Fatalf("no reqMax: %v", idsOf(got))
	}
	// 全部装不下：503 写明是哪一项
	if _, e := limitFilter(ls[1:], enum.CallChat, 9000, 0); e == nil || e.Code != httpx.CodeNoAvailableChannel || !strings.Contains(e.Message, "上下文长度（最大 8000）") {
		t.Fatalf("ctx err: %+v", e)
	}
	if _, e := limitFilter(ls[1:], enum.CallResponses, 10, 5000); e == nil || !strings.Contains(e.Message, "max_output_tokens = 5000") || !strings.Contains(e.Message, "最大输出（最大 4000）") {
		t.Fatalf("out err: %+v", e)
	}
	// 指定挂牌
	if e := pinnedLimitErr(ls[1], enum.CallChat, 10, 600); e == nil || e.Code != httpx.CodeInvalidRequest || !strings.Contains(e.Message, "bbbbbb") || !strings.Contains(e.Message, "500") {
		t.Fatalf("pinned out: %+v", e)
	}
	if e := pinnedLimitErr(ls[1], enum.CallChat, 1001, 0); e == nil || !strings.Contains(e.Message, "上下文长度为 1000") {
		t.Fatalf("pinned ctx: %+v", e)
	}
	if e := pinnedLimitErr(ls[0], enum.CallChat, 1<<30, 1<<30); e != nil {
		t.Fatalf("undeclared pinned: %+v", e)
	}
	// 向量、重排的声明上下文是单条上限，批量合计超过它也不排除、指定挂牌也不 400
	for _, ct := range []int16{enum.CallEmbeddings, enum.CallRerank} {
		if got, e := limitFilter(ls[1:], ct, 1<<20, 0); e != nil || len(got) != 2 {
			t.Fatalf("embed-like ctx filter ct=%d: %d %+v", ct, len(got), e)
		}
		if e := pinnedLimitErr(ls[1], ct, 1<<20, 0); e != nil {
			t.Fatalf("embed-like pinned ctx ct=%d: %+v", ct, e)
		}
	}
}

func TestDeclaredLimitRouting(t *testing.T) {
	w := newWorld(t)
	w.model(modelSpec{Code: "m-lim", MaxOutput: 8192})
	a := w.listing(listingSpec{Model: "m-lim", Seller: w.user()})
	b := w.listing(listingSpec{Model: "m-lim", Seller: w.user()})
	for _, l := range []testListing{a, b} {
		w.fe.add("m-lim", l, "ok")
	}
	w.exec(`UPDATE listings SET declared_max_output = 1000 WHERE id = $1`, a.ID)
	w.g.snaps.Invalidate()
	_, secret, _ := w.buyerKey(rich, keySpec{})
	big := map[string]any{"max_tokens": 2000}
	for i := 0; i < 8; i++ {
		r := w.do("POST", "/v1/chat/completions", chatBody("m-lim", big), bearer(secret))
		if r.Status != 200 || w.listingOf(r) != b.Short {
			t.Fatalf("max_tokens 2000 must avoid listing declaring 1000: %d %s %s", r.Status, w.listingOf(r), r.Body)
		}
	}
	// 小请求两个都能选（至少不报错）
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-lim", map[string]any{"max_tokens": 500}), bearer(secret)); r.Status != 200 {
		t.Fatalf("small: %d %s", r.Status, r.Body)
	}
	// 指定挂牌装不下 → 400 说明声明值
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-lim@"+a.Short, big), bearer(secret)); r.Status != 400 ||
		!strings.Contains(r.Body, "invalid_request") || !strings.Contains(r.Body, "最大输出为 1000") {
		t.Fatalf("pinned: %d %s", r.Status, r.Body)
	}
	// 上下文：输入超过两个挂牌的声明 → 503 写明上下文长度
	w.exec(`UPDATE listings SET declared_context_len = 3 WHERE model_code = 'm-lim'`)
	w.g.snaps.Invalidate()
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-lim", nil), bearer(secret)); r.Status != 503 || !strings.Contains(r.Body, "上下文长度") {
		t.Fatalf("ctx all: %d %s", r.Status, r.Body)
	}
	// 只有 a 装不下 → 只选 b
	w.exec(`UPDATE listings SET declared_context_len = NULL WHERE id = $1`, b.ID)
	w.g.snaps.Invalidate()
	for i := 0; i < 4; i++ {
		if r := w.do("POST", "/v1/chat/completions", chatBody("m-lim", nil), bearer(secret)); r.Status != 200 || w.listingOf(r) != b.Short {
			t.Fatalf("ctx one: %d %s", r.Status, w.listingOf(r))
		}
	}
	// 全部最大输出都不够 → 503 写明最大输出
	w.exec(`UPDATE listings SET declared_max_output = 1000, declared_context_len = NULL WHERE model_code = 'm-lim'`)
	w.g.snaps.Invalidate()
	if r := w.do("POST", "/v1/chat/completions", chatBody("m-lim", big), bearer(secret)); r.Status != 503 || !strings.Contains(r.Body, "最大输出") {
		t.Fatalf("out all: %d %s", r.Status, r.Body)
	}
}
