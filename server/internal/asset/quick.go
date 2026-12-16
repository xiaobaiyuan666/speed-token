package asset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/account/signals"
	"speedtoken/server/internal/app"
	"speedtoken/server/internal/catalog"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/datapolicy"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/redisx"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/review/reviewdb"
)

// 快速上架三步。

// ProbeTaskKind 是发现任务的对外 ID 前缀（apt_…）。
const ProbeTaskKind ids.Kind = "apt"

// 发现任务状态（asset_probe_tasks.status）。
const (
	ProbePending int16 = 1
	ProbeRunning int16 = 2
	ProbeDone    int16 = 3
	ProbeFailed  int16 = 4
)

var probeStatusCode = map[int16]string{ProbePending: "pending", ProbeRunning: "running", ProbeDone: "done", ProbeFailed: "failed"}

// officialMatch 查官方端点表（规范化后的主机名与启用行的 host 完全一致；路径、端口、协议、模型都不参与判定）。
type officialMatch struct {
	ID       int64
	Vendor   string
	Protocol int16
}

func matchOfficial(ctx context.Context, q db.Querier, host string, want int16) (*officialMatch, error) {
	e, err := catalog.OfficialEndpointFor(ctx, q, host, want)
	if err != nil || e == nil {
		return nil, err
	}
	return &officialMatch{ID: e.ID, Vendor: e.Vendor, Protocol: e.Protocol}, nil
}

func checkAPIKey(k string) error {
	if k == "" {
		return httpx.BadRequest("API Key 必填")
	}
	if len(k) > 512 {
		return httpx.BadRequest("API Key 过长")
	}
	for _, r := range k {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return httpx.BadRequest("API Key 不能包含空白或控制字符")
		}
	}
	return nil
}

type probeReq struct {
	BaseURL          string         `json:"base_url"`
	APIKey           string         `json:"api_key"`
	Protocol         *enum.Protocol `json:"protocol"`
	AssetID          string         `json:"asset_id"` // 重新检测已有草稿资产（只换地址或 Key）
	Name             string         `json:"name"`
	Summary          string         `json:"summary"`
	SourceNote       string         `json:"source_note"`
	TimeoutSec       *int           `json:"timeout_sec"`
	StreamTimeoutSec *int           `json:"stream_timeout_sec"`
	// Proxy 是可选的卖家出站代理：对象 = 配置（url 或 scheme/host/port + username/password）；
	// null = 去掉（重新检测草稿时）；不传 = 新资产不配、重新检测时沿用原配置。官方端点也允许配。
	Proxy json.RawMessage `json:"proxy"`
}

type precheckDTO struct {
	Address     string   `json:"address"` // pass
	ResolvedIPs []string `json:"resolved_ips"`
}

type probeResp struct {
	AssetID        string         `json:"asset_id"`
	TaskID         string         `json:"task_id"`
	BaseHost       string         `json:"base_host"`
	SourceTag      enum.SourceTag `json:"source_tag"`
	Protocol       enum.Protocol  `json:"protocol"`
	ProtocolLocked bool           `json:"protocol_locked"` // 命中官方端点表时协议自动带出并锁定
	EndpointVendor *string        `json:"endpoint_vendor"`
	KeyMasked      string         `json:"key_masked"`
	Precheck       precheckDTO    `json:"precheck"`
	Proxy          *ProxyView     `json:"proxy"` // 出站代理（不含凭证）；不配为 null
}

// addrHTTP 把地址错误转成 400（只给类别文案），并计数（短时间多次命中内网地址留给风控）。
func addrHTTP(ctx context.Context, d *app.Deps, uid int64, err error) error {
	var ae *AddrError
	if !errors.As(err, &ae) {
		return err
	}
	if (ae.Category == AddrPrivate || ae.Category == AddrPlatform || ae.Category == AddrIPLiteral) && d.Redis != nil {
		n, cerr := redisx.CountWindow(ctx, d.Redis, redisx.Key("asset", "ssrf", ids.Encode(uid)), time.Hour)
		if cerr == nil && n >= 5 && d.Log != nil {
			d.Log.Warn("asset: 同一账号短时间内多次提交内网或保留地址", "user", ids.Format(ids.User, uid), "count", n)
		}
	}
	return httpx.BadRequest(ae.Message)
}

