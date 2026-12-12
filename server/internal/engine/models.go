package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
)

// LiteLLMParams 是 deployment 的 litellm_params。四项单价、weight、order 必须显式写，所以不加 omitempty。
type LiteLLMParams struct {
	Model                       string  `json:"model"`
	APIBase                     string  `json:"api_base,omitempty"`
	APIKey                      string  `json:"api_key,omitempty"`
	InputCostPerToken           float64 `json:"input_cost_per_token"`
	OutputCostPerToken          float64 `json:"output_cost_per_token"`
	CacheReadInputTokenCost     float64 `json:"cache_read_input_token_cost"`
	CacheCreationInputTokenCost float64 `json:"cache_creation_input_token_cost"`
	Weight                      int     `json:"weight"`
	Order                       int     `json:"order"`
	RPM                         int     `json:"rpm,omitempty"`
	TPM                         int     `json:"tpm,omitempty"`
	Timeout                     int     `json:"timeout,omitempty"`        // 秒，上限 600
	StreamTimeout               int     `json:"stream_timeout,omitempty"` // 首字超时，秒，默认 60
	MaxRetries                  *int    `json:"max_retries,omitempty"`
}

// ModelInfo 是 deployment 的 model_info。id 用 listing 的对外 ID（lst_xxx）；不放价格。
type ModelInfo struct {
	ID string `json:"id"`
	// 业务侧附带的标注，便于排障；引擎不使用
	STListingID string `json:"st_listing_id,omitempty"`
}

// Deployment 是一个要注册到引擎的 deployment。
type Deployment struct {
	ModelName     string        `json:"model_name"`
	LiteLLMParams LiteLLMParams `json:"litellm_params"`
	ModelInfo     ModelInfo     `json:"model_info"`
}

// DeploymentSpec 是业务侧描述一个 listing deployment 所需的全部输入。由 pricing/asset 模块组装、worker 的同步任务调用。
type DeploymentSpec struct {
	ListingID     string // 对外 ID，lst_xxx
	ModelCode     string // 平台统一模型名 = model_name
	Protocol      int16  // enum.ProtocolOpenAI / ProtocolAnthropic
	UpstreamModel string // 卖家上游实际模型名
	BaseURL       string // 已规范化并通过安全校验的接口地址（assets.base_url）
	APIKey        string // 解密后的卖家上游 Key，用完由调用方清零
	Prices        money.Prices
	Weight        int // ≥ 1
	RouteTier     int16
	RPM, TPM      int
	TimeoutSec    int
	StreamTimeout int
	MaxRetries    *int
	// Verify 为真时生成验真 deployment：model_name = __verify__/{listing_id}，model_info.id = v_{listing_id}（3.1）
	Verify bool
	// EgressBase 非空时（资产配了卖家出站代理）api_base 改走 egress 反向代理：EgressBase + 上游 base 的路径。
	// 由调用方按 ST_EGRESS_REVERSE_BASE_ENGINE 拼好 http://egress:4751/x/<资产>/<槽位>（proxyaddr.ReversePrefix）；
	// 上游的 scheme、主机、端口由 egress 路由表决定，不在 api_base 里。
	EgressBase string
	// Kind 是目录模型类型（enum.ModelChat / ModelEmbedding / ModelRerank；0 按对话）。
	// 重排模型的 provider 前缀用 hosted_vllm/（LiteLLM 的 openai/ 不支持 rerank；hosted_vllm 把 …/v1 拼成 …/v1/rerank，
	// 请求与响应是 Jina / vLLM 通用格式）；向量模型照用 openai/（…/v1/embeddings）。只对 OpenAI 协议资产有效。
	Kind int16
}

// VerifyModelName 返回验真 deployment 的 model_name。网关拒绝一切以 __ 开头的模型名。
func VerifyModelName(listingID string) string { return "__verify__/" + listingID }

// VerifyDeploymentID 返回验真 deployment 的 model_info.id。
func VerifyDeploymentID(listingID string) string { return "v_" + listingID }

