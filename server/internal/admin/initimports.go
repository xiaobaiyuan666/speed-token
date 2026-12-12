package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"speedtoken/server/internal/admin/initimport"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/formal"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 数据导入（界面名称）：发起只能在服务器上执行 `speedtoken import-init`（不开 HTTP 发起接口，服务器上也可
// `--approve` 直接复核）；这里是查看与超管复核。备注与费率说明展示前经 formal.Clean 去掉内部编号（原文照存）。
//
//	GET  /api/admin/init-imports?status=&page=&page_size=        运营、超管
//	GET  /api/admin/init-imports/{id}                             运营、超管（含完整导入内容，复核前逐项核对）
//	POST /api/admin/init-imports/{id}/review {approve, opinion}   仅超管；复核人不能是发起人

type initImportDTO struct {
	ID              string              `json:"id"`
	SourceName      string              `json:"source_name"`
	Digest          string              `json:"digest"`
	Summary         initimport.Summary  `json:"summary"`
	Note            *string             `json:"note"`
	Status          enum.ApprovalStatus `json:"status"`
	RequestedBy     string              `json:"requested_by"`
	RequestedByName *string             `json:"requested_by_name"`
	RequestedAt     time.Time           `json:"requested_at"`
	ReviewedBy      *string             `json:"reviewed_by"`
	ReviewedByName  *string             `json:"reviewed_by_name"`
	ReviewedAt      *time.Time          `json:"reviewed_at"`
	ReviewOpinion   *string             `json:"review_opinion"`
	Result          json.RawMessage     `json:"result"`
	Payload         json.RawMessage     `json:"payload,omitempty"`
}

func toInitImportDTO(ctx context.Context, q db.Querier, x *initimport.Request, withPayload bool) (initImportDTO, error) {
	d := initImportDTO{ID: ids.Format(ids.InitImport, x.ID), SourceName: x.SourceName, Digest: x.Digest, Summary: x.Summary,
		Note: formalNote(x.Note), Status: enum.ApprovalStatus(x.Status), RequestedBy: ids.Format(ids.Staff, x.RequestedBy), RequestedAt: x.RequestedAt,
		ReviewedAt: x.ReviewedAt, ReviewOpinion: x.ReviewOpinion, Result: x.Result}
	if withPayload {
		d.Payload = formalPayload(x.Payload)
	}
	var err error
	if d.RequestedByName, err = staffDisplayName(ctx, q, x.RequestedBy); err != nil {
		return d, err
	}
	if x.ReviewedBy != nil {
		d.ReviewedBy = staffRef(*x.ReviewedBy)
		if d.ReviewedByName, err = staffDisplayName(ctx, q, *x.ReviewedBy); err != nil {
			return d, err
		}
	}
	return d, nil
}

func formalNote(s *string) *string {
	if s == nil {
		return nil
	}
	v := formal.Clean(*s)
	if v == "" {
		return nil
	}
	return &v
}

// formalPayload 把导入内容里给人看的备注（note、platform_fee.note）换成正式说明；其余字段原样（解析失败时原样返回）。
func formalPayload(raw json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil {
		return raw
	}
	clean := func(obj map[string]json.RawMessage) {
		var n string
		if v, ok := obj["note"]; ok && json.Unmarshal(v, &n) == nil {
			obj["note"], _ = json.Marshal(formal.Clean(n))
		}
	}
	clean(m)
	if v, ok := m["platform_fee"]; ok {
		var fee map[string]json.RawMessage
		if json.Unmarshal(v, &fee) == nil && fee != nil {
			clean(fee)
			m["platform_fee"], _ = json.Marshal(fee)
		}
	}
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

func staffDisplayName(ctx context.Context, q db.Querier, id int64) (*string, error) {
	var s string
	err := q.QueryRow(ctx, `SELECT COALESCE(NULLIF(display_name, ''), username) FROM staff WHERE id = $1`, id).Scan(&s)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// GET /api/admin/init-imports?status=pending|approved|rejected
func (h *handler) listInitImports(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	var a sqlArgs
	if v, ok, err := parseEnumQuery(r, "status", enum.ParseApprovalStatus); err != nil {
		return err
	} else if ok {
		a.add(`status = ?`, v)
	}
	ctx := r.Context()
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM init_import_requests`+a.where(), a.args...).Scan(&total); err != nil {
		return err
	}
	lim, off := a.next(p.PageSize), a.next(p.Offset())
	rows, err := h.d.DB.Query(ctx, `SELECT `+initimport.Cols+` FROM init_import_requests`+a.where()+
		` ORDER BY (status = 1) DESC, requested_at DESC LIMIT `+lim+` OFFSET `+off, a.args...)
	if err != nil {
		return err
	}
	var reqs []*initimport.Request
	for rows.Next() {
		x, err := initimport.Scan(rows)
		if err != nil {
			rows.Close()
			return err
		}
		reqs = append(reqs, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	list := []initImportDTO{}
	for _, x := range reqs {
		d, err := toInitImportDTO(ctx, h.d.DB, x, false)
		if err != nil {
			return err
		}
		list = append(list, d)
	}
	httpx.OK(w, httpx.NewList(list, total, p))
	return nil
}

// GET /api/admin/init-imports/{id}
func (h *handler) getInitImport(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.InitImport)
	if err != nil {
		return err
	}
	ctx := r.Context()
	x, err := initimport.Scan(h.d.DB.QueryRow(ctx, `SELECT `+initimport.Cols+` FROM init_import_requests WHERE id = $1`, id))
	if db.IsNoRows(err) {
		return httpx.NotFound("导入单不存在")
	}
	if err != nil {
		return err
	}
	d, err := toInitImportDTO(ctx, h.d.DB, x, true)
	if err != nil {
		return err
	}
	httpx.OK(w, d)
	return nil
}

// POST /api/admin/init-imports/{id}/review {approve, opinion}：通过时整批写入（一个事务），有冲突整批不写、单子保持待复核。
func (h *handler) reviewInitImport(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.InitImport)
	if err != nil {
		return err
	}
	var req reviewReq
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	approve, opinion, err := req.validate()
	if err != nil {
		return err
	}
	ctx := r.Context()
	x, err := initimport.Review(ctx, h.d.DB, initimport.ReviewInput{ID: id, ReviewerID: staffOf(r).SubjectID, Approve: approve, Opinion: opinion,
		Storage: h.d.Storage, AllowExample: h.d.Config != nil && h.d.Config.IsDev(), Now: h.now().UTC()})
	if err != nil {
		return err
	}
	d, err := toInitImportDTO(ctx, h.d.DB, x, false)
	if err != nil {
		return err
	}
	httpx.OK(w, d)
	return nil
}