// POST /api/console/sell/quick/probe：第一步。同步完成地址规范化与安全预检、Key 加密存草稿资产、主机名进出站允许名单；
// 异步（probe 进程）做连通性与模型发现。返回资产草稿 ID 和发现任务 ID。
func quickProbe(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		uid := uidOf(ctx)
		var req probeReq
		if err := httpx.ReadJSON(w, r, &req, 16<<10); err != nil {
			return err
		}
		req.APIKey = strings.TrimSpace(req.APIKey)
		req.BaseURL = strings.TrimSpace(req.BaseURL)
		var reprobe int64
		var err error
		if req.AssetID != "" {
			if reprobe, err = ids.Parse(ids.Asset, req.AssetID); err != nil {
				return httpx.NotFound("资产不存在")
			}
		}
		// 重新检测已有草稿资产时，地址、Key 不填即沿用已保存的：
		// 沿用 Key 只是不动密文列，api 进程不解密；检测任务由 probe 进程解密执行。
		keepKey := reprobe != 0 && req.APIKey == ""
		var saved *Asset
		if reprobe != 0 {
			a, err := GetAsset(ctx, d.DB, reprobe, false)
			if err != nil || a.SellerID != uid {
				return httpx.NotFound("资产不存在")
			}
			saved = a
			if keepKey && a.KeyDestroyedAt != nil {
				return httpx.Conflict("该资产的 Key 已按保留期销毁，请重新填写 API Key")
			}
			if req.BaseURL == "" {
				req.BaseURL = a.BaseURL
			}
		}
		if !keepKey {
			if err := checkAPIKey(req.APIKey); err != nil {
				return err
			}
		}
		ep, err := checkerFor(ctx, d).Check(ctx, req.BaseURL)
		if err != nil {
			return addrHTTP(ctx, d, uid, err)
		}
		proto := enum.ProtocolOpenAI
		if saved != nil {
			proto = saved.Protocol // 重新检测不传协议 = 沿用
		}
		if req.Protocol != nil {
			proto = int16(*req.Protocol)
		}
		if proto != enum.ProtocolOpenAI && proto != enum.ProtocolAnthropic {
			return httpx.BadRequest("protocol 只能是 openai 或 anthropic")
		}
		if req.Name != "" {
			if msg := CheckName(req.Name); msg != "" {
				return httpx.BadRequest(msg)
			}
		}
		if msg := CheckSummary(req.Summary); msg != "" {
			return httpx.BadRequest(msg)
		}
		if len([]rune(req.SourceNote)) > 500 {
			return httpx.BadRequest("货源说明不超过 500 字")
		}
		timeout, stimeout := 600, 60
		if saved != nil {
			timeout, stimeout = saved.TimeoutSec, saved.StreamTimeoutSec // 重新检测不传 = 沿用
		}
		if req.TimeoutSec != nil {
			timeout = *req.TimeoutSec
		}
		if req.StreamTimeoutSec != nil {
			stimeout = *req.StreamTimeoutSec
		}
		if timeout < 1 || timeout > 600 || stimeout < 1 || stimeout > timeout {
			return httpx.BadRequest("超时取 1–600 秒，首字超时不大于总超时")
		}
		pop, pin, err := decodeProxyField(req.Proxy)
		if err != nil {
			return err
		}
		if reprobe == 0 && pop == proxyClear {
			pop = proxyKeep // 新资产传 null 等于不配
		}
		// 代理地址校验（含 DNS 解析）与封装放在事务外；封装要绑定资产 ID，新资产先分配
		newID := reprobe
		if newID == 0 {
			newID = ids.New()
		}
		var sp *sealedProxy
		if pop == proxySet {
			addr, err := resolveProxy(ctx, d, uid, pin)
			if err != nil {
				return err
			}
			if sp, err = newSealedProxy(d, newID, addr); err != nil {
				return err
			}
		}
		var fp string
		if keepKey {
			fp = saved.KeyFingerprint
		} else {
			fp = crypto.Fingerprint(req.APIKey)
		}
		now := nowOf(d)
		var resp probeResp
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			om, err := matchOfficial(ctx, tx, ep.Host, proto)
			if err != nil {
				return err
			}
			source := enum.SourceRelay
			var endpointID *int64
			if om != nil {
				source, proto, endpointID = enum.SourceOfficial, om.Protocol, &om.ID
				v := om.Vendor
				resp.EndpointVendor, resp.ProtocolLocked = &v, true
			}
			// 同一「主机名 + Key」不允许挂在两个资产（含两个用户）名下
			var dupID, dupSeller int64
			err = tx.QueryRow(ctx, `SELECT id, seller_id FROM assets WHERE base_host = $1 AND api_key_fingerprint = $2 AND deleted_at IS NULL AND id <> $3 LIMIT 1`,
				ep.Host, fp, reprobe).Scan(&dupID, &dupSeller)
			switch {
			case err == nil && dupSeller != uid:
				return httpx.Conflict("同一个接口域名加同一个 Key 已挂在其他账号名下，不能重复上架")
			case err == nil:
				return httpx.Conflict("这个接口地址和 Key 已登记为资产 " + ids.Format(ids.Asset, dupID) + "，请在该资产上操作")
			case !db.IsNoRows(err):
				return err
			}
			var otherAccounts bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM assets WHERE base_host = $1 AND seller_id <> $2 AND deleted_at IS NULL)`, ep.Host, uid).Scan(&otherAccounts); err != nil {
				return err
			}
			if otherAccounts && d.Log != nil {
				// S10：同一主机名被多个用户提交为资产时告警（按 12.3 的关联方口径复核，risk 模块消费 assets.base_host）
				d.Log.Warn("asset: 同一主机名出现在多个账号名下", "host", ep.Host, "user", ids.Format(ids.User, uid))
			}
			// 上游主机名信号（identity_signals kind 4，只采集、只存 HMAC；account/signals 避免 import 环）
			if err := signals.Record(ctx, tx, d.Hasher, uid, enum.SignalUpstreamHost, ep.Host, now); err != nil {
				return err
			}
			id := reprobe
			if id != 0 {
				a, err := GetAsset(ctx, tx, id, true)
				if err != nil || a.SellerID != uid {
					return httpx.NotFound("资产不存在")
				}
				var live int
				if err := tx.QueryRow(ctx, `SELECT count(*) FROM listings WHERE asset_id = $1 AND status NOT IN ($2, $3)`, id, enum.ListingDraft, enum.ListingRejected).Scan(&live); err != nil {
					return err
				}
				if live > 0 {
					return httpx.Conflict("资产下已有审核中或已上架的挂牌，请用「更换 Key」或「修改接口地址」")
				}
				if pop == proxyKeep {
					resp.Proxy = proxyViewOf(a.ProxyScheme, a.ProxyHost, a.ProxyPort, a.ProxyUserSet)
				}
			} else {
				id = newID
			}
			var sealed crypto.Sealed
			if !keepKey {
				if sealed, err = d.Encrypter.SealFor(ctx, crypto.PurposeUpstreamKey, []byte(req.APIKey), KeyAAD(id)); err != nil {
					return err
				}
			}
			name := strings.TrimSpace(req.Name)
			if reprobe == 0 {
				if name == "" {
					var n int
					if err := tx.QueryRow(ctx, `SELECT count(*) FROM assets WHERE seller_id = $1`, uid).Scan(&n); err != nil {
						return err
					}
					name = fmt.Sprintf("我的接口 %d", n+1)
				}
				err = insertAssetRow(ctx, tx, assetRow{ID: id, SellerID: uid, Name: name, Summary: strPtr(req.Summary), SourceNote: strPtr(req.SourceNote),
					EP: ep, Protocol: proto, Source: source, EndpointID: endpointID, Sealed: sealed, Fingerprint: fp,
					TimeoutSec: timeout, StreamTimeoutSec: stimeout, Now: now})
			} else if keepKey {
				// 沿用已存 Key：密文、指纹、销毁时间都不动
				_, err = tx.Exec(ctx, `UPDATE assets SET base_url = $2, base_host = $3, base_port = $4, resolved_ips = $5::inet[], protocol = $6,
					source_tag = $7, endpoint_id = $8, timeout_sec = $9, stream_timeout_sec = $10,
					proxy_rev = proxy_rev + CASE WHEN proxy_sealed IS NOT NULL AND (base_url, base_host, base_port) IS DISTINCT FROM ($2, $3, $4) THEN 1 ELSE 0 END,
					name = COALESCE($11, name), summary = COALESCE($12, summary), source_note = COALESCE($13, source_note), updated_at = $14
					WHERE id = $1`,
					id, ep.BaseURL, ep.Host, ep.Port, ep.ResolvedIPs, proto, source, endpointID, timeout, stimeout,
					strPtr(name), strPtr(req.Summary), strPtr(req.SourceNote), now)
				if err == nil {
					_, err = tx.Exec(ctx, `UPDATE listings SET protocol = $2, source_tag = $3 WHERE asset_id = $1 AND status IN ($4, $5)`,
						id, proto, source, enum.ListingDraft, enum.ListingRejected)
				}
			} else {
				_, err = tx.Exec(ctx, `UPDATE assets SET base_url = $2, base_host = $3, base_port = $4, resolved_ips = $5::inet[], protocol = $6,
					source_tag = $7, endpoint_id = $8, api_key_cipher = $9, dek_wrapped = $10, kek_version = $11, api_key_fingerprint = $12,
					key_destroyed_at = NULL, timeout_sec = $13, stream_timeout_sec = $14,
					proxy_rev = proxy_rev + CASE WHEN proxy_sealed IS NOT NULL AND (base_url, base_host, base_port) IS DISTINCT FROM ($2, $3, $4) THEN 1 ELSE 0 END,
					name = COALESCE($15, name), summary = COALESCE($16, summary), source_note = COALESCE($17, source_note), updated_at = $18
					WHERE id = $1`,
					id, ep.BaseURL, ep.Host, ep.Port, ep.ResolvedIPs, proto, source, endpointID, sealed.Ciphertext, sealed.WrappedDEK,
					sealed.KEKVersion, fp, timeout, stimeout, strPtr(name), strPtr(req.Summary), strPtr(req.SourceNote), now)
				if err == nil {
					// 资产协议、来源变了，草稿挂牌的冗余列跟着改
					_, err = tx.Exec(ctx, `UPDATE listings SET protocol = $2, source_tag = $3 WHERE asset_id = $1 AND status IN ($4, $5)`,
						id, proto, source, enum.ListingDraft, enum.ListingRejected)
				}
			}
			if db.IsUniqueViolation(err, "assets_endpoint_key_uq") {
				return httpx.Conflict("同一个接口域名加同一个 Key 已登记为资产")
			}
			if err != nil {
				return err
			}
			if pop != proxyKeep {
				if err := setFormalProxy(ctx, tx, id, sp, now); err != nil {
					return err
				}
				if sp != nil {
					resp.Proxy = &ProxyView{Scheme: enum.ProxyScheme(sp.Scheme), Host: sp.Host, Port: sp.Port, AuthConfigured: sp.UserSet}
				}
			}
			taskID, err := enqueueProbe(ctx, tx, id, uid, now)
			if err != nil {
				return err
			}
			resp.AssetID, resp.TaskID = ids.Format(ids.Asset, id), ids.Format(ProbeTaskKind, taskID)
			resp.BaseHost, resp.SourceTag, resp.Protocol, resp.KeyMasked = ep.Host, enum.SourceTag(source), enum.Protocol(proto), maskKey(fp)
			resp.Precheck = precheckDTO{Address: "pass", ResolvedIPs: ep.ResolvedIPs}
			if resp.Precheck.ResolvedIPs == nil {
				resp.Precheck.ResolvedIPs = []string{}
			}
			action := "asset.create"
			if reprobe != 0 {
				action = "asset.reprobe"
			}
			after := map[string]any{"base_url": ep.BaseURL, "protocol": enum.Protocol(proto).Code(), "source_tag": enum.SourceTag(source).Code(),
				"key": maskKey(fp)}
			if keepKey {
				after["key_kept"] = true
			}
			if sp != nil {
				after["proxy"] = sp.Display // 脱敏形式，不含账号密码
			} else if pop == proxyClear {
				after["proxy"] = nil
			}
			return audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "asset", ObjectID: resp.AssetID, After: after})
		})
		if err != nil {
			return err
		}
		httpx.OK(w, resp)
		return nil
	})
}

// assetRow 是新建资产一行的字段（快速上架第一步与导入上游平台的分组共用）。平台字段为空时是普通资产。
type assetRow struct {
	ID, SellerID                 int64
	Name                         string
	Summary, SourceNote          *string
	EP                           *Endpoint
	Protocol, Source             int16
	EndpointID                   *int64
	Sealed                       crypto.Sealed
	Fingerprint                  string
	TimeoutSec, StreamTimeoutSec int
	Now                          time.Time
	// 上游平台分组：所属平台、卖家填写的分组名与说明、上游分组的数字 ID、导入时公布的倍率
	PlatformID           *int64
	GroupName, GroupNote *string
	GroupRef             *int64
	CostMultPPM          *int64
	CostSource           *int16
}

// insertAssetRow 插入一个新资产（Key 已封装；不含代理，代理由 setFormalProxy 另写）。
func insertAssetRow(ctx context.Context, q db.Querier, r assetRow) error {
	_, err := q.Exec(ctx, `INSERT INTO assets (id, seller_id, type, name, summary, base_url, base_host, base_port, resolved_ips, protocol,
		source_tag, endpoint_id, api_key_cipher, dek_wrapped, kek_version, api_key_fingerprint, source_note, timeout_sec, stream_timeout_sec,
		created_at, updated_at, platform_id, group_name, group_note, upstream_group_ref, cost_mult_ppm, cost_source)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9::inet[],$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$20,$21,$22,$23,$24,$25,$26)`,
		r.ID, r.SellerID, enum.AssetLLMChannel, r.Name, r.Summary, r.EP.BaseURL, r.EP.Host, r.EP.Port, r.EP.ResolvedIPs, r.Protocol, r.Source, r.EndpointID,
		r.Sealed.Ciphertext, r.Sealed.WrappedDEK, r.Sealed.KEKVersion, r.Fingerprint, r.SourceNote, r.TimeoutSec, r.StreamTimeoutSec, r.Now,
		r.PlatformID, r.GroupName, r.GroupNote, r.GroupRef, r.CostMultPPM, r.CostSource)
	return err
}

func enqueueProbe(ctx context.Context, q db.Querier, assetID, seller int64, now time.Time) (int64, error) {
	id := ids.New()
	_, err := q.Exec(ctx, `INSERT INTO asset_probe_tasks (id, asset_id, seller_id, status, created_at, updated_at) VALUES ($1,$2,$3,$4,$5,$5)`,
		id, assetID, seller, ProbePending, now)
	return id, err
}

type probeTaskResp struct {
	TaskID    string          `json:"task_id"`
	AssetID   string          `json:"asset_id"`
	Status    string          `json:"status"`
	BaseHost  string          `json:"base_host"`
	SourceTag enum.SourceTag  `json:"source_tag"`
	Protocol  enum.Protocol   `json:"protocol"`
	Result    json.RawMessage `json:"result"` // DiscoveryResult；未完成为 null
	// Purpose 是任务用途：listing = 上架检测，resume = 恢复上架前连通检测
	Purpose string `json:"purpose"`
	// Outcome 是恢复检测的处理结果 {resumed, skipped, reason}；上架检测与未完成时为 null
	Outcome    json.RawMessage `json:"outcome"`
	CreatedAt  time.Time       `json:"created_at"`
	FinishedAt *time.Time      `json:"finished_at"`
}

// GET /api/console/sell/quick/probe/{task_id}
func quickProbeResult(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		tid, err := httpx.PathID(r, "task_id", ProbeTaskKind)
		if err != nil {
			return err
		}
		var resp probeTaskResp
		var aid, seller int64
		var status, source, proto, purpose int16
		var result, outcome []byte
		err = d.DB.QueryRow(r.Context(), `SELECT t.asset_id, t.seller_id, t.status, t.result, t.created_at, t.finished_at, a.base_host, a.source_tag, a.protocol,
			t.purpose, t.outcome
			FROM asset_probe_tasks t JOIN assets a ON a.id = t.asset_id WHERE t.id = $1`, tid).
			Scan(&aid, &seller, &status, &result, &resp.CreatedAt, &resp.FinishedAt, &resp.BaseHost, &source, &proto, &purpose, &outcome)
		if db.IsNoRows(err) || (err == nil && seller != uidOf(r.Context())) {
			return httpx.NotFound("检测任务不存在")
		}
		if err != nil {
			return err
		}
		resp.TaskID, resp.AssetID, resp.Status = ids.Format(ProbeTaskKind, tid), ids.Format(ids.Asset, aid), probeStatusCode[status]
		resp.SourceTag, resp.Protocol = enum.SourceTag(source), enum.Protocol(proto)
		if len(result) > 0 {
			resp.Result = result
		} else {
			resp.Result = json.RawMessage("null")
		}
		resp.Purpose = probePurposeCode[purpose]
		if len(outcome) > 0 {
			resp.Outcome = outcome
		} else {
			resp.Outcome = json.RawMessage("null")
		}
		httpx.OK(w, resp)
		return nil
	})
}

// ---- 第二步：选模型并定价 ----

type listingRow struct {
	ModelCode     string `json:"model_code"`
	UpstreamModel string `json:"upstream_model"`
	pricing.PriceInput
	RPMLimit *int `json:"rpm_limit"`
	TPMLimit *int `json:"tpm_limit"`
	// OverheadBearer 是附加提示词由谁承担：seller（纯净计费，默认）/ buyer。空值按 seller。
	OverheadBearer string `json:"overhead_bearer"`
	// DataPolicy 是数据政策（选填）：不带 = 新挂牌未声明、已有草稿不改；null 或 {} = 全部未声明。
	// 在审、在售的挂牌带上时必须与生效值相同，改动走「修改配置」（PATCH，规则见 changeDataPolicy）
	DataPolicy json.RawMessage `json:"data_policy"`
}

// parseBearer 解析承担方式英文码；空值按 seller（纯净计费）。
func parseBearer(s string) (int16, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return enum.OverheadSeller, nil
	}
	v, err := enum.ParseOverheadBearer(s)
	if err != nil {
		return 0, httpx.BadRequest("overhead_bearer 只能是 seller（纯净计费）或 buyer（附加提示词由买家承担）")
	}
	return v, nil
}

type putListingsReq struct {
	Listings []listingRow `json:"listings"`
}

func checkUpstreamModel(s string) error {
	if s == "" || len(s) > 200 {
		return httpx.BadRequest("上游模型名必填，不超过 200 个字符")
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return httpx.BadRequest("上游模型名不能包含空白或控制字符")
		}
	}
	return nil
}

// isClaude 判断模型是否属于 Claude 系列（anthropic 协议的资产只能挂 Claude 系列）。
func isClaude(m *pricing.Model) bool {
	return strings.EqualFold(m.Vendor, "Anthropic") || strings.HasPrefix(m.Code, "claude")
}

// listable 判断模型能否上架：启用即可。对话模型还没有验真基线时，第一个上架的挂牌走「首个上架采集」
// （上架验真采集基线、转人工审核，通过后启用基线）；向量、重排模型仍须先登记基线。
func listable(m *pricing.Model) error {
	if m.Status != enum.CatalogEnabled {
		return httpx.BadRequest("模型 " + m.Code + " 已停用")
	}
	if m.EmbedLike() && (m.Baseline == nil || *m.Baseline == "") {
		return httpx.BadRequest("模型 " + m.Code + " 暂未开放上架")
	}
	return nil
}

func shortCode(ctx context.Context, q db.Querier) (string, error) {
	for i := 0; i < 8; i++ {
		c := ids.ShortCode()
		var used bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM listings WHERE short_code = $1)`, c).Scan(&used); err != nil {
			return "", err
		}
		if !used {
			return c, nil
		}
	}
	return "", errors.New("asset: 短码生成冲突过多")
}