// Build 把 DeploymentSpec 转成引擎 deployment（3.2（1）（6）（9））。
func Build(s DeploymentSpec) (Deployment, error) {
	if s.ListingID == "" || s.ModelCode == "" || s.UpstreamModel == "" || s.BaseURL == "" {
		return Deployment{}, errors.New("engine: listing、模型名、上游模型、接口地址必填")
	}
	if s.Weight < 1 {
		return Deployment{}, errors.New("engine: weight 至少为 1")
	}
	if s.RouteTier != enum.TierNormal && s.RouteTier != enum.TierFallback {
		return Deployment{}, errors.New("engine: route_tier 只能是 1 或 2")
	}
	var prefix, base string
	switch s.Protocol {
	case enum.ProtocolOpenAI:
		prefix = "openai/"
		base = strings.TrimRight(s.BaseURL, "/")
		if !strings.HasSuffix(base, "/v1") {
			// 3.2（9）：openai 协议的 api_base 规范化到 …/v1
			base += "/v1"
		}
	case enum.ProtocolAnthropic:
		prefix = "anthropic/"
		base = strings.TrimRight(s.BaseURL, "/")
		// LiteLLM 的 anthropic/ 前缀会自己在 api_base 后补 /v1/messages；
		// 卖家按习惯填 …/v1 时去掉，否则请求落到 …/v1/v1/messages（联调发现）。
		base = strings.TrimSuffix(base, "/v1")
	default:
		return Deployment{}, fmt.Errorf("engine: 未知协议 %d", s.Protocol)
	}
	if s.Kind == enum.ModelEmbedding || s.Kind == enum.ModelRerank {
		if s.Protocol != enum.ProtocolOpenAI {
			return Deployment{}, errors.New("engine: 向量、重排模型只支持 OpenAI 协议的资产")
		}
		if s.Kind == enum.ModelRerank {
			prefix = "hosted_vllm/"
		}
	}
	if s.EgressBase != "" {
		u, err := url.Parse(base)
		if err != nil || u.Host == "" {
			return Deployment{}, errors.New("engine: 接口地址格式不对")
		}
		eb, err := url.Parse(s.EgressBase)
		if err != nil || (eb.Scheme != "http" && eb.Scheme != "https") || eb.Host == "" || !strings.Contains(eb.Path, "/x/") {
			return Deployment{}, errors.New("engine: egress 反代地址格式不对")
		}
		base = strings.TrimRight(s.EgressBase, "/") + strings.TrimRight(u.EscapedPath(), "/")
	}
	timeout := s.TimeoutSec
	if timeout <= 0 || timeout > 600 {
		timeout = 600
	}
	st := s.StreamTimeout
	if st <= 0 {
		st = 60
	}
	d := Deployment{
		ModelName: s.ModelCode,
		LiteLLMParams: LiteLLMParams{
			Model:                       prefix + s.UpstreamModel,
			APIBase:                     base,
			APIKey:                      s.APIKey,
			InputCostPerToken:           money.EnginePerToken(s.Prices.In),
			OutputCostPerToken:          money.EnginePerToken(s.Prices.Out),
			CacheReadInputTokenCost:     money.EnginePerToken(s.Prices.CacheRead),
			CacheCreationInputTokenCost: money.EnginePerToken(s.Prices.CacheWrite),
			Weight:                      s.Weight,
			Order:                       int(s.RouteTier),
			RPM:                         s.RPM,
			TPM:                         s.TPM,
			Timeout:                     timeout,
			StreamTimeout:               st,
			MaxRetries:                  s.MaxRetries,
		},
		ModelInfo: ModelInfo{ID: s.ListingID, STListingID: s.ListingID},
	}
	if s.Verify {
		d.ModelName = VerifyModelName(s.ListingID)
		d.ModelInfo.ID = VerifyDeploymentID(s.ListingID)
	}
	return d, nil
}

// DeploymentInfo 是 /model/info 回读的结果（api_key 不回显）。
type DeploymentInfo struct {
	ModelName     string         `json:"model_name"`
	LiteLLMParams map[string]any `json:"litellm_params"`
	ModelInfo     map[string]any `json:"model_info"`
}

// ModelNew 注册 deployment（POST /model/new）。
func (c *Client) ModelNew(ctx context.Context, d Deployment) error {
	return c.do(ctx, http.MethodPost, "/model/new", nil, d, nil)
}

// ModelUpdate 修改 deployment（PATCH /model/{id}/update）。只改传入的字段；改价、改权重、改 order 用它。
// 引擎里的 id 是 model_info.id。
func (c *Client) ModelUpdate(ctx context.Context, id string, d Deployment) error {
	return c.do(ctx, http.MethodPatch, "/model/"+url.PathEscape(id)+"/update", nil, d, nil)
}

// ModelInfo 回读 deployment（GET /model/info?litellm_model_id=）。不存在返回 ErrNotFound。
func (c *Client) ModelInfo(ctx context.Context, id string) (*DeploymentInfo, error) {
	var out struct {
		Data []DeploymentInfo `json:"data"`
	}
	err := c.do(ctx, http.MethodGet, "/model/info", url.Values{"litellm_model_id": {id}}, nil, &out)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && (ae.Status == 404 || ae.Status == 400) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	for i := range out.Data {
		if fmt.Sprint(out.Data[i].ModelInfo["id"]) == id {
			return &out.Data[i], nil
		}
	}
	return nil, ErrNotFound
}

