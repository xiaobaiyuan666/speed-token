// Package devseed 写入开发环境的种子数据（seed 子命令）：模型目录、官方端点表、超管账号、平台默认服务费规则、
// 协议与隐私披露的占位版本、行情汇总空行。可重复执行：已存在的行不覆盖（运营在管理端改过的不会被冲掉）。
//
// 系统设置默认值与平台科目不在这里，在 migrations/archive/0002_defaults.sql（生产也需要）。
// 参考价是示例数据：境外模型按示例汇率 7.2 把美元公开价折成人民币，以厂商官网为准。
package devseed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/moderation/keyword"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/storage"
)

type model struct {
	code, name, vendor string
	origin             int16
	aliases            []string
	// 参考价，元 / 百万 token（人民币，已折算）
	in, out, cacheRead, cacheWrite string
	currency                       string
	fx                             *float64
	ctxLen, maxOut                 int
	countMethod                    int16
	tokenizer                      string
	caps                           map[string]bool
}

var fx = 7.2

// Models 是开发环境的模型目录（包含 8 个示例模型）。
var models = []model{
	{code: "claude-sonnet-4", name: "Claude Sonnet 4", vendor: "Anthropic", origin: enum.OriginOverseas,
		aliases: []string{"claude-sonnet-4-20250514", "claude-sonnet-4-0"},
		in:      "21.6", out: "108", cacheRead: "2.16", cacheWrite: "27", currency: "USD", fx: &fx,
		ctxLen: 200000, maxOut: 64000, countMethod: enum.CountRatio,
		caps: map[string]bool{"stream": true, "tools": true, "vision": true, "messages_native": true}},
	{code: "claude-opus-4", name: "Claude Opus 4", vendor: "Anthropic", origin: enum.OriginOverseas,
		aliases: []string{"claude-opus-4-20250514", "claude-opus-4-0"},
		in:      "108", out: "540", cacheRead: "10.8", cacheWrite: "135", currency: "USD", fx: &fx,
		ctxLen: 200000, maxOut: 32000, countMethod: enum.CountRatio,
		caps: map[string]bool{"stream": true, "tools": true, "vision": true, "messages_native": true}},
	{code: "gpt-4o", name: "GPT-4o", vendor: "OpenAI", origin: enum.OriginOverseas,
		aliases: []string{"gpt-4o-2024-08-06", "gpt-4o-2024-11-20"},
		in:      "18", out: "72", cacheRead: "9", cacheWrite: "18", currency: "USD", fx: &fx,
		ctxLen: 128000, maxOut: 16384, countMethod: enum.CountTokenizer, tokenizer: "o200k_base",
		caps: map[string]bool{"stream": true, "tools": true, "vision": true, "messages_native": false}},
	{code: "gpt-4.1", name: "GPT-4.1", vendor: "OpenAI", origin: enum.OriginOverseas,
		aliases: []string{"gpt-4.1-2025-04-14"},
		in:      "14.4", out: "57.6", cacheRead: "3.6", cacheWrite: "14.4", currency: "USD", fx: &fx,
		ctxLen: 1047576, maxOut: 32768, countMethod: enum.CountTokenizer, tokenizer: "o200k_base",
		caps: map[string]bool{"stream": true, "tools": true, "vision": true, "messages_native": false}},
	{code: "gemini-2.5-pro", name: "Gemini 2.5 Pro", vendor: "Google", origin: enum.OriginOverseas,
		in: "9", out: "72", cacheRead: "2.232", cacheWrite: "9", currency: "USD", fx: &fx,
		ctxLen: 1048576, maxOut: 65536, countMethod: enum.CountRatio,
		caps: map[string]bool{"stream": true, "tools": true, "vision": true, "messages_native": false}},
	{code: "deepseek-chat", name: "DeepSeek-V3", vendor: "DeepSeek", origin: enum.OriginDomestic,
		aliases: []string{"deepseek-v3"},
		in:      "2", out: "8", cacheRead: "0.5", cacheWrite: "2", currency: "CNY",
		ctxLen: 128000, maxOut: 8192, countMethod: enum.CountTokenizer, tokenizer: "deepseek-v3",
		caps: map[string]bool{"stream": true, "tools": true, "vision": false, "messages_native": false}},
	{code: "qwen-max", name: "通义千问 Max", vendor: "阿里云", origin: enum.OriginDomestic,
		in: "2.4", out: "9.6", cacheRead: "2.4", cacheWrite: "2.4", currency: "CNY",
		ctxLen: 32768, maxOut: 8192, countMethod: enum.CountTokenizer, tokenizer: "qwen",
		caps: map[string]bool{"stream": true, "tools": true, "vision": false, "messages_native": false}},
	{code: "glm-4-plus", name: "GLM-4-Plus", vendor: "智谱", origin: enum.OriginDomestic,
		in: "5", out: "5", cacheRead: "5", cacheWrite: "5", currency: "CNY",
		ctxLen: 128000, maxOut: 4096, countMethod: enum.CountTokenizer, tokenizer: "glm-4",
		caps: map[string]bool{"stream": true, "tools": true, "vision": false, "messages_native": false}},
}