// PUT /api/console/sell/assets/{id}/listings：第二步。勾选模型、填四项挂牌价、声明限速；服务端校验价格上下限。
// 也用于给已有资产添加模型：新增行从 DRAFT 开始，已有的在审、在售挂牌不受影响（请求里带上它们且不改动即可，改动返回 409）。
// PUT 全量保存时，未勾选的初始草稿会删除。PATCH 从市场机会局部保存，保留其他草稿。
// 使用独立方法，避免旧服务忽略增量参数后意外按全量保存。
func putListings(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		var req putListingsReq
		if err := httpx.ReadJSON(w, r, &req, 256<<10); err != nil {
			return err
		}
		if len(req.Listings) == 0 {
			return httpx.BadRequest("至少选择 1 个模型")
		}
		if len(req.Listings) > 100 {
			return httpx.BadRequest("一次最多 100 个模型")
		}
		uid := uidOf(ctx)
		now := nowOf(d)
		defRPM := settingInt(ctx, d.Settings, settings.DefaultListingRPM, 60)
		defTPM := settingInt(ctx, d.Settings, settings.DefaultListingTPM, 200_000)
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			return saveListingsTx(ctx, tx, aid, uid, req.Listings, defRPM, defTPM, now, r.Method == http.MethodPatch)
		})
		if err != nil {
			return err
		}
		detail, err := loadAssetDetail(ctx, d, aid, uidOf(ctx), false)
		if err != nil {
			return err
		}
		httpx.OK(w, detail)
		return nil
	})
}

