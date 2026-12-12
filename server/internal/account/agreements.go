package account

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/file"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/platform/signing"
)

// 协议版本（agreements）与用户侧签署（用户服务协议、隐私政策）。卖家协议的签署在 kyc 模块。

// Agreement 是一个协议版本。
type Agreement struct {
	ID            int64
	Kind          int16
	Version       string
	ContentKey    string
	EffectiveFrom time.Time
	CreatedAt     time.Time
	ContentSHA256 *string
}

type agreementDTO struct {
	ID            string             `json:"id"`
	Kind          enum.AgreementKind `json:"kind"`
	Version       string             `json:"version"`
	EffectiveFrom time.Time          `json:"effective_from"`
	ContentURL    string             `json:"content_url"`
	ContentSHA256 *string            `json:"content_sha256"` // 正文文件的 SHA-256（开发环境占位正文为空）
	Signed        *bool              `json:"signed"`         // 已登录时：当前用户是否签过这一版；未登录为 null
}

func contentURL(id int64) string {
	return "/api/agreements/" + ids.Format(ids.Agreement, id) + "/content"
}

// CurrentAgreements 返回每类协议当前生效的版本（effective_from ≤ now 中最新的一版）。
func CurrentAgreements(ctx context.Context, q db.Querier, now time.Time) (map[int16]Agreement, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT ON (kind) id, kind, version, content_key, effective_from, created_at, content_sha256
		FROM agreements WHERE effective_from <= $1 ORDER BY kind, effective_from DESC, id DESC`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int16]Agreement{}
	for rows.Next() {
		var a Agreement
		if err := rows.Scan(&a.ID, &a.Kind, &a.Version, &a.ContentKey, &a.EffectiveFrom, &a.CreatedAt, &a.ContentSHA256); err != nil {
			return nil, err
		}
		out[a.Kind] = a
	}
	return out, rows.Err()
}

// Sign 在调用方事务里写一条签署记录（签署人、时间、IP、UA 取自请求上下文）；已签过同一版本时不重复写。
// 另存页面展示的协议摘要版本 summary（可为空）；正文模板哈希 content_sha256 与渲染参数快照 render_params_sha256 由触发器带上。
// 首次创建 Key 的隐私披露确认若登记为协议版本，apikey 可复用它（README 未决问题）。
func Sign(ctx context.Context, q db.Querier, agreementID, userID int64, summary *string, now time.Time) error {
	ip, ua := RequestIPUA(ctx)
	_, err := q.Exec(ctx, `INSERT INTO agreement_signatures (id, agreement_id, user_id, signed_at, ip, user_agent, summary_version)
		VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (agreement_id, user_id) DO NOTHING`, ids.New(), agreementID, userID, now, ip, ua, summary)
	return err
}

// RequestIPUA 见 signing.IPUA。
func RequestIPUA(ctx context.Context) (ip, ua any) { return signing.IPUA(ctx) }

// ParseSummaryVersion 见 signing.SummaryVersion。
func ParseSummaryVersion(s string) (*string, error) { return signing.SummaryVersion(s) }

// GET /api/agreements/current：当前生效的各类协议版本（数组，按 kind 升序）。
func (h *handlers) currentAgreements(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	cur, err := CurrentAgreements(ctx, h.d.DB, h.now())
	if err != nil {
		return err
	}
	uid, logged := auth.UserID(ctx)
	out := []agreementDTO{}
	for _, k := range []int16{enum.AgreementUserService, enum.AgreementSeller, enum.AgreementPrivacy} {
		a, ok := cur[k]
		if !ok {
			continue
		}
		d := agreementDTO{ID: ids.Format(ids.Agreement, a.ID), Kind: enum.AgreementKind(a.Kind), Version: a.Version,
			EffectiveFrom: a.EffectiveFrom, ContentURL: contentURL(a.ID), ContentSHA256: a.ContentSHA256}
		if logged {
			var signed bool
			if err := h.d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agreement_signatures WHERE agreement_id = $1 AND user_id = $2)`,
				a.ID, uid).Scan(&signed); err != nil {
				return err
			}
			d.Signed = &signed
		}
		out = append(out, d)
	}
	httpx.OK(w, out)
	return nil
}

