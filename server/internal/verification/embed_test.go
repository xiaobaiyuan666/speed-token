package verification

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/tokencount"
)

// 向量、重排模型的验真（embed.go）。

func TestEmbedScopeChecksAndGroups(t *testing.T) {
	full := embedScopeChecks(ScopeFull)
	if strings.Join(full, ",") != "V0-2,V1-E,V1-D,V4-E" {
		t.Fatalf("full %v", full)
	}
	if g := groupsOf(full); len(g) != 3 || g[0] != GroupAddress || g[1] != GroupConnect || g[2] != GroupMetering {
		t.Fatalf("groups %v", g)
	}
	if strings.Join(embedScopeChecks(ScopeIdentity), ",") != "V1-E,V1-D" || strings.Join(embedScopeChecks(ScopeMeter), ",") != "V1-E,V4-E" ||
		strings.Join(embedScopeChecks(ScopeOfficialToken), ",") != "V1-E" {
		t.Fatal("sampling scopes")
	}
}

func TestVectorAndRerankShape(t *testing.T) {
	if d, ok := vectorsOK([][]float64{{0.1, 0.2}, {0.3, -0.1}}); d != 2 || !ok {
		t.Fatal("ok vectors")
	}
	if d, _ := vectorsOK([][]float64{{0.1, 0.2}, {0.3}}); d != -1 {
		t.Fatal("mismatched dims")
	}
	if _, ok := vectorsOK([][]float64{{0, 0}}); ok {
		t.Fatal("all-zero vector should fail")
	}
	if _, ok := vectorsOK([][]float64{{math.NaN()}}); ok {
		t.Fatal("NaN should fail")
	}
	if !rerankOK([]int{2, 0}, []float64{0.9, 0.1}, 3, 2) || rerankOK([]int{2, 2}, []float64{1, 1}, 3, 0) ||
		rerankOK([]int{3}, []float64{1}, 3, 0) || rerankOK([]int{0, 1, 2}, []float64{1, 1, 1}, 3, 2) || rerankOK(nil, nil, 3, 0) {
		t.Fatal("rerankOK")
	}
	b := make([]byte, 8)
	binary.LittleEndian.PutUint32(b, math.Float32bits(0.5))
	binary.LittleEndian.PutUint32(b[4:], math.Float32bits(-1))
	v, ok := decodeVector(json.RawMessage(`"` + base64.StdEncoding.EncodeToString(b) + `"`))
	if !ok || len(v) != 2 || v[0] != 0.5 || v[1] != -1 {
		t.Fatalf("base64 vector %v %v", v, ok)
	}
	if n := embedPlatformIn(tokencount.Coef{}, ProbeRequest{Kind: enum.ModelEmbedding, Input: []string{"hello world"}}); n <= 0 {
		t.Fatal("platform count")
	}
}

