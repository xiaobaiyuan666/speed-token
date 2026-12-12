package verification

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/money"
)

// 卖家自测（卖家不能买自己的挂牌，测试走探针通道，不扣费、不结算，每个 listing 每日 self_test_daily_max 次）。
// api 进程入队，probe 进程的 verification.run 执行；接口等待最多 SelfTestWait 后返回结果或排队状态。

// SelfTestResult 是自测结果（verification_self_tests.result）。输出是卖家自己上游的回答，只保留 24 小时。
type SelfTestResult struct {
	OK           bool   `json:"ok"`
	StatusCode   int    `json:"status_code"`
	Reason       string `json:"reason"`
	ReasonText   string `json:"reason_text"`
	TTFTMs       int64  `json:"ttft_ms"`
	DurationMs   int64  `json:"duration_ms"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	CacheRead    int64  `json:"cache_read_tokens"`
	CacheWrite   int64  `json:"cache_write_tokens"`
	HasUsage     bool   `json:"has_usage"`
	ResponseID   string `json:"response_id"`
	Output       string `json:"output,omitempty"`
	CallID       string `json:"call_id"`
}

// ProcessSelfTests 领取并执行排队的自测，并清理 24 小时前的自测内容。
func (s *Service) ProcessSelfTests(ctx context.Context) (int, error) {
	s.init()
	if s.Prober == nil {
		return 0, errors.New("verification: 当前进程没有探针通道")
	}
	if _, err := s.DB.Exec(ctx, `UPDATE verification_self_tests SET prompt = NULL, result = result - 'output'
		WHERE created_at < now() - interval '24 hours' AND (prompt IS NOT NULL OR result ? 'output')`); err != nil {
		return 0, err
	}
	type job struct {
		id, listing int64
		stream      bool
		prompt      string
	}
	var jobs []job
	err := db.InTx(ctx, s.DB, func(tx pgx.Tx) error {
		jobs = nil
		rows, err := tx.Query(ctx, `
			SELECT id, listing_id, stream, COALESCE(prompt, '') FROM verification_self_tests
			 WHERE state = 1 OR (state = 2 AND lease_until < now())
			 ORDER BY created_at LIMIT 10 FOR UPDATE SKIP LOCKED`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var j job
			if err := rows.Scan(&j.id, &j.listing, &j.stream, &j.prompt); err != nil {
				rows.Close()
				return err
			}
			jobs = append(jobs, j)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, j := range jobs {
			if _, err := tx.Exec(ctx, `UPDATE verification_self_tests SET state = 2, lease_until = now() + interval '3 minutes' WHERE id = $1`, j.id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, j := range jobs {
		j := j
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			cctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if err := s.runSelfTest(cctx, j.id, j.listing, j.stream, j.prompt); err != nil {
				s.Log.Error("verification: 自测执行失败", "self_test", j.id, "err", err)
			}
		}()
	}
	return len(jobs), nil
}

func (s *Service) runSelfTest(ctx context.Context, id, listingID int64, stream bool, prompt string) error {
	l, err := loadListing(ctx, s.DB, listingID)
	if err != nil {
		return err
	}
	if prompt == "" {
		prompt = "你好，请用一句话介绍你自己。"
	}
	res := s.Prober.Call(ctx, ProbeRequest{Check: CheckSelfTest, Model: l.PublicID(), Protocol: l.Protocol, Kind: l.ModelKind,
		Messages: []Message{{Role: "user", Content: prompt}}, MaxTokens: 256, Stream: stream, Timeout: 90 * time.Second})
	var cost money.Micros
	if res.HasUsage {
		cost, _ = money.Cost(res.Usage.Tokens(), l.Prices)
	}
	if err := insertProbeCall(ctx, s.DB, probeCall{ListingID: l.ID, SellerID: l.SellerID, SelfTestID: id, Purpose: PurposeSelfTest, Check: CheckSelfTest,
		ViaEngine: true, Stream: stream, Res: res, PriceID: l.PriceID, Cost: cost, Settle: false}); err != nil {
		return err
	}
	out := SelfTestResult{OK: res.OK, StatusCode: res.Status, Reason: res.Reason, ReasonText: ReasonText(res.Reason),
		TTFTMs: res.TTFT.Milliseconds(), DurationMs: res.Duration.Milliseconds(), InputTokens: res.Usage.InputTokens, OutputTokens: res.Usage.OutputTokens,
		CacheRead: res.Usage.CacheReadTokens, CacheWrite: res.Usage.CacheWriteTokens, HasUsage: res.HasUsage, ResponseID: res.RespID,
		Output: clip(res.Text, 2000), CallID: res.CallID}
	state := int16(3)
	if res.Reason == ReasonChannel {
		state = 4
	}
	b, _ := json.Marshal(out)
	_, err = s.DB.Exec(ctx, `UPDATE verification_self_tests SET state = $2, result = $3, finished_at = now(), lease_until = NULL WHERE id = $1`, id, state, b)
	return err
}