// GET /api/agreements/{id}/content：协议正文（底座未登记；正文存对象存储，content_key 指向它）。任何版本都可以看。
func (h *handlers) agreementContent(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.Agreement)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var key string
	var params []byte
	if err := h.d.DB.QueryRow(ctx, `SELECT a.content_key, p.params FROM agreements a
		LEFT JOIN agreement_render_params p ON p.sha256 = a.render_params_sha256 WHERE a.id = $1`, id).Scan(&key, &params); db.IsNoRows(err) {
		return httpx.NotFound("协议不存在")
	} else if err != nil {
		return err
	}
	mime := "text/markdown; charset=utf-8"
	if f, err := file.ByKey(ctx, h.d.DB, key); err == nil {
		mime = f.Mime
	}
	if h.d.Storage == nil {
		return httpx.E(httpx.CodeUnavailable, "文件存储未配置")
	}
	rc, err := h.d.Storage.Open(ctx, key)
	if err != nil {
		return httpx.Wrap(httpx.CodeNotFound, "协议正文尚未上传", err)
	}
	defer rc.Close()
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	if !strings.HasPrefix(mime, "text/") {
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, rc)
		return nil
	}
	// 文本正文里的 {{operator.*}}、{{clause.*}} 占位换成运营主体与补充条款。取值是这个版本登记时的快照
	// （agreements.render_params_sha256，迁移 20261126000103），不是当前系统设置：改补充条款不会改变已登记版本的文字，
	// 要生效须登记新版本并公示。例外：运营主体在快照里为空的项取当前设置（公示信息，不是条款）。content_sha256 是模板的哈希；模板 + 快照 = 签署人看到的正文。
	body, err := io.ReadAll(io.LimitReader(rc, 4<<20))
	if err != nil {
		return err
	}
	// 快照里为空的运营主体项（登记时还没填）取当前设置；快照里有值的照旧冻结；补充条款只按快照
	op, clauses := h.d.Settings.Operator(ctx), h.d.Settings.AgreementClauses(ctx)
	if len(params) > 0 {
		var snap settings.OperatorEntity
		snap, clauses = renderParams(params)
		op = withCurrentOperator(snap, op)
	}
	if op.Name == "" {
		op.Name = settings.DefaultOperatorName
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, RenderAgreement(string(body), op, clauses))
	return nil
}

type adminAgreementDTO struct {
	ID            string             `json:"id"`
	Kind          enum.AgreementKind `json:"kind"`
	Version       string             `json:"version"`
	ContentKey    string             `json:"content_key"`
	ContentURL    string             `json:"content_url"`
	EffectiveFrom time.Time          `json:"effective_from"`
	CreatedAt     time.Time          `json:"created_at"`
	IsCurrent     bool               `json:"is_current"`
	SignedCount   int64              `json:"signed_count"`
}