type endpoint struct {
	vendor, host string
	protocol     int16
	apiBase      string
	prefix       string
	models       []string
}

// 官方端点表（只看主机名完全一致）。境外厂商主机照常收录（启用前需确认数据出境要求与网络可达性）。
var endpoints = []endpoint{
	{"OpenAI", "api.openai.com", enum.ProtocolOpenAI, "https://api.openai.com/v1", "openai", []string{"gpt-4o", "gpt-4.1"}},
	{"Anthropic", "api.anthropic.com", enum.ProtocolAnthropic, "https://api.anthropic.com", "anthropic", []string{"claude-sonnet-4", "claude-opus-4"}},
	{"Google", "generativelanguage.googleapis.com", enum.ProtocolOpenAI, "https://generativelanguage.googleapis.com/v1beta/openai", "openai", []string{"gemini-2.5-pro"}},
	{"DeepSeek", "api.deepseek.com", enum.ProtocolOpenAI, "https://api.deepseek.com/v1", "openai", []string{"deepseek-chat"}},
	{"阿里云", "dashscope.aliyuncs.com", enum.ProtocolOpenAI, "https://dashscope.aliyuncs.com/compatible-mode/v1", "openai", []string{"qwen-max"}},
	{"智谱", "open.bigmodel.cn", enum.ProtocolOpenAI, "https://open.bigmodel.cn/api/paas/v4", "openai", []string{"glm-4-plus"}},
}

// Options 是 seed 的输入。
type Options struct {
	AdminUsername string
	AdminPassword string
	// Store 不为空时，把协议占位正文写进对象存储（只补不存在的键，运营上传过的不覆盖），
	// 否则 GET /api/agreements/{id}/content 返回 404「协议正文尚未上传」。
	Store storage.Store
}

// agreementSeeds 是协议占位版本：正文需律师审定，开发环境用占位文案。
// clauses 是正文里引用的补充条款占位（{{clause.键名}}，文案在系统设置 agreement_clauses，待律师复核）。
var agreementSeeds = []struct {
	kind    int16
	key     string
	title   string
	clauses []string
}{
	{enum.AgreementUserService, "dev/agreements/user-service-dev.md", "SpeedToken 用户服务协议", []string{"ai_content_label"}},
	{enum.AgreementSeller, "dev/agreements/seller-dev.md", "SpeedToken 卖家服务协议", []string{"tax_reporting"}},
	{enum.AgreementPrivacy, "dev/agreements/privacy-dev.md", "SpeedToken 隐私政策", []string{"sensitive_pi", "tax_reporting", "content_safety"}},
	{enum.AgreementPlatformProcurement, "dev/agreements/platform-procurement-dev.md", "SpeedToken 平台采购协议", nil}, // 供应商签署
}

func agreementPlaceholder(title string, clauses []string) string {
	b := "# " + title + "（开发环境占位版本 dev-1）\n\n" +
		"本文是开发环境的占位正文，用于联调协议弹窗与签署流程，不具备法律效力。正式文本由法务审定后，由运营在管理端「公告与协议」登记新版本。\n\n" +
		// 全部协议写明运营主体（签约方）；占位由 GET /api/agreements/{id}/content 按系统设置 operator_entity 渲染
		"## 运营主体\n\n本协议的签约方为 {{operator.name}}（统一社会信用代码 {{operator.uscc}}，住所 {{operator.address}}，" +
		"联系电话 {{operator.phone}}，邮箱 {{operator.email}}）。\n"
	for _, c := range clauses {
		b += "\n{{clause." + c + "}}\n"
	}
	return b
}

// seedAgreementContent 给缺正文的占位协议写入对象存储。
func seedAgreementContent(ctx context.Context, st storage.Store) (int, error) {
	n := 0
	for _, a := range agreementSeeds {
		rc, err := st.Open(ctx, a.key)
		if err == nil {
			rc.Close()
			continue
		}
		if !errors.Is(err, storage.ErrNotFound) {
			return n, fmt.Errorf("seed: agreement content %s: %w", a.key, err)
		}
		if _, err := st.Put(ctx, a.key, strings.NewReader(agreementPlaceholder(a.title, a.clauses)), 0); err != nil {
			return n, fmt.Errorf("seed: agreement content %s: %w", a.key, err)
		}
		n++
	}
	return n, nil
}

