package asset

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/account/signals"
	"speedtoken/server/internal/app"
	"speedtoken/server/internal/catalog"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/proxyaddr"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/pricing"
	"speedtoken/server/internal/pricing/upcost"
)

// 导入上游平台第二、三步：
//   - 方式 A：卖家粘贴每个分组的 Key（可多行）；
//   - 方式 B：卖家当场提交访问令牌，api 读分组、为勾选的分组建 Key（Key 当场封装进新建的草稿资产，不回传浏览器，第 0 节第 5 条）；
//   - 两种方式第二步结束时都是「每个分组一个草稿资产 + 一条发现任务」；
//   - 预览：读每个分组最新的发现结果，逐模型算成本、建议价、限价、下限、净利润率；
//   - 提交：每个分组复用第二步、第三步的事务体（校验、验真次数、条款勾选完全一样），分组之间各自一个事务。

const maxImportGroups = 30

// groupIn 是建一个分组草稿资产的输入（方式 A、B 共用）。
type groupIn struct {
	Name     string
	Note     string
	Protocol int16
	MultPPM  *int64
	Ref      *int64
	Key      []byte // 调用方负责清零
}

// groupResult 是方式 A、B 每一行的结果。
type groupResult struct {
	Index     int          `json:"index"`
	OK        bool         `json:"ok"`
	AssetID   *string      `json:"asset_id"`
	TaskID    *string      `json:"task_id"`
	Name      string       `json:"name"`
	KeyMasked *string      `json:"key_masked"`
	Error     *platformErr `json:"error"`
}

// parseGroupProtocol 解析分组协议：只支持 openai、anthropic。
func parseGroupProtocol(s string) (int16, error) {
	v, err := enum.ParseProtocol(strings.TrimSpace(s))
	if err != nil || (v != enum.ProtocolOpenAI && v != enum.ProtocolAnthropic) {
		return 0, httpx.BadRequest("协议只能是 openai 或 anthropic")
	}
	return v, nil
}

// parseOptMult 解析可选的公布倍率（十进制字符串）；空串为 nil。
func parseOptMult(s string) (*int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	v, err := upcost.ParseDecimal(s, upcost.Unit)
	if err != nil || !upcost.ValidMult(v) {
		return nil, httpx.BadRequest("倍率须大于 0、不超过 100，最多 6 位小数")
	}
	return &v, nil
}

func checkGroupText(name, note string) error {
	if msg := CheckGroupName(name); msg != "" {
		return httpx.BadRequest(msg)
	}
	if msg := CheckSummary(note); msg != "" {
		return httpx.BadRequest(strings.Replace(msg, "简介", "分组说明", 1))
	}
	return nil
}

// groupAssetName 是分组资产名「<平台名> · <分组名>」，截到 30 字。
func groupAssetName(platform, group string) string {
	return clipRunes(platform+" · "+group, 30)
}

// platformProxyFor 处理第二步请求里的代理：平台已配代理时必须当场重新提交同一个代理（api 只能加密、不能转封，第 0 节第 3 条）。
// 返回校验过的代理地址（不配代理为 nil）。
func platformProxyFor(ctx context.Context, d *app.Deps, uid int64, p *Platform, raw json.RawMessage) (*proxyaddr.Addr, error) {
	op, in, err := decodeProxyField(raw)
	if err != nil {
		return nil, err
	}
	if op != proxySet {
		if p.HasProxy() {
			return nil, httpx.BadRequest("该平台配置了出站代理：新增分组时请重新填写同一个代理（账号密码不保存在平台上）")
		}
		return nil, nil
	}
	addr, err := resolveProxy(ctx, d, uid, in)
	if err != nil {
		return nil, err
	}
	if p.HasProxy() && (int16(addr.Scheme) != *p.ProxyScheme || addr.Host != *p.ProxyHost || addr.Port != *p.ProxyPort) {
		return nil, httpx.BadRequest("代理与平台已配置的不一致；要更换代理请用「修改地址或代理」")
	}
	if _, err := sealProxy(d, p.ID, addr); err != nil {
		return nil, err
	}
	return &addr, nil
}