// GET /api/admin/agreements?kind=&page=
func (h *handlers) adminListAgreements(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	var kind *int16
	if s := r.URL.Query().Get("kind"); s != "" {
		k, err := enum.ParseAgreementKind(s)
		if err != nil {
			return httpx.BadRequest("kind 取 user_service、seller、privacy、platform_procurement")
		}
		kind = &k
	}
	ctx := r.Context()
	cur, err := CurrentAgreements(ctx, h.d.DB, h.now())
	if err != nil {
		return err
	}
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM agreements WHERE $1::smallint IS NULL OR kind = $1`, kind).Scan(&total); err != nil {
		return err
	}
	rows, err := h.d.DB.Query(ctx, `SELECT a.id, a.kind, a.version, a.content_key, a.effective_from, a.created_at,
		(SELECT count(*) FROM agreement_signatures s WHERE s.agreement_id = a.id)
		FROM agreements a WHERE $1::smallint IS NULL OR a.kind = $1 ORDER BY a.effective_from DESC, a.id DESC LIMIT $2 OFFSET $3`,
		kind, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []adminAgreementDTO
	for rows.Next() {
		var a Agreement
		var n int64
		if err := rows.Scan(&a.ID, &a.Kind, &a.Version, &a.ContentKey, &a.EffectiveFrom, &a.CreatedAt, &n); err != nil {
			return err
		}
		items = append(items, toAdminAgreement(a, cur[a.Kind].ID == a.ID, n))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, pg))
	return nil
}

func toAdminAgreement(a Agreement, current bool, signed int64) adminAgreementDTO {
	return adminAgreementDTO{ID: ids.Format(ids.Agreement, a.ID), Kind: enum.AgreementKind(a.Kind), Version: a.Version,
		ContentKey: a.ContentKey, ContentURL: contentURL(a.ID), EffectiveFrom: a.EffectiveFrom, CreatedAt: a.CreatedAt,
		IsCurrent: current, SignedCount: signed}
}

type createAgreementReq struct {
	Kind          enum.AgreementKind `json:"kind"`
	Version       string             `json:"version"`
	ContentKey    string             `json:"content_key"` // 已上传的协议正文（files.purpose = agreement）
	Content       string             `json:"content"`     // 或直接给正文（Markdown），服务端存对象存储
	EffectiveFrom *time.Time         `json:"effective_from"`
}

var versionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)

// POST /api/admin/agreements：登记新版本（运营、超管）。生效时间不早于当前（缺省立即生效）；正文二选一。
func (h *handlers) adminCreateAgreement(w http.ResponseWriter, r *http.Request) error {
	staff := auth.StaffSession(r.Context())
	if staff == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	var req createAgreementReq
	if err := httpx.ReadJSON(w, r, &req, 2<<20); err != nil {
		return err
	}
	if !req.Kind.Valid() {
		return httpx.BadRequest("kind 取 user_service、seller、privacy、platform_procurement")
	}
	req.Version = strings.TrimSpace(req.Version)
	if !versionRe.MatchString(req.Version) {
		return httpx.BadRequest("版本号 1–32 位，只含字母、数字、点、下划线、横线")
	}
	now := h.now()
	eff := now
	if req.EffectiveFrom != nil {
		if req.EffectiveFrom.Before(now.Add(-5 * time.Minute)) {
			return httpx.BadRequest("生效时间不能早于当前时间")
		}
		eff = req.EffectiveFrom.UTC()
	}
	req.ContentKey, req.Content = strings.TrimSpace(req.ContentKey), strings.TrimSpace(req.Content)
	if (req.ContentKey == "") == (req.Content == "") {
		return httpx.BadRequest("content_key 与 content 二选一")
	}
	ctx := r.Context()
	key := req.ContentKey
	var sha *string
	if key != "" {
		f, err := file.ByKey(ctx, h.d.DB, key)
		if err != nil || f.Purpose != enum.FileAgreement {
			return httpx.BadRequest("content_key 不是已上传的协议正文")
		}
		sha = &f.SHA256
		if h.d.Storage != nil && strings.HasPrefix(f.Mime, "text/") {
			rc, err := h.d.Storage.Open(ctx, key)
			if err != nil {
				return httpx.Wrap(httpx.CodeNotFound, "协议正文尚未上传", err)
			}
			b, err := io.ReadAll(io.LimitReader(rc, 4<<20))
			rc.Close()
			if err != nil {
				return err
			}
			if err := missingClausesErr(req.Kind, string(b)); err != nil {
				return err
			}
		}
	} else {
		if len(req.Content) > 1<<20 {
			return httpx.E(httpx.CodeRequestTooLarge, "协议正文过长")
		}
		if err := missingClausesErr(req.Kind, req.Content); err != nil {
			return err
		}
		f, err := file.Save(ctx, h.d.Storage, h.d.DB, file.Upload{OwnerType: enum.FileOwnerStaff, OwnerID: staff.SubjectID,
			Purpose: enum.FileAgreement, Name: req.Kind.Code() + "-" + req.Version + ".md", Body: strings.NewReader(req.Content), Now: now})
		if err != nil {
			return err
		}
		key, sha = f.Key, &f.SHA256
	}
	a := Agreement{ID: ids.New(), Kind: int16(req.Kind), Version: req.Version, ContentKey: key, EffectiveFrom: eff, CreatedAt: now, ContentSHA256: sha}
	err := db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO agreements (id, kind, version, content_key, effective_from, created_at, content_sha256)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, a.ID, a.Kind, a.Version, a.ContentKey, a.EffectiveFrom, a.CreatedAt, a.ContentSHA256); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "agreement.create", ObjectType: "agreement", ObjectID: ids.Format(ids.Agreement, a.ID),
			After: map[string]any{"kind": req.Kind.Code(), "version": a.Version, "content_key": key, "content_sha256": sha, "effective_from": eff}})
	})
	if db.IsUniqueViolation(err, "") {
		return httpx.Conflict("该协议已有同名版本")
	}
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, toAdminAgreement(a, !eff.After(now), 0))
	return nil
}