// fakeEmbedEngine 模拟引擎的 /v1/embeddings、/v1/rerank（行为：ok / baddim / nousage / inflate / e500 / same）。
func fakeEmbedEngine(t *testing.T, beh string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Input     []string `json:"input"`
			Query     string   `json:"query"`
			Documents []string `json:"documents"`
			TopN      int      `json:"top_n"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if beh == "e500" {
			w.WriteHeader(500)
			fmt.Fprint(w, `{"error":{"message":"litellm.InternalServerError: boom","type":"internal_server_error","code":"500"}}`)
			return
		}
		mult := int64(1)
		if beh == "inflate" {
			mult = 5
		}
		count := func(s string) int64 {
			return embedPlatformIn(tokencount.Coef{}, ProbeRequest{Kind: enum.ModelEmbedding, Input: []string{s}})
		}
		switch r.URL.Path {
		case "/v1/embeddings":
			var data []map[string]any
			var in int64
			for i, s := range req.Input {
				d := 8
				if beh == "baddim" && i > 0 {
					d = 7
				}
				v := make([]float64, d)
				for j := range v {
					v[j] = float64((len(s)*(j+3)+i*7)%11) / 10
					if beh == "same" {
						v[j] = 0.1 * float64(j+1)
					}
				}
				v[0] += 0.01
				data = append(data, map[string]any{"object": "embedding", "index": i, "embedding": v})
				in += count(s)
			}
			out := map[string]any{"object": "list", "model": "x", "data": data}
			if beh != "nousage" {
				out["usage"] = map[string]any{"prompt_tokens": in * mult, "total_tokens": in * mult}
			}
			_ = json.NewEncoder(w).Encode(out)
		case "/v1/rerank":
			n := len(req.Documents)
			if req.TopN > 0 && req.TopN < n {
				n = req.TopN
			}
			var res []map[string]any
			for i := 0; i < n; i++ {
				res = append(res, map[string]any{"index": i, "relevance_score": 1 - float64(i)*0.1})
			}
			in := count(req.Query)
			for _, d := range req.Documents {
				in += count(d)
			}
			meta := map[string]any{"billed_units": map[string]any{"total_tokens": in * mult}, "tokens": map[string]any{"input_tokens": in * mult}}
			if beh == "nousage" {
				meta = map[string]any{"billed_units": map[string]any{"search_units": 1}, "tokens": map[string]any{"input_tokens": 0}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "rr", "results": res, "meta": meta})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestEmbedListingVerification(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	cases := []struct {
		name      string
		kind      int16
		beh       string
		wantVerd  int16
		group     Group
		reason    string
		wantCalls int32
	}{
		{"embedding pass", enum.ModelEmbedding, "ok", enum.VerdictPass, "", "", 2},
		{"rerank pass", enum.ModelRerank, "ok", enum.VerdictPass, "", "", 2},
		{"embedding baddim", enum.ModelEmbedding, "baddim", enum.VerdictFail, GroupConnect, ReasonBadResponse, 2},
		{"embedding same vectors", enum.ModelEmbedding, "same", enum.VerdictFail, GroupConnect, ReasonBadResponse, 2},
		{"embedding nousage", enum.ModelEmbedding, "nousage", enum.VerdictFail, GroupMetering, ReasonNoUsage, 2},
		{"rerank nousage", enum.ModelRerank, "nousage", enum.VerdictFail, GroupMetering, ReasonNoUsage, 2},
		{"embedding inflate", enum.ModelEmbedding, "inflate", enum.VerdictFail, GroupMetering, ReasonUsageInflated, 2},
		{"rerank e500", enum.ModelRerank, "e500", enum.VerdictFail, GroupConnect, ReasonUpstream, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, pool, enum.ListingVerifying, nil, nil)
			mustExec(t, pool, `UPDATE models_catalog SET kind = $2 WHERE model_code = $1`, f.model, c.kind)
			srv := fakeEmbedEngine(t, c.beh)
			s, _ := newTestService(t, pool, NewEngineProber(srv.URL, "sk-verify-test"))
			id, err := StartListingVerification(ctx, pool, f.listingID, 0, f.sellerID)
			if err != nil {
				t.Fatal(err)
			}
			runAll(t, s)
			r, err := getReport(ctx, pool, id)
			if err != nil {
				t.Fatal(err)
			}
			if r.State != StateFinished || r.Verdict == nil || *r.Verdict != c.wantVerd {
				t.Fatalf("state %v verdict %v groups %+v", r.State, r.Verdict, r.Items.Groups)
			}
			// 对话专用的组一律未执行
			for _, g := range []Group{GroupStream, GroupCapability, GroupLongContext, GroupIdentity} {
				if groupStatusOf(r, g) != StSkipped {
					t.Errorf("group %s = %s", g, groupStatusOf(r, g))
				}
			}
			if c.wantVerd == enum.VerdictPass {
				for _, g := range []Group{GroupAddress, GroupConnect, GroupMetering} {
					if groupStatusOf(r, g) != StPass {
						t.Errorf("group %s = %s %+v", g, groupStatusOf(r, g), r.Items.Groups[g])
					}
				}
				if st, _, _, _ := f.listing(t); st != enum.ListingPendingReview {
					t.Fatalf("listing status %d", st)
				}
				if r.CostMicros <= 0 {
					t.Fatalf("probe cost %d", r.CostMicros)
				}
			} else if gr := r.Items.Groups[c.group]; gr.Status != StFail || gr.Reason != c.reason {
				t.Fatalf("group %s: %+v", c.group, gr)
			}
			var n int32
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM verification_probe_calls WHERE report_id = $1`, id).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != c.wantCalls || n != r.ProbeCalls {
				t.Fatalf("probe calls %d (report %d) want %d", n, r.ProbeCalls, c.wantCalls)
			}
		})
	}
}

// 探活按类型调 /v1/embeddings（不是 chat）。
func TestEmbedLivenessUsesEmbeddings(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"list","data":[{"index":0,"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`)
	}))
	defer srv.Close()
	p := NewEngineProber(srv.URL, "k")
	res := p.Call(context.Background(), ProbeRequest{Check: CheckLiveness, Model: "lst_x", Kind: enum.ModelEmbedding,
		Messages: []Message{{Role: "user", Content: "ping"}}, MaxTokens: 1})
	if !res.OK || !res.HasUsage || res.Usage.InputTokens != 3 || len(res.Vectors) != 1 || len(paths) != 1 || paths[0] != "/v1/embeddings" {
		t.Fatalf("res %+v paths %v", res, paths)
	}
}