// createGroupAsset 建一个分组草稿资产：Key 封装、主机名 + Key 去重、上游主机名信号、资产行（带平台字段）、
// 公布倍率与变动记录（source 2）、平台余额 Key 缺省为第一个分组、代理（按资产封一份）、发现任务。在调用方的事务里执行。
func createGroupAsset(ctx context.Context, tx pgx.Tx, d *app.Deps, p *Platform, ep *Endpoint, uid int64, g groupIn, addr *proxyaddr.Addr, now time.Time) (groupResult, error) {
	var res groupResult
	fp := crypto.Fingerprint(string(g.Key))
	m := maskKey(fp)
	res.KeyMasked = &m
	var dupSeller int64
	err := tx.QueryRow(ctx, `SELECT seller_id FROM assets WHERE base_host = $1 AND (api_key_fingerprint = $2 OR pending_key_fingerprint = $2) AND deleted_at IS NULL LIMIT 1`,
		ep.Host, fp).Scan(&dupSeller)
	switch {
	case err == nil && dupSeller != uid:
		return res, httpx.Conflict("同一个接口域名加同一个 Key 已挂在其他账号名下，不能重复上架")
	case err == nil:
		return res, httpx.Conflict("这个 Key 已登记为你的另一个资产")
	case !db.IsNoRows(err):
		return res, err
	}
	om, err := matchOfficial(ctx, tx, ep.Host, g.Protocol)
	if err != nil {
		return res, err
	}
	source, proto := enum.SourceRelay, g.Protocol
	var endpointID *int64
	if om != nil {
		source, proto, endpointID = enum.SourceOfficial, om.Protocol, &om.ID
	}
	if err := signals.Record(ctx, tx, d.Hasher, uid, enum.SignalUpstreamHost, ep.Host, now); err != nil {
		return res, err
	}
	id := ids.New()
	var sp *sealedProxy
	if addr != nil {
		if sp, err = newSealedProxy(d, id, *addr); err != nil {
			return res, err
		}
	}
	sealed, err := d.Encrypter.SealFor(ctx, crypto.PurposeUpstreamKey, g.Key, KeyAAD(id))
	if err != nil {
		return res, err
	}
	pid := p.ID
	gname := strings.TrimSpace(g.Name)
	row := assetRow{ID: id, SellerID: uid, Name: groupAssetName(p.Name, gname), EP: ep, Protocol: proto, Source: source, EndpointID: endpointID,
		Sealed: sealed, Fingerprint: fp, TimeoutSec: 600, StreamTimeoutSec: 60, Now: now,
		PlatformID: &pid, GroupName: &gname, GroupNote: strPtr(strings.TrimSpace(g.Note)), GroupRef: g.Ref}
	if g.MultPPM != nil {
		cs := enum.CostSourcePublished
		row.CostMultPPM, row.CostSource = g.MultPPM, &cs
	}
	if err := insertAssetRow(ctx, tx, row); err != nil {
		if db.IsUniqueViolation(err, "assets_endpoint_key_uq") {
			return res, httpx.Conflict("同一个接口域名加同一个 Key 已登记为资产")
		}
		return res, err
	}
	if g.MultPPM != nil {
		if _, err := insertCostChange(ctx, tx, id, p.ID, uid, enum.CostSourcePublished, nil, nil, *g.MultPPM, upcost.Unit, now); err != nil {
			return res, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE supplier_platforms SET balance_key_asset_id = COALESCE(balance_key_asset_id, $2), updated_at = $3 WHERE id = $1`, p.ID, id, now); err != nil {
		return res, err
	}
	if sp != nil {
		if err := setFormalProxy(ctx, tx, id, sp, now); err != nil {
			return res, err
		}
	}
	tid, err := enqueueProbe(ctx, tx, id, uid, now)
	if err != nil {
		return res, err
	}
	aidS, tidS := ids.Format(ids.Asset, id), ids.Format(ProbeTaskKind, tid)
	res.OK, res.AssetID, res.TaskID, res.Name = true, &aidS, &tidS, gname
	after := map[string]any{"platform_id": ids.Format(ids.SupplierPlatform, p.ID), "group_name": gname, "base_url": ep.BaseURL,
		"protocol": enum.Protocol(proto).Code(), "source_tag": enum.SourceTag(source).Code(), "key": m}
	if g.MultPPM != nil {
		after["published_mult"] = upcost.FormatDecimal(*g.MultPPM, upcost.Unit)
	}
	if sp != nil {
		after["proxy"] = sp.Display
	}
	return res, audit.Write(ctx, tx, audit.Entry{Action: "asset.create", ObjectType: "asset", ObjectID: aidS, After: after})
}

// setPlatformProxyDisplay 第一次带代理建分组时，平台记下代理的展示字段。
func setPlatformProxyDisplay(ctx context.Context, q db.Querier, p *Platform, addr *proxyaddr.Addr, now time.Time) error {
	if addr == nil || p.HasProxy() {
		return nil
	}
	_, err := q.Exec(ctx, `UPDATE supplier_platforms SET proxy_scheme = $2, proxy_host = $3, proxy_port = $4, proxy_user_set = $5, updated_at = $6 WHERE id = $1`,
		p.ID, int16(addr.Scheme), addr.Host, addr.Port, addr.HasAuth(), now)
	return err
}

// buildGroups 逐行在各自的事务里建分组资产；单行错误写进该行，其他行照建。prepared 里 err 非空的行直接记错。
func buildGroups(ctx context.Context, d *app.Deps, p *Platform, ep *Endpoint, uid int64, rows []preparedGroup, addr *proxyaddr.Addr, now time.Time) ([]groupResult, error) {
	out := make([]groupResult, 0, len(rows))
	for i, pg := range rows {
		res := groupResult{Index: i, Name: strings.TrimSpace(pg.in.Name)}
		if pg.err != nil {
			res.Error = rowErr(pg.err)
			if pg.keyMasked != "" {
				res.KeyMasked = &pg.keyMasked
			}
			out = append(out, res)
			continue
		}
		err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			lp, err := getPlatform(ctx, tx, p.ID, uid, true)
			if err != nil {
				return err
			}
			r, err := createGroupAsset(ctx, tx, d, lp, ep, uid, pg.in, addr, now)
			r.Index = i
			res = r
			if err != nil {
				return err
			}
			return setPlatformProxyDisplay(ctx, tx, lp, addr, now)
		})
		if err != nil {
			// 内部错误（加密、数据库）也按行记错、继续后面的行：方式 B 的 Key 已在上游建好，整体返回 500 会让卖家不知道哪些行已建、哪些 Key 要撤销
			internal := httpx.AsError(err).Code == httpx.CodeInternal
			if internal && d.Log != nil {
				d.Log.Error("asset: create group asset failed", "platform", ids.Format(ids.SupplierPlatform, p.ID), "row", i, "err", err)
			}
			res.OK, res.AssetID, res.TaskID, res.Error = false, nil, nil, rowErr(err)
			res.Name = strings.TrimSpace(pg.in.Name)
			if pg.keyMasked != "" {
				res.KeyMasked = &pg.keyMasked
			}
			if pg.upstreamKey {
				res.Error.Message += "。上游已创建 Key「SpeedToken-" + res.Name + "」（" + pg.keyMasked + "）但未保存，请到上游后台删除该 Key 后再重试"
			}
		}
		out = append(out, res)
	}
	return out, nil
}

type preparedGroup struct {
	in          groupIn
	err         error
	keyMasked   string
	upstreamKey bool // 方式 B：Key 由系统在上游新建（未保存时要提示卖家撤销）
}

func zeroGroups(rows []preparedGroup) {
	for _, r := range rows {
		crypto.Zero(r.in.Key)
	}
}

type keyRowReq struct {
	Name     string `json:"name"`
	APIKey   string `json:"api_key"`
	Protocol string `json:"protocol"`
	Mult     string `json:"mult"`
	Note     string `json:"note"`
}

// POST /api/console/sell/platforms/{id}/groups（方式 A，最多 30 行）。
func addGroupsByKey(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		uid := uidOf(ctx)
		var req struct {
			Proxy  json.RawMessage `json:"proxy"`
			Groups []keyRowReq     `json:"groups"`
		}
		if err := httpx.ReadJSON(w, r, &req, 256<<10); err != nil {
			return err
		}
		if len(req.Groups) == 0 || len(req.Groups) > maxImportGroups {
			return httpx.BadRequest("一次填写 1～30 个分组")
		}
		p, err := platformFromPath(ctx, d.DB, r.PathValue("id"), uid, false)
		if err != nil {
			return err
		}
		ep, err := checkerFor(ctx, d).Check(ctx, p.BaseURL)
		if err != nil {
			return addrHTTP(ctx, d, uid, err)
		}
		addr, err := platformProxyFor(ctx, d, uid, p, req.Proxy)
		if err != nil {
			return err
		}
		rows := make([]preparedGroup, len(req.Groups))
		defer zeroGroups(rows)
		seenKey, seenName := map[string]bool{}, map[string]bool{}
		for i, g := range req.Groups {
			pg := &rows[i]
			pg.in.Name, pg.in.Note = strings.TrimSpace(g.Name), strings.TrimSpace(g.Note)
			key := strings.TrimSpace(g.APIKey)
			req.Groups[i].APIKey = ""
			if err := checkAPIKey(key); err != nil {
				pg.err = err
				continue
			}
			fp := crypto.Fingerprint(key)
			pg.keyMasked = maskKey(fp)
			if seenKey[fp] {
				pg.err = httpx.BadRequest("与前面的行 Key 重复")
				continue
			}
			seenKey[fp] = true
			if err := checkGroupText(pg.in.Name, pg.in.Note); err != nil {
				pg.err = err
				continue
			}
			if seenName[pg.in.Name] {
				pg.err = httpx.BadRequest("与前面的行分组名重复")
				continue
			}
			seenName[pg.in.Name] = true
			if pg.in.Protocol, err = parseGroupProtocol(g.Protocol); err != nil {
				pg.err = err
				continue
			}
			if pg.in.MultPPM, err = parseOptMult(g.Mult); err != nil {
				pg.err = err
				continue
			}
			pg.in.Key = []byte(key)
		}
		results, err := buildGroups(ctx, d, p, ep, uid, rows, addr, nowOf(d))
		if err != nil {
			return err
		}
		httpx.OK(w, map[string]any{"groups": results})
		return nil
	})
}

// methodBPlatform 校验方式 B 的前提：平台类型是 sub2api、没配出站代理（第 0 节第 4 条）。
func methodBPlatform(ctx context.Context, d *app.Deps, r *http.Request) (*Platform, error) {
	p, err := platformFromPath(ctx, d.DB, r.PathValue("id"), uidOf(ctx), false)
	if err != nil {
		return nil, err
	}
	if p.Type != enum.PlatformSub2API {
		return nil, httpx.Conflict("只有 Sub2API 平台可以用访问令牌读取分组，请改用「粘贴分组 Key」")
	}
	if p.HasProxy() {
		return nil, httpx.Conflict("配置了出站代理的平台不能用访问令牌读取分组，请改用「粘贴分组 Key」")
	}
	return p, nil
}

func checkToken(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 4096 || strings.ContainsAny(s, " \t\r\n") {
		return "", httpx.BadRequest("请填写访问令牌")
	}
	return s, nil
}

// POST /api/console/sell/platforms/{id}/groups/read（方式 B 读分组）。令牌只用于这一次请求。
func readGroups(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		var req struct {
			AccessToken string `json:"access_token"`
		}
		if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
			return err
		}
		token, err := checkToken(req.AccessToken)
		req.AccessToken = ""
		if err != nil {
			return err
		}
		p, err := methodBPlatform(ctx, d, r)
		if err != nil {
			return err
		}
		groups, err := readUpstreamGroups(ctx, d, p, token)
		token = ""
		if err != nil {
			return err
		}
		if err := audit.Write(ctx, d.DB, audit.Entry{Action: "supplier_platform.groups_read", ObjectType: "supplier_platform",
			ObjectID: ids.Format(ids.SupplierPlatform, p.ID), After: map[string]any{"groups_n": len(groups)}}); err != nil {
			return err
		}
		httpx.OK(w, map[string]any{"groups": groups})
		return nil
	})
}

type fromUpstreamRow struct {
	Ref           int64   `json:"ref"`
	Name          string  `json:"name"`
	Note          string  `json:"note"`
	Protocol      string  `json:"protocol"`
	PublishedMult *string `json:"published_mult"`
}

// POST /api/console/sell/platforms/{id}/groups/from-upstream（方式 B 建 Key 并建草稿，最多 30 个）。
// 每个勾选分组在上游建一个 Key，立刻封装进新建的草稿资产并清零；单个失败不影响其他。
func addGroupsFromUpstream(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		uid := uidOf(ctx)
		var req struct {
			AccessToken string            `json:"access_token"`
			Groups      []fromUpstreamRow `json:"groups"`
		}
		if err := httpx.ReadJSON(w, r, &req, 64<<10); err != nil {
			return err
		}
		token, err := checkToken(req.AccessToken)
		req.AccessToken = ""
		if err != nil {
			return err
		}
		if len(req.Groups) == 0 || len(req.Groups) > maxImportGroups {
			return httpx.BadRequest("一次选择 1～30 个分组")
		}
		p, err := methodBPlatform(ctx, d, r)
		if err != nil {
			return err
		}
		ep, err := checkerFor(ctx, d).Check(ctx, p.BaseURL)
		if err != nil {
			return addrHTTP(ctx, d, uid, err)
		}
		c, origin, err := platformHTTP(ctx, d, p)
		if err != nil {
			return err
		}
		rows := make([]preparedGroup, len(req.Groups))
		defer zeroGroups(rows)
		seenRef, seenName := map[int64]bool{}, map[string]bool{}
		for i, g := range req.Groups {
			pg := &rows[i]
			pg.in.Name, pg.in.Note = strings.TrimSpace(g.Name), strings.TrimSpace(g.Note)
			if g.Ref <= 0 || seenRef[g.Ref] {
				pg.err = httpx.BadRequest("分组编号不对或重复")
				continue
			}
			seenRef[g.Ref] = true
			if err := checkGroupText(pg.in.Name, pg.in.Note); err != nil {
				pg.err = err
				continue
			}
			if seenName[pg.in.Name] {
				pg.err = httpx.BadRequest("与前面的行分组名重复")
				continue
			}
			seenName[pg.in.Name] = true
			if pg.in.Protocol, err = parseGroupProtocol(g.Protocol); err != nil {
				pg.err = err
				continue
			}
			if g.PublishedMult != nil {
				if pg.in.MultPPM, err = parseOptMult(*g.PublishedMult); err != nil {
					pg.err = err
					continue
				}
			}
			ref := g.Ref
			pg.in.Ref = &ref
			key, err := createUpstreamKey(ctx, c, origin, token, g.Ref, pg.in.Name)
			if err != nil {
				pg.err = err
				if errors.Is(err, errTokenInvalid) {
					// 令牌失效：后面的行不再请求上游
					for k := i + 1; k < len(rows); k++ {
						rows[k].in.Name, rows[k].err = strings.TrimSpace(req.Groups[k].Name), errTokenInvalid
					}
					break
				}
				continue
			}
			pg.in.Key = key
			pg.keyMasked = maskKey(crypto.Fingerprint(string(key)))
			pg.upstreamKey = true
		}
		token = ""
		results, err := buildGroups(ctx, d, p, ep, uid, rows, nil, nowOf(d))
		if err != nil {
			return err
		}
		okN := 0
		for _, x := range results {
			if x.OK {
				okN++
			}
		}
		if err := audit.Write(ctx, d.DB, audit.Entry{Action: "supplier_platform.keys_create", ObjectType: "supplier_platform",
			ObjectID: ids.Format(ids.SupplierPlatform, p.ID), After: map[string]any{"keys_n": okN, "failed_n": len(results) - okN}}); err != nil {
			return err
		}
		httpx.OK(w, map[string]any{"groups": results})
		return nil
	})
}

// ---- 预览 ----

type limitPair struct {
	In  int64 `json:"in"`
	Out int64 `json:"out"`
}

type previewRow struct {
	UpstreamModel string  `json:"upstream_model"`
	ModelCode     *string `json:"model_code"`
	DisplayName   *string `json:"display_name"`
	Listable      bool    `json:"listable"`
	// BaselinePending：模型还没有验真基线，上架走「首个上架采集」（转人工审核）
	BaselinePending bool `json:"baseline_pending"`
	CatalogMissing  bool `json:"catalog_missing"`
	// MatchedBy / Suggestions：同 DiscoveredModel（按名称推断的对应、没对上时的候选）
	MatchedBy    string                   `json:"matched_by,omitempty"`
	Suggestions  []catalog.MatchCandidate `json:"suggestions,omitempty"`
	Mapped       bool                     `json:"mapped"` // 卖家手动指定了对应的平台模型（PUT model-map）
	Basis        *cost4DTO                `json:"basis_usd_micros"`
	Cost         cost4DTO                 `json:"cost"`
	Suggest      *price4DTO               `json:"suggest"`
	CacheKnown   bool                     `json:"cache_known"`
	CacheDefault bool                     `json:"cache_supported_default"`
	Capped       []string                 `json:"capped"`
	BelowFloor   bool                     `json:"below_floor"`
	Floor        *limitPair               `json:"floor"`
	Cap          *limitPair               `json:"cap"`
	Ref          *limitPair               `json:"ref"`
	MarginPPM    *int64                   `json:"margin_ppm"`
	Warnings     []string                 `json:"warnings"`
}

type previewGroup struct {
	AssetID    string           `json:"asset_id"`
	GroupName  string           `json:"group_name"`
	Protocol   enum.Protocol    `json:"protocol"`
	TaskStatus string           `json:"task_status"`
	Error      *string          `json:"error"`
	MultPPM    *int64           `json:"mult_ppm"`
	MultSource *enum.CostSource `json:"mult_source"`
	MarkupPPM  int64            `json:"markup_ppm"` // 本分组生效的加价（分组单独设的优先，否则平台的）
	// HasActiveListings 只读：分组已有在售、验真中、待审或暂停的挂牌（已提交过）。确认页据此把这类分组收进「其他分组」、默认不勾选。
	HasActiveListings bool `json:"has_active_listings"`
	// SubmittedBefore 只读：分组有挂牌提交过审核（有上架审核记录，含已撤回回草稿、已下架、未通过的）。
	// 确认页「待提交的分组」入口据此把这类分组也收进「其他分组」、默认不勾选，避免一键重复提交。
	SubmittedBefore bool         `json:"submitted_before"`
	Rows            []previewRow `json:"rows"`
}

type previewResp struct {
	PendingN   int            `json:"pending_n"`
	FeeRatePPM int64          `json:"fee_rate_ppm"`
	MarkupPPM  int64          `json:"markup_ppm"`
	FxPPM      int64          `json:"recharge_fx_ppm"`
	Notes      []string       `json:"notes"`
	Groups     []previewGroup `json:"groups"`
}

// GET /api/console/sell/platforms/{id}/import-preview
func importPreview(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		p, err := platformFromPath(ctx, d.DB, r.PathValue("id"), uidOf(ctx), false)
		if err != nil {
			return err
		}
		out, err := buildPreview(ctx, d, d.DB, p)
		if err != nil {
			return err
		}
		httpx.OK(w, out)
		return nil
	})
}

func buildPreview(ctx context.Context, d *app.Deps, q db.Querier, p *Platform) (*previewResp, error) {
	now := nowOf(d)
	out := &previewResp{FeeRatePPM: feeRatePPM(ctx, q, p.SellerID, now), MarkupPPM: p.MarkupPPM, FxPPM: p.FxPPM,
		Notes: []string{"long_context", "cache_write_1h"}, Groups: []previewGroup{}}
	w := pricing.CompositeWeights(ctx, d.Settings)
	aids, err := platformAssets(ctx, q, p.ID)
	if err != nil {
		return nil, err
	}
	for _, aid := range aids {
		g, pend, err := previewGroupOf(ctx, q, p, aid, out.FeeRatePPM, w)
		if err != nil {
			return nil, err
		}
		if pend {
			out.PendingN++
		}
		out.Groups = append(out.Groups, g)
	}
	return out, nil
}

// previewRowOf 算一个上游模型的预览行（挂牌还不存在：直接用 upcost 与 pricing.LoadUpstreamCost 同一套参数）。
func previewRowOf(ctx context.Context, q db.Querier, dm DiscoveredModel, proto int16, mult *int64, peak int64, p *Platform, feePPM int64, w pricing.Weights) (previewRow, error) {
	row := previewRow{UpstreamModel: dm.UpstreamModel, ModelCode: dm.ModelCode, DisplayName: dm.DisplayName, Capped: []string{}, Warnings: []string{},
		MatchedBy: dm.MatchedBy, Suggestions: dm.Suggestions}
	if dm.ModelCode == nil {
		row.CatalogMissing = true
		row.Warnings = append(row.Warnings, "cost_unknown")
		return row, nil
	}
	m, err := pricing.LoadModel(ctx, q, *dm.ModelCode)
	if errors.Is(err, pricing.ErrModelNotFound) {
		row.CatalogMissing = true
		row.Warnings = append(row.Warnings, "cost_unknown")
		return row, nil
	}
	if err != nil {
		return row, err
	}
	// 按目录当前状态判断能否上架（与 putListings 的 listable 同一规则；手动对应的行没有发现时的判断）
	row.DisplayName = &m.DisplayName
	row.Listable = listable(m) == nil && (proto != enum.ProtocolAnthropic || isClaude(m))
	row.BaselinePending = row.Listable && (m.Baseline == nil || *m.Baseline == "")
	b := m.Bounds()
	row.Floor = &limitPair{In: int64(b.FloorIn), Out: int64(b.FloorOut)}
	row.Cap = &limitPair{In: int64(b.CapIn), Out: int64(b.CapOut)}
	row.Ref = &limitPair{In: int64(m.Ref.In), Out: int64(m.Ref.Out)}
	if m.Kind != enum.ModelChat && m.Kind != 0 {
		row.Warnings = append(row.Warnings, "image_or_per_call")
	}
	basis, err := pricing.ModelBasis(ctx, q, m.Code)
	if err != nil {
		return row, err
	}
	if basis.In != nil || basis.Out != nil || basis.CacheRead != nil || basis.CacheWrite != nil {
		bd := cost4DTO{In: basis.In, Out: basis.Out, CacheRead: basis.CacheRead, CacheWrite: basis.CacheWrite}
		row.Basis = &bd
	}
	var mp int64
	if mult != nil {
		mp = *mult
	}
	c := upcost.Cost(basis, mp, peak, p.FxPPM, 0)
	row.Cost = cost4Of(c)
	row.CacheKnown = c.CacheKnown()
	row.CacheDefault = row.CacheKnown // 缓存基准价缺失：默认不支持缓存计价（第 0 节第 8 条）
	if !c.Known() {
		row.Warnings = append(row.Warnings, "cost_unknown")
		return row, nil
	}
	if !row.CacheKnown {
		row.Warnings = append(row.Warnings, "cache_unknown")
	}
	t, ok := upcost.Targets(c, p.MarkupPPM, feePPM, int64(b.CapIn), int64(b.CapOut))
	if !ok {
		row.Warnings = append(row.Warnings, "cost_unknown")
		return row, nil
	}
	sg := t.Prices
	if !t.CacheKnown {
		sg.CacheRead, sg.CacheWrite = sg.In, sg.In // 不支持缓存计价时缓存 token 按输入价
	}
	if m.EmbedLike() {
		sg.Out, sg.CacheRead, sg.CacheWrite = 0, sg.In, sg.In
	}
	row.Suggest = price4Ptr(sg)
	row.Capped = t.Capped
	if len(t.Capped) > 0 {
		row.Warnings = append(row.Warnings, "capped")
	}
	row.BelowFloor = sg.In < int64(b.FloorIn) || sg.Out < int64(b.FloorOut)
	if row.BelowFloor {
		row.Warnings = append(row.Warnings, "below_floor")
	}
	l := upcost.CheckLoss(sg, c, feePPM, upcost.Mix{}, w.In, w.Out, t.CacheKnown, 0, 0, 0)
	if l.Known {
		mg := l.MarginPPM
		row.MarginPPM = &mg
	}
	return row, nil
}

// ---- 提交 ----

type submitGroupReq struct {
	AssetID  string       `json:"asset_id"`
	Listings []listingRow `json:"listings"`
}

type submitGroupListing struct {
	ListingID string             `json:"listing_id"`
	ModelCode string             `json:"model_code"`
	Status    enum.ListingStatus `json:"status"`
}

type submitGroupResult struct {
	AssetID  string               `json:"asset_id"`
	OK       bool                 `json:"ok"`
	Error    *platformErr         `json:"error"`
	Listings []submitGroupListing `json:"listings"`
}

// POST /api/console/sell/platforms/{id}/submit：每个分组 = 第二步（挂牌与定价）+ 第三步（提交验真），各自一个事务；
// 至少一个分组成功后平台状态改为正常。
func submitImport(d *app.Deps) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		uid := uidOf(ctx)
		var req struct {
			AcceptTerms  bool             `json:"accept_terms"`
			TermsVersion string           `json:"terms_version"`
			Groups       []submitGroupReq `json:"groups"`
		}
		if err := httpx.ReadJSON(w, r, &req, 1<<20); err != nil {
			return err
		}
		if !req.AcceptTerms {
			return httpx.BadRequest("请先勾选卖家保证条款摘要")
		}
		if len(req.TermsVersion) > 40 {
			return httpx.BadRequest("terms_version 过长")
		}
		if len(req.Groups) == 0 || len(req.Groups) > maxImportGroups {
			return httpx.BadRequest("一次提交 1～30 个分组")
		}
		p, err := platformFromPath(ctx, d.DB, r.PathValue("id"), uid, false)
		if err != nil {
			return err
		}
		now := nowOf(d)
		defRPM := settingInt(ctx, d.Settings, settings.DefaultListingRPM, 60)
		defTPM := settingInt(ctx, d.Settings, settings.DefaultListingTPM, 200_000)
		maxVerify := settingInt(ctx, d.Settings, settings.VerifyDailyMax, 3)
		results := []submitGroupResult{}
		okN, listingsN := 0, 0
		for _, g := range req.Groups {
			res := submitGroupResult{AssetID: g.AssetID, Listings: []submitGroupListing{}}
			aid, perr := ids.Parse(ids.Asset, g.AssetID)
			err := perr
			if err == nil {
				err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
					res.Listings = res.Listings[:0]
					var pid *int64
					if err := tx.QueryRow(ctx, `SELECT platform_id FROM assets WHERE id = $1 AND seller_id = $2 AND deleted_at IS NULL`, aid, uid).Scan(&pid); err != nil {
						if db.IsNoRows(err) {
							return notFoundAsset
						}
						return err
					}
					if pid == nil || *pid != p.ID {
						return notFoundAsset
					}
					if len(g.Listings) == 0 {
						return httpx.BadRequest("至少选择 1 个模型")
					}
					if len(g.Listings) > 100 {
						return httpx.BadRequest("一次最多 100 个模型")
					}
					if err := putListingsTx(ctx, tx, aid, uid, g.Listings, defRPM, defTPM, now); err != nil {
						return err
					}
					sr, err := submitAssetTx(ctx, tx, aid, uid, nil, req.TermsVersion, maxVerify, now)
					if err != nil {
						return err
					}
					for _, l := range sr.Listings {
						res.Listings = append(res.Listings, submitGroupListing{ListingID: l.ListingID, ModelCode: l.ModelCode, Status: l.Status})
					}
					return nil
				})
			} else {
				err = notFoundAsset
			}
			if err != nil {
				if he := httpx.AsError(err); he.Code == httpx.CodeInternal {
					return err
				}
				res.Error, res.Listings = rowErr(err), []submitGroupListing{}
			} else {
				res.OK = true
				okN++
				listingsN += len(res.Listings)
			}
			results = append(results, res)
		}
		var dto PlatformDTO
		err = db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
			if okN > 0 {
				if _, err := tx.Exec(ctx, `UPDATE supplier_platforms SET status = $2, updated_at = $3 WHERE id = $1 AND status = $4`,
					p.ID, enum.SupplierPlatformActive, now, enum.SupplierPlatformDraft); err != nil {
					return err
				}
				if err := audit.Write(ctx, tx, audit.Entry{Action: "supplier_platform.import_submit", ObjectType: "supplier_platform",
					ObjectID: ids.Format(ids.SupplierPlatform, p.ID), After: map[string]any{"assets_n": okN, "listings_n": listingsN}}); err != nil {
					return err
				}
			}
			fresh, err := getPlatform(ctx, tx, p.ID, uid, false)
			if err != nil {
				return err
			}
			dto, err = buildPlatformDTO(ctx, d, tx, fresh)
			return err
		})
		if err != nil {
			return err
		}
		httpx.OK(w, map[string]any{"platform": dto, "groups": results})
		return nil
	})
}
