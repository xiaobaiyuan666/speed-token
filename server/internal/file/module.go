// Package file 是文件上传到对象存储：实名材料、发票、转账凭证、打款凭证、争议证据。
//
// 本包负责：
//
//	接口：
//	  POST /api/console/files（multipart：file + purpose；按用途限类型和大小；返回对象存储键）
//	  GET  /api/console/files/{id}  （底座未登记：本人预览 / 下载自己上传的文件）
//	  GET  /api/admin/files/{id}    （底座未登记：后台预览；实名材料只有运营、超管能看，查看写审计 file.view）
//	  POST /api/admin/files         （财务、超管上传银行回单：purpose = transfer_voucher（对公到账回单）/ payout_voucher（打款回单），owner_type = 后台账号）
//	表：files
//	任务：无
//
// 对象存储用 d.Storage（开发替身 storage.LocalDir，server/var/files）。对象键 <用途>/<yyyy>/<mm>/fil_xxx.<ext>，
// 不暴露直链，下载一律经本包鉴权后由服务端读出。管理端上传（打款凭证、协议正文）由对应模块调用 Save（owner_type = 后台账号）。
// 引用材料的表单（实名、凭证、争议）用 RequireOwned 校验文件归属与用途。
package file

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/platform/redisx"
	"speedtoken/server/internal/platform/storage"
)

// UploadsPerHour 是每个用户每小时的上传次数上限（防刷存储）。
const UploadsPerHour = 60

// Register 注册本模块的全部接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	h := &handlers{d: d}
	r.Console("POST /api/console/files", httpx.Handle(h.upload))
	r.Console("GET /api/console/files/{id}", httpx.Handle(h.consoleDownload))
	r.Admin("GET /api/admin/files/{id}", app.AnyStaff, httpx.Handle(h.adminDownload))
	r.Admin("POST /api/admin/files", app.OperatorFinance, httpx.Handle(h.adminUpload)) // 按用途再分角色，见 StaffPurposes
}

// StaffPurposes 是管理端可以上传的用途（对公入账回单、打款回单、买家开票的电子发票：财务；
// 认定程序证据与复测附件 case_evidence：运营）及能上传的角色。超管都可以。
var StaffPurposes = map[int16]int16{enum.FileTransferVchr: enum.RoleFinance, enum.FilePayoutVchr: enum.RoleFinance, enum.FileInvoice: enum.RoleFinance,
	enum.FileCaseEvidence: enum.RoleOperator}

// Jobs 返回本模块的定时任务。
func Jobs(d *app.Deps) []app.Job { return nil }

// SyncHandlers 返回本模块负责的引擎同步任务处理函数。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler { return nil }

type handlers struct{ d *app.Deps }