// ModelList 读出引擎里的全部 deployment（GET /model/info 不带 litellm_model_id）。只读，给每小时的挂牌核对用。
func (c *Client) ModelList(ctx context.Context) ([]DeploymentInfo, error) {
	var out struct {
		Data []DeploymentInfo `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/model/info", nil, nil, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

// Blocked 读 deployment 的屏蔽状态（model_info.blocked）。引擎没有回这个字段时 known 为假，调用方不据此判断。
func (d *DeploymentInfo) Blocked() (blocked, known bool) {
	b, ok := d.ModelInfo["blocked"].(bool)
	return b, ok
}

// ModelDelete 删除 deployment（POST /model/delete）。不存在视为成功（幂等）。
func (c *Client) ModelDelete(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodPost, "/model/delete", nil, map[string]string{"id": id}, nil)
	var ae *APIError
	if errors.As(err, &ae) && (ae.Status == 404 || (ae.Status == 400 && strings.Contains(strings.ToLower(ae.Message), "not found"))) {
		return nil
	}
	return err
}

// ModelBlock 屏蔽 deployment（被屏蔽的不再被选中）。网关拦截名单是第一道，不依赖它。
func (c *Client) ModelBlock(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/model/block", nil, map[string]string{"model_id": id}, nil)
}

// ModelUnblock 解除屏蔽。
func (c *Client) ModelUnblock(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/model/unblock", nil, map[string]string{"model_id": id}, nil)
}

// UpsertDeployment 注册或更新 deployment 并回读校验：存在则 PATCH，不存在则 /model/new。
// 回读不一致返回 *MismatchError（调用方应把 listing 标为同步失败，不放行）。
func (c *Client) UpsertDeployment(ctx context.Context, d Deployment) error {
	_, err := c.ModelInfo(ctx, d.ModelInfo.ID)
	switch {
	case errors.Is(err, ErrNotFound):
		if err := c.ModelNew(ctx, d); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if err := c.ModelUpdate(ctx, d.ModelInfo.ID, d); err != nil {
			return err
		}
	}
	got, err := c.ModelInfo(ctx, d.ModelInfo.ID)
	if err != nil {
		return fmt.Errorf("engine: 回读 %s: %w", d.ModelInfo.ID, err)
	}
	return VerifyDeployment(d, got)
}

// MismatchError 表示回读结果与写入不一致。
type MismatchError struct {
	ID     string
	Fields []string
}

func (e *MismatchError) Error() string {
	return fmt.Sprintf("engine: deployment %s 回读不一致: %s", e.ID, strings.Join(e.Fields, "; "))
}

// VerifyDeployment 校验回读结果：model_name、model_info.id、四项单价、weight、order、rpm、tpm，
// 以及 api_base（配了 / 去掉 / 换了出站代理时 api_base 在直连地址与 egress 反代地址之间切换，回读不一致不能放行；
// 末尾 / 不计）。
func VerifyDeployment(want Deployment, got *DeploymentInfo) error {
	var bad []string
	if got.ModelName != want.ModelName {
		bad = append(bad, fmt.Sprintf("model_name=%q want %q", got.ModelName, want.ModelName))
	}
	if id := fmt.Sprint(got.ModelInfo["id"]); id != want.ModelInfo.ID {
		bad = append(bad, fmt.Sprintf("model_info.id=%q want %q", id, want.ModelInfo.ID))
	}
	lp := got.LiteLLMParams
	priceChecks := []struct {
		key  string
		want float64
	}{
		{"input_cost_per_token", want.LiteLLMParams.InputCostPerToken},
		{"output_cost_per_token", want.LiteLLMParams.OutputCostPerToken},
		{"cache_read_input_token_cost", want.LiteLLMParams.CacheReadInputTokenCost},
		{"cache_creation_input_token_cost", want.LiteLLMParams.CacheCreationInputTokenCost},
	}
	for _, pc := range priceChecks {
		v, ok := num(lp[pc.key])
		if !ok || !floatEq(v, pc.want) {
			bad = append(bad, fmt.Sprintf("%s=%v want %v", pc.key, lp[pc.key], pc.want))
		}
	}
	intChecks := []struct {
		key  string
		want int
		opt  bool // 为 0 时允许缺省
	}{
		{"weight", want.LiteLLMParams.Weight, false},
		{"order", want.LiteLLMParams.Order, false},
		{"rpm", want.LiteLLMParams.RPM, true},
		{"tpm", want.LiteLLMParams.TPM, true},
	}
	for _, ic := range intChecks {
		v, ok := num(lp[ic.key])
		if ic.opt && ic.want == 0 && !ok {
			continue
		}
		if !ok || int(v) != ic.want {
			bad = append(bad, fmt.Sprintf("%s=%v want %d", ic.key, lp[ic.key], ic.want))
		}
	}
	if wb := strings.TrimRight(want.LiteLLMParams.APIBase, "/"); wb != "" {
		gb, _ := lp["api_base"].(string)
		if strings.TrimRight(gb, "/") != wb {
			bad = append(bad, fmt.Sprintf("api_base=%q want %q", gb, wb))
		}
	}
	if len(bad) > 0 {
		return &MismatchError{ID: want.ModelInfo.ID, Fields: bad}
	}
	return nil
}

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	default:
		return 0, false
	}
}

func floatEq(a, b float64) bool {
	if a == b {
		return true
	}
	return math.Abs(a-b) <= 1e-9*math.Max(math.Abs(a), math.Abs(b))
}
