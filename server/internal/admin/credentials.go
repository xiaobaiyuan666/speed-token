package admin

import (
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/chancfg"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/httpx"
)

// 访问凭证库（chancfg/cred.go）：管理端「系统设置 › 渠道 › 访问凭证」，仅超管。
//
//	GET    /api/admin/credentials              列表（AccessKey ID 明文、Secret 只给「已设置」、被哪些渠道选用）
//	POST   /api/admin/credentials              新建 {provider, name, access_key_id, access_key_secret}
//	PUT    /api/admin/credentials/{id}         修改 {name, access_key_id, access_key_secret（空 = 不改）}
//	DELETE /api/admin/credentials/{id}         删除（有渠道选用时拒绝）
//	POST   /api/admin/credentials/{id}/reveal  查看 Secret {otp}：当场两步验证，规则同渠道密钥查看
//
// 审计只记凭证 ID、备注、AccessKey ID 与「是否替换了 Secret」，不记 Secret。

type credentialDTO struct {
	chancfg.CredentialInfo
	UpdatedByRef *string `json:"updated_by"`
}

type credentialReq struct {
	Provider        string `json:"provider"`
	Name            string `json:"name"`
	AccessKeyID     string `json:"access_key_id"`
	AccessKeySecret string `json:"access_key_secret"`
}

func (h *handler) credentialList(r *http.Request) ([]credentialDTO, error) {
	list, err := h.d.Channels.ListCredentials(r.Context(), h.d.DB)
	if err != nil {
		return nil, err
	}
	out := make([]credentialDTO, 0, len(list))
	for _, c := range list {
		d := credentialDTO{CredentialInfo: c}
		if c.UpdatedBy != nil {
			d.UpdatedByRef = staffRef(*c.UpdatedBy)
		}
		out = append(out, d)
	}
	return out, nil
}

func (h *handler) getCredentials(w http.ResponseWriter, r *http.Request) error {
	if h.d.Channels == nil {
		return httpx.E(httpx.CodeUnavailable, "本进程没有接后台渠道配置")
	}
	items, err := h.credentialList(r)
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": items})
	return nil
}

func (h *handler) createCredential(w http.ResponseWriter, r *http.Request) error {
	if h.d.Channels == nil {
		return httpx.E(httpx.CodeUnavailable, "本进程没有接后台渠道配置")
	}
	var req credentialReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	ctx := r.Context()
	me := staffOf(r)
	in := chancfg.CredentialInput{Provider: req.Provider, Name: req.Name, AccessKeyID: req.AccessKeyID, Secret: req.AccessKeySecret}
	var ref string
	err := db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var err error
		if ref, err = h.d.Channels.CreateCredential(ctx, tx, in, me.SubjectID); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "settings.credential_create", ObjectType: "cloud_credential", ObjectID: ref,
			After: map[string]any{"name": req.Name, "access_key_id": req.AccessKeyID}})
	})
	if err != nil {
		return validationErr(err)
	}
	h.d.Channels.Invalidate()
	return h.getCredentials(w, r)
}

func (h *handler) updateCredential(w http.ResponseWriter, r *http.Request) error {
	if h.d.Channels == nil {
		return httpx.E(httpx.CodeUnavailable, "本进程没有接后台渠道配置")
	}
	var req credentialReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	ctx := r.Context()
	me := staffOf(r)
	ref := r.PathValue("id")
	in := chancfg.CredentialInput{Provider: chancfg.ProviderAliyun, Name: req.Name, AccessKeyID: req.AccessKeyID, Secret: req.AccessKeySecret}
	found := false
	err := db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var err error
		if found, err = h.d.Channels.UpdateCredential(ctx, tx, ref, in, me.SubjectID); err != nil || !found {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "settings.credential_update", ObjectType: "cloud_credential", ObjectID: ref,
			After: map[string]any{"name": req.Name, "access_key_id": req.AccessKeyID, "secret_replaced": req.AccessKeySecret != ""}})
	})
	if err != nil {
		return validationErr(err)
	}
	if !found {
		return httpx.NotFound("没有这组访问凭证")
	}
	h.d.Channels.Invalidate()
	return h.getCredentials(w, r)
}

func (h *handler) deleteCredential(w http.ResponseWriter, r *http.Request) error {
	if h.d.Channels == nil {
		return httpx.E(httpx.CodeUnavailable, "本进程没有接后台渠道配置")
	}
	ctx := r.Context()
	me := staffOf(r)
	ref := r.PathValue("id")
	found := false
	err := db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var err error
		if found, err = h.d.Channels.DeleteCredential(ctx, tx, ref, me.SubjectID); err != nil || !found {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "settings.credential_delete", ObjectType: "cloud_credential", ObjectID: ref})
	})
	if err != nil {
		return validationErr(err)
	}
	if !found {
		return httpx.NotFound("没有这组访问凭证")
	}
	h.d.Channels.Invalidate()
	return h.getCredentials(w, r)
}

func (h *handler) revealCredential(w http.ResponseWriter, r *http.Request) error {
	if h.d.Channels == nil {
		return httpx.E(httpx.CodeUnavailable, "本进程没有接后台渠道配置")
	}
	var req struct {
		OTP string `json:"otp"`
	}
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	ctx := r.Context()
	ref := r.PathValue("id")
	c, ok, err := h.d.Channels.RevealCredential(ctx, ref)
	if !ok && err == nil {
		return httpx.NotFound("没有这组访问凭证")
	}
	if err != nil {
		return httpx.BadRequest(err.Error())
	}
	if err := h.stepUp(r, req.OTP, ref, "access_key_secret"); err != nil {
		return err
	}
	if err := audit.Write(ctx, h.d.DB, audit.Entry{Action: "settings.credential_reveal", ObjectType: "cloud_credential", ObjectID: ref,
		After: map[string]any{"name": c.Name}}); err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.OK(w, map[string]any{"id": ref, "access_key_id": c.AccessKeyID, "access_key_secret": c.Secret, "revealed_at": time.Now().UTC()})
	return nil
}