func (h *handlers) now() time.Time {
	if h.d.Clock != nil {
		return h.d.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

// DTO 是上传结果与文件信息的对外形式。
type DTO struct {
	ID          string    `json:"id"`
	Key         string    `json:"key"`
	Name        string    `json:"name"`
	Purpose     string    `json:"purpose"`
	Size        int64     `json:"size"`
	ContentType string    `json:"content_type"`
	SHA256      string    `json:"sha256"`
	PreviewURL  string    `json:"preview_url"`
	CreatedAt   time.Time `json:"created_at"`
}

// ToDTO 转成对外形式；admin 为真时给管理端预览地址。
func ToDTO(f File, admin bool) DTO {
	u := ConsoleURL(f.ID)
	if admin {
		u = AdminURL(f.ID)
	}
	return DTO{ID: f.ExternalID(), Key: f.Key, Name: f.Name, Purpose: enum.FilePurpose(f.Purpose).Code(), Size: f.Size,
		ContentType: f.Mime, SHA256: f.SHA256, PreviewURL: u, CreatedAt: f.CreatedAt}
}

// POST /api/console/files：multipart/form-data，字段 file（必填）、purpose（kyc / invoice / transfer_voucher / evidence / supplier_qual）。
func (h *handlers) upload(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return h.receive(w, r, enum.FileOwnerUser, uid, UserPurposes, "purpose 取 kyc、invoice、transfer_voucher、evidence、supplier_qual", nil)
}

// POST /api/admin/files：multipart/form-data，字段 file、purpose（transfer_voucher / payout_voucher / invoice：财务；case_evidence：运营）。
// 返回的 key 填进对公确认入账的 receipt_file_id（用 id）、登记打款的 voucher_key（用 key）或认定程序证据包的 file_keys。
func (h *handlers) adminUpload(w http.ResponseWriter, r *http.Request) error {
	s := auth.StaffSession(r.Context())
	if s == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	allowed := map[int16]bool{}
	for p := range StaffPurposes {
		allowed[p] = true
	}
	roleOK := func(p int16) bool { return s.Role == enum.RoleSuper || StaffPurposes[p] == s.Role }
	return h.receive(w, r, enum.FileOwnerStaff, s.SubjectID, allowed, "purpose 取 transfer_voucher、payout_voucher、invoice（财务）或 case_evidence（运营）", roleOK)
}

// roleOK 非空时（管理端）再按角色核对用途：用途合法但当前角色不能传的返回 403。
func (h *handlers) receive(w http.ResponseWriter, r *http.Request, ownerType int16, ownerID int64, allowed map[int16]bool, purposeHint string,
	roleOK func(int16) bool) error {
	ctx := r.Context()
	admin := ownerType == enum.FileOwnerStaff
	if h.d.Redis != nil {
		hour := h.now().Format("2006010215")
		who := ids.Encode(ownerID)
		if admin {
			who = "staff-" + who
		}
		n, err := redisx.CountWindow(ctx, h.d.Redis, redisx.Key("file", "upload", who, hour), time.Hour)
		if err == nil && n > UploadsPerHour {
			return httpx.E(httpx.CodeTooManyRequests, "上传太频繁，请稍后再试")
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxUploadBytes+256<<10)
	if err := r.ParseMultipartForm(2 << 20); err != nil {
		var mbe *http.MaxBytesError
		if asMaxBytes(err, &mbe) {
			return httpx.E(httpx.CodeRequestTooLarge, fmt.Sprintf("单个文件不能超过 %d MB", MaxUploadBytes>>20))
		}
		return httpx.BadRequest("请求必须是 multipart/form-data，字段 file、purpose")
	}
	defer func() { _ = r.MultipartForm.RemoveAll() }()
	purpose, err := ParsePurpose(r.FormValue("purpose"))
	if err != nil || !allowed[purpose] {
		return httpx.BadRequest(purposeHint)
	}
	if roleOK != nil && !roleOK(purpose) {
		return httpx.E(httpx.CodeForbidden, "当前角色不能上传这类文件")
	}
	fh := r.MultipartForm.File["file"]
	if len(fh) != 1 {
		return httpx.BadRequest("一次上传一个文件（字段 file）")
	}
	if fh[0].Size > MaxUploadBytes {
		return httpx.E(httpx.CodeRequestTooLarge, fmt.Sprintf("单个文件不能超过 %d MB", MaxUploadBytes>>20))
	}
	src, err := fh[0].Open()
	if err != nil {
		return err
	}
	defer src.Close()
	f, err := Save(ctx, h.d.Storage, h.d.DB, Upload{OwnerType: ownerType, OwnerID: ownerID, Purpose: purpose,
		Name: fh[0].Filename, Body: src, Now: h.now()})
	if err != nil {
		return err
	}
	if admin {
		if err := audit.Write(ctx, h.d.DB, audit.Entry{Action: "file.upload", ObjectType: "file", ObjectID: f.ExternalID(),
			After: map[string]any{"purpose": enum.FilePurpose(f.Purpose).Code(), "name": f.Name, "size": f.Size, "sha256": f.SHA256}}); err != nil {
			return err
		}
	}
	httpx.WriteJSON(w, http.StatusCreated, ToDTO(f, admin))
	return nil
}

// GET /api/console/files/{id}：只能读自己上传的文件。
func (h *handlers) consoleDownload(w http.ResponseWriter, r *http.Request) error {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	id, err := httpx.PathID(r, "id", ids.File)
	if err != nil {
		return err
	}
	f, err := Get(r.Context(), h.d.DB, id)
	if err != nil {
		return err
	}
	if f.OwnerType != enum.FileOwnerUser || f.OwnerID != uid {
		return httpx.NotFound("文件不存在")
	}
	return h.serve(w, r, f)
}

// GET /api/admin/files/{id}：实名材料只有运营、超管能看，查看写审计；其他用途任意后台角色可看。
func (h *handlers) adminDownload(w http.ResponseWriter, r *http.Request) error {
	s := auth.StaffSession(r.Context())
	if s == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	id, err := httpx.PathID(r, "id", ids.File)
	if err != nil {
		return err
	}
	f, err := Get(r.Context(), h.d.DB, id)
	if err != nil {
		return err
	}
	if f.Purpose == enum.FileKYC || f.Purpose == enum.FileSupplierQual {
		// 供应商资质：初审是运营、复核是财务，三种角色都能看，查看同样写审计
		if f.Purpose == enum.FileKYC && s.Role != enum.RoleOperator && s.Role != enum.RoleSuper {
			return httpx.E(httpx.CodeForbidden, "实名材料只有运营和超管可以查看")
		}
		// 法人证件与实名材料里的证件同属个人敏感信息（审查修正）：财务只能看营业执照等其他资质，
		// 没挂在任何申请 / 档案上的资质文件也不给财务看（无法判断类别，按证件对待）。
		if f.Purpose == enum.FileSupplierQual && s.Role == enum.RoleFinance {
			ok, err := qualViewableByFinance(r.Context(), h.d.DB, f)
			if err != nil {
				return err
			}
			if !ok {
				return httpx.E(httpx.CodeForbidden, "法人证件只有运营和超管可以查看")
			}
		}
		if err := audit.Write(r.Context(), h.d.DB, audit.Entry{Action: "file.view", ObjectType: "file", ObjectID: f.ExternalID(),
			After: map[string]any{"purpose": enum.FilePurpose(f.Purpose).Code(), "owner_id": ids.Format(ids.User, f.OwnerID)}}); err != nil {
			return err
		}
	}
	return h.serve(w, r, f)
}

// qualViewableByFinance：文件挂在该用户的供应商申请或档案上、且没有一处把它当作法人证件（legal_id）。
func qualViewableByFinance(ctx context.Context, q db.Querier, f File) (bool, error) {
	legal, _ := json.Marshal([]map[string]string{{"key": f.Key, "kind": "legal_id"}})
	anyKind, _ := json.Marshal([]map[string]string{{"key": f.Key}})
	var used, isLegal bool
	err := q.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM supplier_applications WHERE user_id = $1 AND qual_files @> $2::jsonb)
		  OR EXISTS (SELECT 1 FROM supplier_profiles WHERE user_id = $1 AND qual_files @> $2::jsonb),
		EXISTS (SELECT 1 FROM supplier_applications WHERE user_id = $1 AND qual_files @> $3::jsonb)
		  OR EXISTS (SELECT 1 FROM supplier_profiles WHERE user_id = $1 AND qual_files @> $3::jsonb)`,
		f.OwnerID, string(anyKind), string(legal)).Scan(&used, &isLegal)
	return used && !isLegal, err
}

func (h *handlers) serve(w http.ResponseWriter, r *http.Request, f File) error {
	return Serve(w, r, h.d.Storage, f)
}

// Serve 把文件写进响应（inline，?download=1 为附件）；别的模块做完自己的鉴权后可直接调用（如卖家读打款回单）。
func Serve(w http.ResponseWriter, r *http.Request, st storage.Store, f File) error {
	rc, err := Open(r.Context(), st, f)
	if err != nil {
		return err
	}
	defer rc.Close()
	disp := "inline"
	if r.URL.Query().Get("download") == "1" {
		disp = "attachment"
	}
	w.Header().Set("Content-Type", f.Mime)
	w.Header().Set("Content-Length", fmt.Sprint(f.Size))
	w.Header().Set("Content-Disposition", disp+"; filename*=UTF-8''"+url.PathEscape(f.Name))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; sandbox")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
	return nil
}
