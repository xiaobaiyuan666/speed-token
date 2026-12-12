package catalog

import (
	"context"
	"encoding/json"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
)

// Endpoint 是 official_endpoints 的一行。
type Endpoint struct {
	ID              int64
	Vendor          string
	Host            string
	Protocol        int16
	APIBase         string
	ProviderPrefix  string
	ModelCodes      []string
	Status          int16
	CreatedBy       *int64
	ReviewedBy      *int64
	PendingAction   *string
	PendingPayload  *EndpointState
	RequestedBy     *int64
	RequestedAt     *time.Time
	LastRequestedBy *int64
	ReviewedAt      *time.Time
	ReviewNote      *string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// EndpointState 是端点的可变字段，也是 pending_payload 的结构（复核通过后整体落到业务列）。
type EndpointState struct {
	Vendor         string   `json:"vendor"`
	Host           string   `json:"host"`
	Protocol       int16    `json:"protocol"`
	APIBase        string   `json:"api_base"`
	ProviderPrefix string   `json:"provider_prefix"`
	ModelCodes     []string `json:"model_codes"`
	Status         int16    `json:"status"`
}

func (e *Endpoint) state() EndpointState {
	return EndpointState{Vendor: e.Vendor, Host: e.Host, Protocol: e.Protocol, APIBase: e.APIBase,
		ProviderPrefix: e.ProviderPrefix, ModelCodes: append([]string{}, e.ModelCodes...), Status: e.Status}
}

const endpointCols = `id, vendor, host, protocol, api_base, provider_prefix, model_codes, status, created_by, reviewed_by,
	pending_action, pending_payload, requested_by, requested_at, last_requested_by, reviewed_at, review_note, created_at, updated_at`

func scanEndpoint(row pgx.Row) (*Endpoint, error) {
	var e Endpoint
	var payload []byte
	if err := row.Scan(&e.ID, &e.Vendor, &e.Host, &e.Protocol, &e.APIBase, &e.ProviderPrefix, &e.ModelCodes, &e.Status,
		&e.CreatedBy, &e.ReviewedBy, &e.PendingAction, &payload, &e.RequestedBy, &e.RequestedAt, &e.LastRequestedBy,
		&e.ReviewedAt, &e.ReviewNote, &e.CreatedAt, &e.UpdatedAt); err != nil {
		return nil, err
	}
	if len(payload) > 0 {
		var s EndpointState
		if err := json.Unmarshal(payload, &s); err != nil {
			return nil, err
		}
		e.PendingPayload = &s
	}
	if e.ModelCodes == nil {
		e.ModelCodes = []string{}
	}
	return &e, nil
}

// NormalizeHost 把主机名规范化成与 official_endpoints.host、assets.base_host 比对的形式：去空白、小写、去掉末尾的点。
// 不做 IDN 转换；调用方应传 URL 解析出的主机名（不含端口）。
func NormalizeHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

// OfficialEndpointFor 判定主机是否命中官方端点表（规范化后的主机名与任一启用行的 host 完全一致，不支持通配和后缀匹配；
// 路径、端口、协议、模型都不参与判定）。命中返回该行（同一主机有多行时优先与 protocol 相同的行，protocol 传 0 表示不限），
// 没命中返回 nil, nil。asset 上架、换地址时调用。
func OfficialEndpointFor(ctx context.Context, q db.Querier, host string, protocol int16) (*Endpoint, error) {
	e, err := scanEndpoint(q.QueryRow(ctx, `SELECT `+endpointCols+` FROM official_endpoints
		WHERE host = $1 AND status = $2 ORDER BY (protocol = $3) DESC, id LIMIT 1`, NormalizeHost(host), enum.EndpointEnabled, protocol))
	if db.IsNoRows(err) {
		return nil, nil
	}
	return e, err
}

// EnabledHosts 返回启用行的 host（去重、排序），给上游出站代理的允许名单（S3）。
func EnabledHosts(ctx context.Context, q db.Querier) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT host FROM official_endpoints WHERE status = $1 ORDER BY host`, enum.EndpointEnabled)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// EndpointsForModel 返回可挂该模型的启用端点（上架时带出推荐地址与协议；只用于推荐，不参与判定）。
func EndpointsForModel(ctx context.Context, q db.Querier, code string) ([]*Endpoint, error) {
	rows, err := q.Query(ctx, `SELECT `+endpointCols+` FROM official_endpoints WHERE status = $1 AND $2 = ANY (model_codes) ORDER BY vendor, host, protocol`,
		enum.EndpointEnabled, code)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Endpoint
	for rows.Next() {
		e, err := scanEndpoint(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

var (
	reHostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	rePrefix    = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
)

// validHost 校验官方主机名：小写域名，至少两段，不含端口、路径、通配，不能是 IP 字面量。
func validHost(h string) bool {
	if h == "" || len(h) > 253 || strings.ContainsAny(h, "/:*@ ") || net.ParseIP(h) != nil {
		return false
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if !reHostLabel.MatchString(l) {
			return false
		}
	}
	// 顶级域不能是纯数字
	return strings.Trim(labels[len(labels)-1], "0123456789") != ""
}

// validateEndpoint 校验端点的目标状态；返回给用户的说明。
func validateEndpoint(s *EndpointState) string {
	s.Vendor = strings.TrimSpace(s.Vendor)
	s.Host = NormalizeHost(s.Host)
	s.APIBase = strings.TrimSpace(s.APIBase)
	s.ProviderPrefix = strings.TrimSpace(s.ProviderPrefix)
	switch {
	case s.Vendor == "" || len([]rune(s.Vendor)) > 32:
		return "vendor 必填，最长 32 字"
	case !validHost(s.Host):
		return "host 必须是小写域名（不含协议、端口、路径和通配符，不能是 IP）"
	case !enum.Protocol(s.Protocol).Valid():
		return "protocol 取 openai 或 anthropic"
	case !enum.EndpointStatus(s.Status).Valid():
		return "status 取值不对"
	}
	if s.ProviderPrefix == "" {
		s.ProviderPrefix = enum.Protocol(s.Protocol).Code()
	}
	if !rePrefix.MatchString(s.ProviderPrefix) {
		return "provider_prefix 只能包含小写字母、数字、下划线"
	}
	u, err := url.Parse(s.APIBase)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "api_base 必须是不带参数的 https 地址"
	}
	if NormalizeHost(u.Hostname()) != s.Host {
		return "api_base 的主机名必须与 host 一致"
	}
	s.APIBase = strings.TrimRight(s.APIBase, "/")
	if len(s.ModelCodes) > 64 {
		return "model_codes 最多 64 个"
	}
	codes := []string{}
	for _, c := range s.ModelCodes {
		c = strings.TrimSpace(c)
		if !ValidModelCode(c) {
			return "model_codes 里有不合法的模型名"
		}
		if !slices.Contains(codes, c) {
			codes = append(codes, c)
		}
	}
	s.ModelCodes = codes
	return ""
}

// unknownModels 返回 codes 里目录中不存在的模型名。
func unknownModels(ctx context.Context, q db.Querier, codes []string) ([]string, error) {
	if len(codes) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, `SELECT c FROM unnest($1::text[]) c WHERE NOT EXISTS (SELECT 1 FROM models_catalog m WHERE m.model_code = c)`, codes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
