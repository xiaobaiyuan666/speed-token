package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/billing"
	"speedtoken/server/internal/engine"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 只模拟本地上游对应的一行引擎账单，保留按开始时间取半开区间、按调用 ID 匹配的语义。
type streamSpend struct{ engine.SpendLog }

func (s streamSpend) ByCallIDs(_ context.Context, calls []string) ([]engine.SpendLog, error) {
	if slices.Contains(calls, s.CallID) {
		return []engine.SpendLog{s.SpendLog}, nil
	}
	return nil, nil
}

func (s streamSpend) PullUsage(_ context.Context, from, to time.Time, _ string, _ int) ([]engine.UsageEvent, string, error) {
	if !s.StartTime.Before(from) && s.StartTime.Before(to) {
		return []engine.UsageEvent{s.Event()}, "", nil
	}
	return nil, "", nil
}

// 两段 HTTP 都走本机 TCP。买家收到首片后才推进业务时钟并放行上游尾片，
// 这样网关缓冲整段响应、提前记账或按结束日归账时测试都会失败。
func TestStreamAcrossShanghaiMidnight(t *testing.T) {
	w := newWorld(t)
	const model = "m-midnight"
	lst := w.simpleModel(model, "ok")
	uid, secret, kid := w.buyerKey(rich, keySpec{})
	w.exec(`INSERT INTO seller_profiles (user_id, status, hold_days) VALUES ($1, 2, 8)`, w.seller)
	w.exec(`INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status)
		VALUES ($1,1,0,80000,30000,now() - interval '1 day',2)`, ids.New())

	// 取本 UTC 日内的上海零点，计量与行情分区均已由测试迁移建立。
	today := time.Now().UTC()
	midnight := time.Date(today.Year(), today.Month(), today.Day()+1, 0, 0, 0, 0, clock.Shanghai).UTC()
	start, end := midnight.Add(-6*time.Minute), midnight.Add(4*time.Minute)
	first := start.Add(250 * time.Millisecond)
	clk := clock.NewFake(start)
	w.g.setNow(clk.Now)

	const usage = `{"prompt_tokens":12,"completion_tokens":20,"total_tokens":32,"prompt_tokens_details":{"cached_tokens":2}}`
	resume := make(chan struct{})
	finish := sync.OnceFunc(func() { close(resume) })
	upstreamID := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream  bool `json:"stream"`
			Options struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !req.Stream || !req.Options.IncludeUsage {
			http.Error(out, "missing stream usage", http.StatusBadRequest)
			return
		}
		callID := r.Header.Get(engine.HeaderCallID)
		upstreamID <- callID
		out.Header().Set("Content-Type", "text/event-stream")
		out.Header().Set(engine.HeaderCallID, callID)
		out.Header().Set(engine.HeaderModelID, lst.Ext)
		out.Header().Set(engine.HeaderResponseCost, "0.000184")
		send := func(s string) {
			fmt.Fprintf(out, "data: %s\n\n", s)
			out.(http.Flusher).Flush()
		}
		clk.Set(first)
		send(`{"id":"chat-midnight","choices":[{"index":0,"delta":{"content":"before"}}]}`)
		select {
		case <-resume:
		case <-r.Context().Done():
			return
		}
		send(`{"id":"chat-midnight","choices":[{"index":0,"delta":{"content":"after"},"finish_reason":"stop"}]}`)
		send(`{"id":"chat-midnight","choices":[],"usage":` + usage + `}`)
		send("[DONE]")
	}))
	defer upstream.Close()
	w.g.engine = upstream.URL
	gateway := httptest.NewServer(w.h)
	defer gateway.Close()
	defer finish()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	body, err := json.Marshal(chatBody(model, map[string]any{"stream": true}))
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", gateway.URL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := gateway.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") || !slices.Contains(resp.TransferEncoding, "chunked") {
		t.Fatalf("expected chunked SSE, status=%d encoding=%v", resp.StatusCode, resp.TransferEncoding)
	}
	callID := resp.Header.Get("X-ST-Request-Id")
	select {
	case id := <-upstreamID:
		if callID == "" || callID != id {
			t.Fatal("buyer and upstream call IDs must match")
		}
	case <-ctx.Done():
		t.Fatal("no upstream request received")
	}
	reader := bufio.NewReader(resp.Body)
	line, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(line, `"content":"before"`) || !clk.Now().Before(midnight) {
		t.Fatalf("first chunk before midnight: %q %v", line, err)
	}
	if n, err := FlushMeters(ctx, w.pool, w.rdb, "midnight"); err != nil || n != 0 {
		t.Fatalf("unfinished request was metered: n=%d err=%v", n, err)
	}
	clk.Set(end)
	finish()
	tail, err := io.ReadAll(reader)
	if err != nil || !bytes.Contains(tail, []byte(`"content":"after"`)) ||
		!bytes.HasSuffix(bytes.TrimSpace(tail), []byte("data: [DONE]")) || bytes.Contains(tail, []byte(`"usage"`)) {
		t.Fatalf("tail after midnight: %q %v", tail, err)
	}

	// 留一份原始计量用于重投。买家未请求返回 usage，网关仍须按尾片计量。
	msgs, err := w.rdb.XRange(ctx, meterStream, "-", "+").Result()
	if err != nil || len(msgs) != 1 {
		t.Fatalf("meter stream len=%d, err=%v", len(msgs), err)
	}
	spend := streamSpend{engine.SpendLog{RequestID: "chat-midnight", CallID: callID, ModelID: lst.Ext, ModelGroup: model,
		User: ids.Format(ids.User, uid), CallType: "acompletion", Status: "success", Spend: 0.000184, StartTime: start,
		EndTime: end, CompletionStartTime: &first, UsageObject: json.RawMessage(usage)}}
	svc := &billing.Service{DB: w.pool, Redis: w.rdb, Settings: w.d.Settings, Clock: clk, Spend: spend}
	ingest := func(want int) {
		t.Helper()
		if n, err := FlushMeters(ctx, w.pool, w.rdb, "midnight"); err != nil || n != 1 {
			t.Fatalf("flush meters n=%d err=%v", n, err)
		}
		if n, err := svc.PollMeters(ctx, 100); err != nil || n != want {
			t.Fatalf("poll meters n=%d want=%d err=%v", n, want, err)
		}
	}
	ingest(1)
	assertBill := func(status int16) {
		t.Helper()
		var n int
		err := w.pool.QueryRow(ctx, `SELECT count(*) FROM request_meters m
			JOIN usage_records u ON u.litellm_call_id = m.request_id
			JOIN settlement_entries e ON e.usage_record_id = u.id
			WHERE m.request_id = $1 AND m.is_stream AND m.usage_seen AND m.content_forwarded
			  AND m.created_at = $2 AND m.started_at = $2 AND m.ended_at = $3 AND m.billed_at IS NOT NULL
			  AND u.user_id = $4 AND u.api_key_id = $5 AND u.listing_id = $6 AND u.source = $7
			  AND u.is_stream AND u.request_time = $2 AND u.ended_at = $3 AND u.ttft_ms = 250 AND u.duration_ms = 600000
			  AND u.in_tokens = 10 AND u.cache_read_tokens = 2 AND u.out_tokens = 20
			  AND u.buyer_cost = 184 AND u.engine_cost = 184 AND u.billing_state = $8
			  AND e.gross_amount = 184 AND e.platform_fee = 15 AND e.seller_income = 169
			  AND e.release_at = $9 AND e.status = $10`, callID, start, end, uid, kid, lst.ID, enum.RecordFromGateway,
			enum.BillingCharged, end.Add(8*24*time.Hour), status).Scan(&n)
		if err != nil || n != 1 {
			t.Fatalf("matching bills for settlement status %d: n=%d err=%v", status, n, err)
		}
	}
	assertBill(enum.EntryBooked)

	// 日对账前重投同一条 Redis 数据，随后再投迟到的引擎回调。
	if err := w.rdb.XAdd(ctx, &redis.XAddArgs{Stream: meterStream, Values: msgs[0].Values}).Err(); err != nil {
		t.Fatal(err)
	}
	ingest(0)
	clk.Set(midnight.Add(3*time.Hour - time.Second))
	if st, err := svc.ReconcileDaily(ctx, false); err != nil || st.Scanned != 0 {
		t.Fatalf("premature reconciliation: %+v %v", st, err)
	}
	assertBill(enum.EntryBooked)
	clk.Advance(time.Second)
	if st, err := svc.ReconcileDaily(ctx, false); err != nil || st.Scanned != 1 || st.Backfilled != 0 || st.Mismatched != 0 {
		t.Fatalf("daily reconciliation: %+v %v", st, err)
	}
	assertBill(enum.EntryReconciled)
	callback := spend.Event()
	callback.Source, callback.Stream = "callback", true
	if err := svc.StoreCallback(ctx, []engine.UsageEvent{callback, callback}); err != nil {
		t.Fatal(err)
	}
	if n, err := svc.ProcessEvents(ctx, 100); err != nil || n != 2 {
		t.Fatalf("late callback processing: n=%d err=%v", n, err)
	}
	if st, err := svc.ReconcileDaily(ctx, true); err != nil || st.Scanned != 1 || st.Backfilled != 0 || st.Mismatched != 0 {
		t.Fatalf("repeated reconciliation: %+v %v", st, err)
	}
	assertBill(enum.EntryReconciled)
	var ok bool
	err = w.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM request_meters) = 1 AND (SELECT count(*) FROM usage_ingest_keys) = 1
		AND (SELECT count(*) FROM usage_records) = 1 AND (SELECT count(*) FROM settlement_entries) = 1
		AND (SELECT count(*) FROM reconcile_diffs) = 0
		AND (SELECT count(*) FROM reconcile_listing_gaps WHERE listing_id=$1 AND day=$2::date
			AND gateway_n=1 AND spendlogs_n=1 AND missing_n=0) = 1
		AND (SELECT cash_refundable FROM wallets WHERE user_id=$3) = $4
		AND (SELECT sum(amount) FROM wallet_transactions WHERE user_id=$3) = -184`,
		lst.ID, start.In(clock.Shanghai).Format("2006-01-02"), uid, rich-184).Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("daily attribution or charge count mismatch: %v", err)
	}

	// 用买家可见的接口确认跨日请求仅计入开始日。
	checkDay := func(at time.Time, want UsageLine) {
		t.Helper()
		day := at.In(clock.Shanghai).Format("2006-01-02")
		r := w.do("GET", "/v1/usage?start="+day+"&end="+day, nil, bearer(secret))
		var bill struct {
			Start, End string
			Totals     UsageLine
		}
		if r.Status != 200 || json.Unmarshal([]byte(r.Body), &bill) != nil ||
			bill.Start != day || bill.End != day || bill.Totals != want {
			t.Fatalf("usage on %s: %d %s, want %+v", day, r.Status, r.Body, want)
		}
	}
	checkDay(start, UsageLine{Requests: 1, Succeeded: 1, Delivered: 1, InTokens: 10, CacheRead: 2, OutTokens: 20, CostMicros: 184})
	checkDay(end, UsageLine{})
}
