// tokeneval 是真实分词器的离线评估：读业务库里已存的验真基线分词样本（只读），对每个候选分词器拟合格式常数、算留一误差，
// 打印选择结果。不调用任何上游。
//
//	ST_DB_URL=... go run ./cmd/tokeneval [-models a,b] [-tol 50000]
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/tokencount"
	"speedtoken/server/internal/verification"
)

func main() {
	models := flag.String("models", "gpt-6-luna,gpt-6-astra,deepseek-chat,deepseek-v4.1-flash-xby,deepseek-v4.1-flash-uncensored", "逗号分隔的模型")
	tol := flag.Int64("tol", 50_000, "容差（ppm）")
	asJSON := flag.Bool("json", false, "输出 JSON")
	flag.Parse()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("ST_DB_URL"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect:", err)
		os.Exit(1)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, `SELECT b.model_code, b.version, b.tokenizer_samples, COALESCE(m.baseline_version = b.version, false)
		FROM verification_baselines b LEFT JOIN models_catalog m ON m.model_code = b.model_code
		WHERE b.model_code = ANY($1) ORDER BY b.model_code, b.collected_at`, strings.Split(*models, ","))
	if err != nil {
		fmt.Fprintln(os.Stderr, "query:", err)
		os.Exit(1)
	}
	type out struct {
		Model   string                  `json:"model"`
		Version string                  `json:"version"`
		Active  bool                    `json:"active"`
		Missing []string                `json:"missing_refs,omitempty"`
		Fit     tokencount.TokenizerFit `json:"tokenizer"`
	}
	var res []out
	for rows.Next() {
		var o out
		var raw []byte
		if err := rows.Scan(&o.Model, &o.Version, &raw, &o.Active); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		var samples map[string]verification.SampleCount
		if err := json.Unmarshal(raw, &samples); err != nil {
			fmt.Fprintln(os.Stderr, o.Model, o.Version, err)
			continue
		}
		o.Fit, o.Missing = verification.EvalTokenizers(samples, tokencount.FitOptions{TolerancePPM: *tol})
		o.Fit.Residuals = nil
		res = append(res, o)
	}
	if *asJSON {
		_ = json.NewEncoder(os.Stdout).Encode(res)
		return
	}
	for _, o := range res {
		act := ""
		if o.Active {
			act = "（当前）"
		}
		sel := o.Fit.Name
		if sel == "" {
			sel = "无"
		}
		fmt.Printf("%s %s%s 样本 %d 判定 %d → 选中 %s（+%d/条 %+d/次，留一最大 %.1f%%）\n", o.Model, o.Version, act, o.Fit.Samples, o.Fit.Evaluated, sel,
			o.Fit.PerMessage, o.Fit.Base, float64(o.Fit.ErrPPM)/1e4)
		for _, c := range o.Fit.Candidates {
			fmt.Printf("    %-12s +%d/条 %+d/次  留一最大 %6.1f%%  样本内最大 %6.1f%%  平均 %5.1f%%  %v %s\n", c.Name, c.PerMessage, c.Base,
				float64(c.ErrPPM)/1e4, float64(c.InSampleMaxPPM)/1e4, float64(c.MeanErrPPM)/1e4, c.OK, c.Note)
		}
		if len(o.Missing) > 0 {
			fmt.Printf("    找不到原文：%v\n", o.Missing)
		}
	}
}
