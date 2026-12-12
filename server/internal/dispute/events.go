package dispute

import (
	"context"
	"net/http"
	"path"
	"slices"
	"time"

	"speedtoken/server/internal/file"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 争议材料与时间线。
//
//   - 材料：buyer_materials / seller_materials 给出文件名、大小、类型和预览地址。双方都能看对方的材料（争议公平性），
//     下载经本包按争议当事人鉴权（GET /api/console/buy|sell/disputes/{id}/files/{file_id}，文件必须是这笔争议引用的）；
//     管理端走 /api/admin/files/{id}（证据材料任意后台角色可看）。只返回文件本身的信息，不带上传者身份（卖家看不到买家是谁）。
//   - 时间线：dispute_events 每个动作在同一事务里写一条，详情按时间先后返回；admin_only 的（系统初筛转人工的原因、加跑抽检、超期升级）只给管理端。

// 事件类型（dispute_events.kind，见迁移 20261120000501_dispute_events.sql）。
const (
	EvCreated         = "created"
	EvTriageManual    = "triage_manual"
	EvForwarded       = "forwarded"
	EvAutoRefund      = "auto_refund"
	EvAutoReject      = "auto_reject"
	EvRetestStarted   = "retest_started"
	EvBuyerSupplement = "buyer_supplement"
	EvSellerReplied   = "seller_replied"
	EvSellerAgreed    = "seller_agreed"
	EvOfferAccepted   = "offer_accepted"
	EvOfferContested  = "offer_contested"
	EvOfferDeemed     = "offer_deemed"
	EvReplyTimeout    = "reply_timeout"
	EvDecided         = "decided"
	EvWithdrawn       = "withdrawn"
	EvAppealRequested = "appeal_requested"
	EvAppealDecided   = "appeal_decided"
	EvEscalated       = "escalated"
	EvToArbitrate     = "to_arbitrate"    // 自营卖家：初筛后直接进待裁决
	EvNoReplyRefund   = "no_reply_refund" // 卖家未回应、调用记录已证明：按证明金额退款
)

// 事件的动作方。
const (
	ActorBuyer  = "buyer"
	ActorSeller = "seller"
	ActorStaff  = "staff"
	ActorSystem = "system"
)

// Event 是时间线上的一条事件（对外形式）。
type Event struct {
	Kind       string              `json:"kind"`
	Actor      string              `json:"actor"`                // buyer / seller / staff / system
	ActorID    *string             `json:"actor_id,omitempty"`   // 只给管理端：处理的后台账号（stf_…）
	ActorName  *string             `json:"actor_name,omitempty"` // 只给管理端：处理人的后台用户名（时间线显示名字而不是 stf_ 编号；账号已删时不给）
	Status     *enum.DisputeStatus `json:"status"`               // 这一步之后的状态；回填时推不准的为 null
	Note       *string             `json:"note"`
	Files      []string            `json:"files"` // 这一步提交的材料对象键，对应 buyer_materials / seller_materials 的 key
	At         time.Time           `json:"at"`
	TimeApprox bool                `json:"time_approx"` // 迁移前的争议回填时按其他字段推算的时间
}

// newEvent 是要写入的一条事件。
type newEvent struct {
	Kind      string
	Actor     string
	ActorID   int64 // 后台账号；0 = 不填
	Status    int16 // 0 = 不填
	Note      string
	Files     []string
	AdminOnly bool
}

// addEvent 写一条事件（调用方在同一事务里）。时间取服务时钟。
func (s *Service) addEvent(ctx context.Context, q db.Querier, disputeID int64, e newEvent) error {
	var actorID, status, note any
	if e.ActorID != 0 {
		actorID = e.ActorID
	}
	if e.Status != 0 {
		status = e.Status
	}
	if e.Note != "" {
		note = e.Note
	}
	files := e.Files
	if files == nil {
		files = []string{}
	}
	_, err := q.Exec(ctx, `INSERT INTO dispute_events (dispute_id, kind, actor, actor_id, status, note, files, admin_only, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, disputeID, e.Kind, e.Actor, actorID, status, note, files, e.AdminOnly, s.Clock.Now())
	return err
}

// actorOf 把查看者身份换成事件动作方。
func actorOf(v Viewer) string {
	switch v {
	case AsBuyer:
		return ActorBuyer
	case AsSeller:
		return ActorSeller
	}
	return ActorStaff
}

// events 读一笔争议的时间线（管理端含 admin_only 的事件与处理人）。
func (s *Service) events(ctx context.Context, q db.Querier, disputeID int64, v Viewer) ([]Event, error) {
	// 管理端时间线带处理人用户名（LEFT JOIN staff，账号不存在时为空）
	rows, err := q.Query(ctx, `SELECT e.kind, e.actor, e.actor_id, s.username, e.status, e.note, e.files, e.created_at, e.time_approx
		FROM dispute_events e LEFT JOIN staff s ON s.id = e.actor_id
		WHERE e.dispute_id = $1 AND (NOT e.admin_only OR $2) ORDER BY e.created_at, e.id`, disputeID, v == AsAdmin)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var e Event
		var actorID *int64
		var actorName *string
		var status *int16
		if err := rows.Scan(&e.Kind, &e.Actor, &actorID, &actorName, &status, &e.Note, &e.Files, &e.At, &e.TimeApprox); err != nil {
			return nil, err
		}
		if actorID != nil && v == AsAdmin {
			a := ids.Format(ids.Staff, *actorID)
			e.ActorID = &a
			e.ActorName = actorName
		}
		if status != nil {
			st := enum.DisputeStatus(*status)
			e.Status = &st
		}
		if e.Files == nil {
			e.Files = []string{}
		}
		e.At = e.At.UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

// Material 是一份争议材料（对外形式）。
type Material struct {
	ID          *string    `json:"id"` // fil_…；对象键在 files 表里找不到时为 null
	Key         string     `json:"key"`
	Name        string     `json:"name"`
	Size        int64      `json:"size"`
	ContentType string     `json:"content_type"`
	PreviewURL  *string    `json:"preview_url"` // 按查看者给地址：买家 / 卖家走争议当事人鉴权，管理端走后台文件预览；找不到文件时为 null
	UploadedAt  *time.Time `json:"uploaded_at"`
}

// MaterialURL 是查看者预览 / 下载争议材料的地址（加 ?download=1 为附件下载）。
func MaterialURL(v Viewer, disputeID, fileID int64) string {
	switch v {
	case AsBuyer:
		return "/api/console/buy/disputes/" + ids.Format(ids.Dispute, disputeID) + "/files/" + ids.Format(ids.File, fileID)
	case AsSeller:
		return "/api/console/sell/disputes/" + ids.Format(ids.Dispute, disputeID) + "/files/" + ids.Format(ids.File, fileID)
	}
	return file.AdminURL(fileID)
}

// materials 把双方的对象键换成材料信息（一次查询）。
func (s *Service) materials(ctx context.Context, q db.Querier, d *row, v Viewer) (buyer, seller []Material, err error) {
	all := append(append([]string{}, d.BuyerKeys...), d.SellerKeys...)
	m, err := file.ByKeys(ctx, q, all)
	if err != nil {
		return nil, nil, err
	}
	conv := func(keys []string) []Material {
		out := []Material{}
		for _, k := range keys {
			f, ok := m[k]
			if !ok {
				out = append(out, Material{Key: k, Name: path.Base(k)})
				continue
			}
			id, u, at := f.ExternalID(), MaterialURL(v, d.ID, f.ID), f.CreatedAt.UTC()
			out = append(out, Material{ID: &id, Key: k, Name: f.Name, Size: f.Size, ContentType: f.Mime, PreviewURL: &u, UploadedAt: &at})
		}
		return out
	}
	return conv(d.BuyerKeys), conv(d.SellerKeys), nil
}

// handleFile 是 GET /api/console/buy|sell/disputes/{id}/files/{file_id}：争议当事人（买家或卖家）读这笔争议引用的材料，
// 包括对方提交的。不是当事人、或文件不在这笔争议的材料里，一律 404。
func (s *Service) handleFile(v Viewer) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		uid, err := userOf(r)
		if err != nil {
			return err
		}
		id, err := httpx.PathID(r, "id", ids.Dispute)
		if err != nil {
			return err
		}
		fid, err := httpx.PathID(r, "file_id", ids.File)
		if err != nil {
			return err
		}
		ctx := r.Context()
		d, err := s.load(ctx, s.DB, id, false)
		if err != nil {
			return err
		}
		if (v == AsBuyer && d.BuyerID != uid) || (v == AsSeller && d.SellerID != uid) {
			return httpx.NotFound("争议不存在")
		}
		f, err := file.Get(ctx, s.DB, fid)
		if err != nil {
			return err
		}
		if !slices.Contains(d.BuyerKeys, f.Key) && !slices.Contains(d.SellerKeys, f.Key) {
			return httpx.NotFound("文件不存在")
		}
		return file.Serve(w, r, s.Storage, f)
	}
}