// 上游平台导入保持全量保存。
func putListingsTx(ctx context.Context, tx pgx.Tx, aid, uid int64, rows []listingRow, defRPM, defTPM int64, now time.Time) error {
	return saveListingsTx(ctx, tx, aid, uid, rows, defRPM, defTPM, now, false)
}

func saveListingsTx(ctx context.Context, tx pgx.Tx, aid, uid int64, rows []listingRow, defRPM, defTPM int64, now time.Time, preserveDrafts bool) error {
	a, err := GetAsset(ctx, tx, aid, true)
	if err != nil || a.SellerID != uid {
		return httpx.NotFound("资产不存在")
	}
	if a.KeyDestroyedAt != nil {
		return httpx.Conflict("该资产的 Key 已按保留期销毁，请先更换 Key")
	}
	seen := map[string]bool{}
	for i := range rows {
		row := &rows[i]
		code, err := pricing.ResolveModel(ctx, tx, row.ModelCode)
		if errors.Is(err, pricing.ErrModelNotFound) {
			return httpx.BadRequest("模型 " + row.ModelCode + " 不在平台目录里，目录里没有的模型暂不能上架")
		}
		if err != nil {
			return err
		}
		if seen[code] {
			return httpx.BadRequest("同一资产对同一平台模型只能有一个挂牌：" + code)
		}
		seen[code] = true
		row.ModelCode = code
		row.UpstreamModel = strings.TrimSpace(row.UpstreamModel)
		if err := checkUpstreamModel(row.UpstreamModel); err != nil {
			return err
		}
		m, err := pricing.LoadModel(ctx, tx, code)
		if err != nil {
			return err
		}
		rpm, tpm := int(defRPM), int(defTPM)
		if row.RPMLimit != nil {
			rpm = *row.RPMLimit
		}
		if row.TPMLimit != nil {
			tpm = *row.TPMLimit
		}
		if rpm < 1 || rpm > 1_000_000 || tpm < 1 || tpm > 1_000_000_000 {
			return httpx.BadRequest("RPM、TPM 必须是正整数")
		}
		bearer, err := parseBearer(row.OverheadBearer)
		if err != nil {
			return err
		}
		policy, policySet, err := parseDataPolicyField(row.DataPolicy)
		if err != nil {
			return err
		}
		existing, err := scanListing(tx.QueryRow(ctx, `SELECT `+ListingCols+` FROM listings l WHERE l.asset_id = $1 AND l.model_code = $2 AND l.po_item_id IS NULL FOR UPDATE`, aid, code))
		if err != nil && !db.IsNoRows(err) {
			return err
		}
		if existing != nil && existing.Status != enum.ListingDraft && existing.Status != enum.ListingRejected && existing.Status != enum.ListingDelisted {
			// 在审、在售的挂牌：原样带上可以，改动走改价或修改配置
			// 承担方式不传视为不变；传了且不同，走「修改配置」里的承担方式切换（PATCH，在售的 seller→buyer 有公示期）
			same := existing.UpstreamModel == row.UpstreamModel && existing.RPM == rpm && existing.TPM == tpm &&
				(strings.TrimSpace(row.OverheadBearer) == "" || existing.OverheadBearer == bearer)
			if same && policySet {
				cur, pending, _ := effectiveDataPolicy(existing, now)
				same = pending == nil && datapolicy.Equal(cur, policy)
			}
			if same && existing.CurrentPriceID != nil {
				if v, err := pricing.GetVersion(ctx, tx, *existing.CurrentPriceID); err == nil {
					c, verr := pricing.Validate(m, row.PriceInput)
					same = verr == nil && c.Prices == v.Prices
				}
			}
			if !same {
				return httpx.Conflict(code + " 正在审核或已上架：改价请用「改价」，改配置请用「修改配置」")
			}
			continue
		}
		if err := listable(m); err != nil {
			return err
		}
		if a.Protocol == enum.ProtocolAnthropic && !isClaude(m) {
			return httpx.BadRequest("Anthropic 原生协议的资产只能挂 Claude 系列模型：" + code)
		}
		// 向量、重排模型只接 OpenAI 协议的资产；没有提示词，附加量只能由卖家承担（seller，不测附加量）
		if m.EmbedLike() && a.Protocol != enum.ProtocolOpenAI {
			return httpx.BadRequest("向量、重排模型只能挂在 OpenAI 协议的资产上：" + code)
		}
		if m.EmbedLike() && bearer == enum.OverheadBuyer {
			return httpx.BadRequest("向量、重排模型没有附加提示词，承担方式只能选纯净计费：" + code)
		}
		c, err := pricing.Validate(m, row.PriceInput)
		if err != nil {
			return err
		}
		var lid int64
		if existing == nil {
			sc, err := shortCode(ctx, tx)
			if err != nil {
				return err
			}
			lid = ids.New()
			var policyAt *time.Time
			if policy != nil {
				policyAt = &now
			}
			if _, err := tx.Exec(ctx, `INSERT INTO listings (id, asset_id, seller_id, model_code, upstream_model, protocol, source_tag, short_code,
				status, verify_status, rpm_limit, tpm_limit, weight, route_tier, created_at, updated_at, status_changed_at, overhead_bearer,
				data_policy, data_policy_updated_at)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,1,$13,$14,$14,$14,$15,$16,$17)`,
				lid, aid, uid, code, row.UpstreamModel, a.Protocol, a.SourceTag, sc, enum.ListingDraft, enum.VerifyNone, rpm, tpm, enum.TierNormal, now, bearer,
				datapolicy.Marshal(policy), policyAt); err != nil {
				return err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Action: "listing.create", ObjectType: "listing", ObjectID: ids.Format(ids.Listing, lid),
				After: map[string]any{"asset_id": ids.Format(ids.Asset, aid), "model_code": code, "upstream_model": row.UpstreamModel,
					"overhead_bearer": enum.OverheadBearer(bearer), "data_policy": policy}}); err != nil {
				return err
			}
		} else {
			lid = existing.ID
			if existing.Status != enum.ListingDraft {
				// 已驳回 → 草稿（卖家修改）；已下架 → 草稿（重新编辑，违规下架的拒绝）
				if err := Transition(ctx, tx, existing, Move{To: enum.ListingDraft, Now: now, Action: "listing.edit"}); err != nil {
					return asHTTP(err)
				}
			}
			// 草稿（含刚从驳回 / 下架回到草稿的）承担方式直接改，并清掉公示中的切换
			if _, err := tx.Exec(ctx, `UPDATE listings SET upstream_model = $2, rpm_limit = $3, tpm_limit = $4, protocol = $5, source_tag = $6,
				overhead_bearer = $7, overhead_bearer_pending = NULL, overhead_bearer_effective_at = NULL WHERE id = $1`,
				lid, row.UpstreamModel, rpm, tpm, a.Protocol, a.SourceTag, bearer); err != nil {
				return err
			}
			if policySet {
				ex := *existing
				ex.Status = enum.ListingDraft // 上面已转回草稿（Transition 不改内存里的状态）
				if _, err := changeDataPolicy(ctx, tx, &ex, policy, now, 0); err != nil {
					return err
				}
			}
		}
		cur := (*pricing.Version)(nil)
		if existing != nil && existing.CurrentPriceID != nil {
			cur, _ = pricing.GetVersion(ctx, tx, *existing.CurrentPriceID)
		}
		if cur == nil || cur.Prices != c.Prices || cur.CacheSupported != c.CacheSupported {
			if _, err := pricing.SetDraftPrice(ctx, tx, lid, c, now, uid); err != nil {
				return err
			}
		}
	}
	if !preserveDrafts {
		if err := discardUncheckedDrafts(ctx, tx, aid, seen); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE assets SET updated_at = $2 WHERE id = $1`, aid, now)
	return err
}

func discardUncheckedDrafts(ctx context.Context, tx pgx.Tx, aid int64, seen map[string]bool) error {
	drafts, err := tx.Query(ctx, `SELECT l.id, l.model_code FROM listings l WHERE l.asset_id = $1 AND l.status = $2
		AND NOT EXISTS (SELECT 1 FROM listing_reviews rv WHERE rv.listing_id = l.id)`, aid, enum.ListingDraft)
	if err != nil {
		return err
	}
	var drop []int64
	for drafts.Next() {
		var id int64
		var code string
		if err := drafts.Scan(&id, &code); err != nil {
			drafts.Close()
			return err
		}
		if !seen[code] {
			drop = append(drop, id)
		}
	}
	drafts.Close()
	if err := drafts.Err(); err != nil {
		return err
	}
	for _, id := range drop {
		if _, err := tx.Exec(ctx, `UPDATE listings SET current_price_id = NULL WHERE id = $1`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM listing_prices WHERE listing_id = $1`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM listings WHERE id = $1`, id); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "listing.discard_draft", ObjectType: "listing", ObjectID: ids.Format(ids.Listing, id)}); err != nil {
			return err
		}
	}
	return nil
}

// ---- 第三步：提交并开始自动验真 ----

type submitReq struct {
	AcceptTerms  bool     `json:"accept_terms"`  // 卖家保证条款摘要，每次提交都勾（不是签协议）
	TermsVersion string   `json:"terms_version"` // 条款摘要版本
	ListingIDs   []string `json:"listing_ids"`   // 只提交其中几个；为空提交全部草稿
}

type submitResp struct {
	AssetID        string           `json:"asset_id"`
	AssetVersionID string           `json:"asset_version_id"`
	Listings       []submitListingR `json:"listings"`
}

type submitListingR struct {
	ListingID    string             `json:"listing_id"`
	ModelCode    string             `json:"model_code"`
	Status       enum.ListingStatus `json:"status"`
	ReviewID     string             `json:"review_id"`
	ReusedReport bool               `json:"reused_report"`
}

// listingConfig 是判断「接入配置是否变化」的字段（补充后重提复用验真报告的条件，第 3 节）。
type listingConfig struct {
	BaseURL        string `json:"base_url"`
	Protocol       int16  `json:"protocol"`
	KeyFingerprint string `json:"key_fingerprint"`
	UpstreamModel  string `json:"upstream_model"`
	RPM            int    `json:"rpm_limit"`
	TPM            int    `json:"tpm_limit"`
	// ProxyRev 是出站代理的版本：换过代理（含去掉）后补充重提不能复用换代理前的报告
	ProxyRev int `json:"proxy_rev"`
}

// Snapshot 是 asset_versions.snapshot（接口地址、模型映射、限速的快照，不含凭证）。
type Snapshot struct {
	BaseURL          string            `json:"base_url"`
	BaseHost         string            `json:"base_host"`
	Protocol         string            `json:"protocol"`
	SourceTag        string            `json:"source_tag"`
	KeyMasked        string            `json:"key_masked"`
	KeyFingerprint   string            `json:"key_fingerprint"`
	TimeoutSec       int               `json:"timeout_sec"`
	StreamTimeoutSec int               `json:"stream_timeout_sec"`
	Listings         []snapshotListing `json:"listings"`
	Change           string            `json:"change"` // submit / key_change / address_change / config_change / proxy_change
	// 出站代理（不含凭证）与代理版本号；没配代理时 proxy 省略（去掉代理也会让 proxy_rev 变化）
	Proxy           *snapProxy `json:"proxy,omitempty"`
	ProxyRev        int        `json:"proxy_rev,omitempty"`
	TermsAcceptedAt *time.Time `json:"terms_accepted_at,omitempty"`
	TermsVersion    string     `json:"terms_version,omitempty"`
}

type snapProxy struct {
	Scheme         string `json:"scheme"`
	Host           string `json:"host"`
	Port           int    `json:"port"`
	AuthConfigured bool   `json:"auth_configured"`
}

type snapshotListing struct {
	ListingID     string `json:"listing_id"`
	ModelCode     string `json:"model_code"`
	UpstreamModel string `json:"upstream_model"`
	RPM           int    `json:"rpm_limit"`
	TPM           int    `json:"tpm_limit"`
	PriceID       string `json:"price_id,omitempty"`
	PriceIn       int64  `json:"price_in_micros_per_m"`
	PriceOut      int64  `json:"price_out_micros_per_m"`
	// OverheadBearer 是提交时的承担方式（seller / buyer）。不进 listingConfig：承担方式不影响实测，补充后重提可复用报告。
	OverheadBearer string `json:"overhead_bearer,omitempty"`
}

// newVersion 写一个资产版本（version_no 递增）。
func newVersion(ctx context.Context, q db.Querier, assetID, createdBy int64, s Snapshot, now time.Time) (int64, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return 0, err
	}
	id := ids.New()
	var cb any
	if createdBy != 0 {
		cb = createdBy
	}
	_, err = q.Exec(ctx, `INSERT INTO asset_versions (id, asset_id, version_no, snapshot, created_by, created_at)
		VALUES ($1, $2, COALESCE((SELECT max(version_no) FROM asset_versions WHERE asset_id = $2), 0) + 1, $3, $4, $5)`, id, assetID, b, cb, now)
	return id, err
}

func snapshotFor(ctx context.Context, q db.Querier, a *Asset, change string) (Snapshot, error) {
	s := Snapshot{BaseURL: a.BaseURL, BaseHost: a.BaseHost, Protocol: enum.Protocol(a.Protocol).Code(), SourceTag: enum.SourceTag(a.SourceTag).Code(),
		KeyMasked: maskKey(a.KeyFingerprint), KeyFingerprint: a.KeyFingerprint, TimeoutSec: a.TimeoutSec, StreamTimeoutSec: a.StreamTimeoutSec,
		Change: change, Listings: []snapshotListing{}, ProxyRev: a.ProxyRev}
	if a.HasProxy() {
		s.Proxy = &snapProxy{Scheme: enum.ProxyScheme(*a.ProxyScheme).Code(), Host: *a.ProxyHost, Port: *a.ProxyPort, AuthConfigured: a.ProxyUserSet}
	}
	rows, err := q.Query(ctx, `SELECT l.id, l.model_code, COALESCE(l.pending_upstream_model, l.upstream_model), COALESCE(l.pending_rpm_limit, l.rpm_limit),
		COALESCE(l.pending_tpm_limit, l.tpm_limit), l.current_price_id, COALESCE(p.price_in, 0), COALESCE(p.price_out, 0), l.overhead_bearer
		FROM listings l LEFT JOIN listing_prices p ON p.id = l.current_price_id WHERE l.asset_id = $1 AND l.po_item_id IS NULL ORDER BY l.model_code`, a.ID)
	if err != nil {
		return s, err
	}
	defer rows.Close()
	for rows.Next() {
		var sl snapshotListing
		var id int64
		var pid *int64
		var bearer int16
		if err := rows.Scan(&id, &sl.ModelCode, &sl.UpstreamModel, &sl.RPM, &sl.TPM, &pid, &sl.PriceIn, &sl.PriceOut, &bearer); err != nil {
			return s, err
		}
		sl.OverheadBearer = enum.OverheadBearer(bearer).Code()
		sl.ListingID = ids.Format(ids.Listing, id)
		if pid != nil {
			sl.PriceID = ids.Format(ids.ListingPrice, *pid)
		}
		s.Listings = append(s.Listings, sl)
	}
	return s, rows.Err()
}

// reusableReport 判断补充后重提能否复用验真报告：上一张审核单是「待补充」、接入配置（地址、协议、Key、上游模型名、限速、出站代理版本）没变，
// 且 verification 认可该版本 7 天内未失败的全量验真报告。可复用时返回原资产版本与报告。
// 承担方式为 buyer 而挂牌没有大于 0 的实测附加量时不复用（F6：buyer 必须由 V17 实测出非空值才能上架；
// 待补充期间在草稿里改成 buyer 的，走完整上架验真，实测为 0 时由 V17 写回按 seller）。
func reusableReport(ctx context.Context, q db.Querier, a *Asset, l *Listing) (versionID, reportID int64, ok bool, err error) {
	if l.OverheadBearer == enum.OverheadBuyer && (l.OverheadIn == nil || *l.OverheadIn <= 0) {
		return 0, 0, false, nil
	}
	last, err := reviewdb.Latest(ctx, q, l.ID)
	if errors.Is(err, reviewdb.ErrNotFound) {
		return 0, 0, false, nil
	}
	if err != nil || last.Status != enum.ReviewNeedMore || last.AssetVersionID == nil {
		return 0, 0, false, err
	}
	var snap Snapshot
	var raw []byte
	if err := q.QueryRow(ctx, `SELECT snapshot FROM asset_versions WHERE id = $1`, *last.AssetVersionID).Scan(&raw); err != nil {
		return 0, 0, false, err
	}
	if json.Unmarshal(raw, &snap) != nil {
		return 0, 0, false, nil
	}
	want := listingConfig{BaseURL: a.BaseURL, Protocol: a.Protocol, KeyFingerprint: a.KeyFingerprint, UpstreamModel: l.UpstreamModel, RPM: l.RPM, TPM: l.TPM,
		ProxyRev: a.ProxyRev}
	for _, sl := range snap.Listings {
		if sl.ListingID != ids.Format(ids.Listing, l.ID) {
			continue
		}
		got := listingConfig{BaseURL: snap.BaseURL, Protocol: protoOf(snap.Protocol), KeyFingerprint: snap.KeyFingerprint, UpstreamModel: sl.UpstreamModel, RPM: sl.RPM, TPM: sl.TPM,
			ProxyRev: snap.ProxyRev}
		if got != want {
			return 0, 0, false, nil
		}
		rid, ok, err := vfyReusable(ctx, q, l.ID, *last.AssetVersionID)
		return *last.AssetVersionID, rid, ok, err
	}
	return 0, 0, false, nil
}

func protoOf(code string) int16 {
	v, err := enum.ParseProtocol(code)
	if err != nil {
		return 0
	}
	return v
}

// POST /api/console/sell/assets/{id}/submit：第三步。生成资产版本、草稿挂牌进入验真中（注册验真 deployment、建审核单「待验真」）。
func submitAsset(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		aid, err := httpx.PathID(r, "id", ids.Asset)
		if err != nil {
			return err
		}
		var req submitReq
		if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
			return err
		}
		if !req.AcceptTerms {
			return httpx.BadRequest("请先勾选卖家保证条款摘要")
		}
		if len(req.TermsVersion) > 40 {
			return httpx.BadRequest("terms_version 过长")
		}
		want := map[int64]bool{}
		for _, s := range req.ListingIDs {
			id, err := ids.Parse(ids.Listing, s)
			if err != nil {
				return httpx.BadRequest("listing_ids 格式不对")
			}
			want[id] = true
		}
		uid := uidOf(ctx)
		now := nowOf(d)
		maxVerify := settingInt(ctx, d.Settings, settings.VerifyDailyMax, 3)
		var resp submitResp
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			var err error
			resp, err = submitAssetTx(ctx, tx, aid, uid, want, req.TermsVersion, maxVerify, now)
			return err
		})
		if err != nil {
			return err
		}
		httpx.OK(w, resp)
		return nil
	})
}

// submitAssetTx 是第三步的事务体（POST /assets/{id}/submit 与导入上游平台的提交共用；规则见 submitAsset）。
// want 为空时提交全部草稿挂牌。
func submitAssetTx(ctx context.Context, tx pgx.Tx, aid, uid int64, want map[int64]bool, termsVersion string, maxVerify int64, now time.Time) (submitResp, error) {
	resp := submitResp{AssetID: ids.Format(ids.Asset, aid), Listings: []submitListingR{}}
	a, err := GetAsset(ctx, tx, aid, true)
	if err != nil || a.SellerID != uid {
		return resp, httpx.NotFound("资产不存在")
	}
	if a.KeyDestroyedAt != nil {
		return resp, httpx.Conflict("该资产的 Key 已按保留期销毁，请先更换 Key")
	}
	if a.PendingKind != nil {
		return resp, httpx.Conflict("该资产有待生效的接入配置变更，等它验真结束后再提交")
	}
	// 预检 V0（地址安全 + 连通性）必须通过：取最近一次发现任务
	var pst int16
	var pres []byte
	err = tx.QueryRow(ctx, `SELECT status, result FROM asset_probe_tasks WHERE asset_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1`, aid).Scan(&pst, &pres)
	if db.IsNoRows(err) {
		return resp, httpx.Conflict("请先完成第 1 步「检测并拉取模型」")
	}
	if err != nil {
		return resp, err
	}
	if pst != ProbeDone {
		return resp, httpx.Conflict("第 1 步的连通检测还没有完成，请稍后再提交")
	}
	var dr DiscoveryResult
	_ = json.Unmarshal(pres, &dr)
	if dr.Connectivity != "pass" {
		return resp, httpx.Conflict("第 1 步的连通检测未通过，不能提交：" + dr.ErrorMessage)
	}
	rows, err := tx.Query(ctx, `SELECT `+ListingCols+` FROM listings l WHERE l.asset_id = $1 AND l.status = $2 ORDER BY l.model_code FOR UPDATE`, aid, enum.ListingDraft)
	if err != nil {
		return resp, err
	}
	var drafts []*Listing
	for rows.Next() {
		l, err := scanListing(rows)
		if err != nil {
			rows.Close()
			return resp, err
		}
		if len(want) == 0 || want[l.ID] {
			drafts = append(drafts, l)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return resp, err
	}
	if len(drafts) == 0 {
		return resp, httpx.Conflict("没有可提交的草稿挂牌")
	}
	// 在售挂牌数上限（seller_profiles.listing_limit；验真中、待审核、已上架、已暂停都占名额）
	var limit, used int
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT listing_limit FROM seller_profiles WHERE user_id = $1), 5),
		(SELECT count(*) FROM listings WHERE seller_id = $1 AND status IN ($2, $3, $4, $5))`,
		uid, enum.ListingVerifying, enum.ListingPendingReview, enum.ListingListed, enum.ListingPaused).Scan(&limit, &used); err != nil {
		return resp, err
	}
	if used+len(drafts) > limit {
		return resp, httpx.Conflict(fmt.Sprintf("在售挂牌数上限 %d，当前已占用 %d 个", limit, used))
	}
	for _, l := range drafts {
		m, err := pricing.LoadModel(ctx, tx, l.ModelCode)
		if err != nil {
			return resp, err
		}
		if err := listable(m); err != nil {
			return resp, err
		}
		if l.CurrentPriceID == nil {
			return resp, httpx.BadRequest(l.ModelCode + " 还没有定价")
		}
		v, err := pricing.GetVersion(ctx, tx, *l.CurrentPriceID)
		if err != nil {
			return resp, err
		}
		cs := v.CacheSupported
		cr, cw := int64(v.Prices.CacheRead), int64(v.Prices.CacheWrite)
		if _, err := pricing.Validate(m, pricing.PriceInput{In: int64(v.Prices.In), Out: int64(v.Prices.Out), CacheRead: &cr, CacheWrite: &cw, CacheSupported: &cs}); err != nil {
			return resp, err // 参考价变了导致超出新上限
		}
		var n int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM listing_reviews WHERE listing_id = $1 AND submitted_at > $2 AND reused_report = false`,
			l.ID, now.Add(-24*time.Hour)).Scan(&n); err != nil {
			return resp, err
		}
		if n >= maxVerify {
			return resp, httpx.E(httpx.CodeTooManyRequests, l.ModelCode+" 24 小时内的验真次数已达上限，请稍后再提交")
		}
	}
	snap, err := snapshotFor(ctx, tx, a, "submit")
	if err != nil {
		return resp, err
	}
	snap.TermsAcceptedAt, snap.TermsVersion = &now, termsVersion
	vid, err := newVersion(ctx, tx, aid, uid, snap, now)
	if err != nil {
		return resp, err
	}
	resp.AssetVersionID = ids.Format(ids.AssetVersion, vid)
	if _, err := tx.Exec(ctx, `UPDATE assets SET current_version_id = $2, updated_at = $3 WHERE id = $1`, aid, vid, now); err != nil {
		return resp, err
	}
	for _, l := range drafts {
		oldVid, reportID, reuse, err := reusableReport(ctx, tx, a, l)
		if err != nil {
			return resp, err
		}
		out := submitListingR{ListingID: ids.Format(ids.Listing, l.ID), ModelCode: l.ModelCode, ReusedReport: reuse}
		if reuse {
			// 补充后重提且接入配置没变：复用 7 天内的验真报告，直接进人工审核（不注册验真 deployment）
			if err := Transition(ctx, tx, l, Move{To: enum.ListingVerifying, Now: now, NoSync: true, Action: "listing.submit"}); err != nil {
				return resp, asHTTP(err)
			}
			if err := Transition(ctx, tx, l, Move{To: enum.ListingPendingReview, Now: now, NoSync: true, Action: "listing.reuse_report"}); err != nil {
				return resp, asHTTP(err)
			}
			if _, err := tx.Exec(ctx, `UPDATE listings SET last_report_id = $2 WHERE id = $1`, l.ID, reportID); err != nil {
				return resp, err
			}
			rid, err := reviewdb.Create(ctx, tx, reviewdb.New{ListingID: l.ID, AssetVersionID: oldVid, Type: enum.ReviewNew, Status: enum.ReviewPending,
				ApplicantID: uid, ReportID: reportID, ReusedReport: true, Now: now})
			if err != nil {
				return resp, err
			}
			out.ReviewID = ids.Format(ids.ListingReview, rid)
		} else {
			if err := Transition(ctx, tx, l, Move{To: enum.ListingVerifying, Now: now, Action: "listing.submit"}); err != nil {
				return resp, asHTTP(err)
			}
			rid, err := reviewdb.Create(ctx, tx, reviewdb.New{ListingID: l.ID, AssetVersionID: vid, Type: enum.ReviewNew, Status: enum.ReviewAwaitVerify,
				ApplicantID: uid, Now: now})
			if errors.Is(err, reviewdb.ErrActiveExists) {
				return resp, httpx.Conflict(l.ModelCode + " 已有进行中的审核单")
			}
			if err != nil {
				return resp, err
			}
			if err := startListingVerification(ctx, tx, l.ID, vid, uid); err != nil {
				return resp, err
			}
			out.ReviewID = ids.Format(ids.ListingReview, rid)
		}
		out.Status = enum.ListingStatus(l.Status)
		resp.Listings = append(resp.Listings, out)
	}
	return resp, nil
}