// Run 写入种子数据，返回各类写入条数。
func Run(ctx context.Context, pool *pgxpool.Pool, opt Options, log *slog.Logger) error {
	if opt.AdminUsername == "" {
		opt.AdminUsername = "admin"
	}
	if opt.AdminPassword == "" {
		return errors.New("seed: 缺少超管密码（ST_SEED_ADMIN_PASSWORD）")
	}
	pwHash, err := auth.HashPassword(opt.AdminPassword)
	if err != nil {
		return fmt.Errorf("seed: 超管密码: %w", err)
	}
	refDate := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	err = db.InTx(ctx, pool, func(tx pgx.Tx) error {
		var nModels, nEndpoints, nStats int64
		for _, m := range models {
			p, err := parsePrices(m)
			if err != nil {
				return fmt.Errorf("seed: %s: %w", m.code, err)
			}
			lowBal, err := money.Cost(money.Tokens{Out: 16384}, money.Prices{Out: p.Out})
			if err != nil {
				return err
			}
			caps, _ := json.Marshal(m.caps)
			var tok any
			if m.tokenizer != "" {
				tok = m.tokenizer
			}
			aliases := m.aliases
			if aliases == nil {
				aliases = []string{}
			}
			tag, err := tx.Exec(ctx, `
				INSERT INTO models_catalog (model_code, aliases, display_name, vendor, origin,
					ref_price_in, ref_price_out, ref_price_cache_read, ref_price_cache_write,
					ref_currency, ref_fx_rate, ref_source, ref_date, guide_price_in, guide_price_out,
					context_length, max_output_tokens, capabilities, count_method, tokenizer, meter_rebill,
					low_balance_threshold, status)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $6, $7, $14, $15, $16, $17, $18, false, $19, $20)
				ON CONFLICT (model_code) DO NOTHING`,
				m.code, aliases, m.name, m.vendor, m.origin,
				int64(p.In), int64(p.Out), int64(p.CacheRead), int64(p.CacheWrite),
				m.currency, m.fx, "示例数据（开发环境），以厂商官网公开价为准", refDate,
				m.ctxLen, m.maxOut, caps, m.countMethod, tok, int64(lowBal), enum.CatalogEnabled)
			if err != nil {
				return fmt.Errorf("seed: models_catalog %s: %w", m.code, err)
			}
			nModels += tag.RowsAffected()
			tag, err = tx.Exec(ctx, `INSERT INTO market_model_stats (model_code) VALUES ($1) ON CONFLICT DO NOTHING`, m.code)
			if err != nil {
				return err
			}
			nStats += tag.RowsAffected()
		}

		var adminID int64
		err := tx.QueryRow(ctx, `SELECT id FROM staff WHERE username = $1`, opt.AdminUsername).Scan(&adminID)
		createdAdmin := false
		if db.IsNoRows(err) {
			adminID = ids.New()
			if _, err := tx.Exec(ctx, `INSERT INTO staff (id, username, password_hash, role, status) VALUES ($1, $2, $3, $4, $5)`,
				adminID, opt.AdminUsername, pwHash, enum.RoleSuper, enum.StaffActive); err != nil {
				return fmt.Errorf("seed: staff: %w", err)
			}
			createdAdmin = true
		} else if err != nil {
			return err
		}

		for _, e := range endpoints {
			tag, err := tx.Exec(ctx, `
				INSERT INTO official_endpoints (id, vendor, host, protocol, api_base, provider_prefix, model_codes, status, created_by, reviewed_by)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULL, $9)
				ON CONFLICT (host, protocol) DO NOTHING`,
				ids.New(), e.vendor, e.host, e.protocol, e.apiBase, e.prefix, e.models, enum.EndpointEnabled, adminID)
			if err != nil {
				return fmt.Errorf("seed: official_endpoints %s: %w", e.host, err)
			}
			nEndpoints += tag.RowsAffected()
		}

		// 平台默认服务费规则：8% 只是算例里的示意值，默认费率待定；下限 3%（示意）
		var hasRule bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM service_fee_rules WHERE scope = $1)`, enum.FeeScopePlatform).Scan(&hasRule); err != nil {
			return err
		}
		if !hasRule {
			if _, err := tx.Exec(ctx, `INSERT INTO service_fee_rules (id, scope, scope_id, rate_ppm, min_rate_ppm, effective_from, status, created_by, reviewed_by)
				VALUES ($1, $2, 0, 80000, 30000, '2026-01-01T00:00:00Z', $3, NULL, $4)`,
				ids.New(), enum.FeeScopePlatform, enum.ApprovalApproved, adminID); err != nil {
				return fmt.Errorf("seed: service_fee_rules: %w", err)
			}
		}

		// 协议占位版本（正文需律师审定，content_key 指向的对象存储文件开发环境不存在）
		for _, a := range agreementSeeds {
			if _, err := tx.Exec(ctx, `INSERT INTO agreements (id, kind, version, content_key, effective_from)
				VALUES ($1, $2, 'dev-1', $3, '2026-01-01T00:00:00Z') ON CONFLICT (kind, version) DO NOTHING`,
				ids.New(), a.kind, a.key); err != nil {
				return fmt.Errorf("seed: agreements: %w", err)
			}
		}
		// 平台对公收款账户占位值（对公转账；迁移默认空值，只在仍为空时填，管理端改过的不覆盖）
		if _, err := tx.Exec(ctx, `UPDATE system_settings SET value = $1::jsonb
			WHERE key = 'offline_payee' AND COALESCE(value->>'account', '') = ''`,
			`{"name":"示例网络科技有限公司","bank":"开发环境示例银行","account":"6222 0000 0000 0000 000"}`); err != nil {
			return fmt.Errorf("seed: offline_payee: %w", err)
		}
		// 平台开票信息占位值（卖家向平台开票；同样只在仍为空时填）
		if _, err := tx.Exec(ctx, `UPDATE system_settings SET value = $1::jsonb
			WHERE key = 'platform_invoice_info' AND COALESCE(value->>'tax_no', '') = ''`,
			`{"name":"示例网络科技有限公司","tax_no":"91000000DEV0000000","address_phone":"开发环境示例地址 1 号（占位） 010-00000000","bank_account":"开发环境示例银行 6222 0000 0000 0000 000（占位）"}`); err != nil {
			return fmt.Errorf("seed: platform_invoice_info: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO disclosure_versions (id, code, version, content, effective_from, created_by)
			VALUES ($1, 'relay_privacy', 'dev-1', $2, '2026-01-01T00:00:00Z', $3) ON CONFLICT (code, version) DO NOTHING`,
			ids.New(), "来源为「中转」的挂牌，请求内容会经过卖家的中转站及其上游，平台无法保证这些环节不留存请求内容。（开发环境占位文案）", adminID); err != nil {
			return fmt.Errorf("seed: disclosure_versions: %w", err)
		}
		// 披露文案新版本写明内容安全命中的例外（版本号与 web/src/utils/legal.ts RELAY_PRIVACY_NOTICE_VERSION 一致）
		if _, err := tx.Exec(ctx, `INSERT INTO disclosure_versions (id, code, version, content, effective_from, created_by)
			VALUES ($1, 'relay_privacy', 'cs-20261121', $2, '2026-11-21T00:00:00Z', $3) ON CONFLICT (code, version) DO NOTHING`,
			ids.New(), "请求内容会经过所选卖家的接口及其上游。平台不保存请求和响应正文（内容未通过内容安全检查时，加密保存该次内容 6 个月，用于依法处置），但无法保证卖家及其上游不留存。处理敏感数据时可只用官方直连挂牌。（开发环境占位文案）", adminID); err != nil {
			return fmt.Errorf("seed: disclosure_versions: %w", err)
		}

		// 内容安全词库：平台不内置词表，开发环境只放测试特征串（规范化后的形式，keyword.Normalize）
		if _, err := tx.Exec(ctx, `INSERT INTO content_safety_words (id, word, category, note, created_by)
			VALUES ($1, $2, 'contraband', '开发环境测试特征串', $3) ON CONFLICT (word) DO NOTHING`,
			ids.New(), keyword.Normalize(moderation.MarkerHit), adminID); err != nil {
			return fmt.Errorf("seed: content_safety_words: %w", err)
		}

		log.Info("seed done", "models_inserted", nModels, "endpoints_inserted", nEndpoints, "market_rows_inserted", nStats,
			"admin", opt.AdminUsername, "admin_created", createdAdmin, "fee_rule_created", !hasRule)
		return nil
	})
	if err != nil || opt.Store == nil {
		return err
	}
	n, err := seedAgreementContent(ctx, opt.Store)
	if err != nil {
		return err
	}
	log.Info("seed agreement content", "written", n)
	return nil
}

func parsePrices(m model) (money.Prices, error) {
	var p money.Prices
	var err error
	if p.In, err = money.ParseUnitPrice(m.in); err != nil {
		return p, err
	}
	if p.Out, err = money.ParseUnitPrice(m.out); err != nil {
		return p, err
	}
	if p.CacheRead, err = money.ParseUnitPrice(m.cacheRead); err != nil {
		return p, err
	}
	if p.CacheWrite, err = money.ParseUnitPrice(m.cacheWrite); err != nil {
		return p, err
	}
	return p, nil
}
