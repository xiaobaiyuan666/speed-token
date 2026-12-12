package notify

import (
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 公告状态：draft → published → withdrawn；draft 也可以直接撤回（作废）。撤回后不能再发布（重新发一条）。

type announcementDTO struct {
	ID          string                  `json:"id"`
	Title       string                  `json:"title"`
	Content     string                  `json:"content"`
	Status      enum.AnnouncementStatus `json:"status"`
	PublishAt   *time.Time              `json:"publish_at"`
	PublishedAt *time.Time              `json:"published_at"`
	WithdrawnAt *time.Time              `json:"withdrawn_at"`
	CreatedBy   *string                 `json:"created_by"`
	CreatedAt   time.Time               `json:"created_at"`
	UpdatedAt   time.Time               `json:"updated_at"`
}

const announcementCols = `id, title, body, status, publish_at, published_at, withdrawn_at, created_by, created_at, updated_at`

func scanAnnouncement(row pgx.Row) (announcementDTO, error) {
	var a announcementDTO
	var id int64
	var status int16
	var createdBy *int64
	if err := row.Scan(&id, &a.Title, &a.Content, &status, &a.PublishAt, &a.PublishedAt, &a.WithdrawnAt, &createdBy,
		&a.CreatedAt, &a.UpdatedAt); err != nil {
		return a, err
	}
	a.ID, a.Status = ids.Format(ids.Announcement, id), enum.AnnouncementStatus(status)
	if createdBy != nil {
		s := ids.Format(ids.Staff, *createdBy)
		a.CreatedBy = &s
	}
	return a, nil
}

// GET /api/admin/announcements?status=&page=
func (h *handlers) adminListAnnouncements(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	var status *int16
	if s := r.URL.Query().Get("status"); s != "" {
		v, err := enum.ParseAnnouncementStatus(s)
		if err != nil {
			return httpx.BadRequest("status 取值不对")
		}
		status = &v
	}
	ctx := r.Context()
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM announcements WHERE $1::smallint IS NULL OR status = $1`, status).Scan(&total); err != nil {
		return err
	}
	rows, err := h.d.DB.Query(ctx, `SELECT `+announcementCols+` FROM announcements WHERE $1::smallint IS NULL OR status = $1
		ORDER BY created_at DESC, id DESC LIMIT $2 OFFSET $3`, status, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []announcementDTO
	for rows.Next() {
		a, err := scanAnnouncement(rows)
		if err != nil {
			return err
		}
		items = append(items, a)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, pg))
	return nil
}

type createAnnouncementReq struct {
	Title     string     `json:"title"`
	Content   string     `json:"content"`
	Publish   bool       `json:"publish"`
	PublishAt *time.Time `json:"publish_at"` // 可选：计划展示时间；为空表示发布即展示
}

func validAnnouncement(title, content string) error {
	if n := utf8.RuneCountInString(title); n < 1 || n > 100 {
		return httpx.BadRequest("标题 1–100 字")
	}
	if n := utf8.RuneCountInString(content); n < 1 || n > 20000 {
		return httpx.BadRequest("正文 1–20000 字")
	}
	return nil
}

// staffID 返回当前后台账号 ID；没有后台会话时为 nil（写 NULL）。
func staffID(r *http.Request) any {
	if s := auth.StaffSession(r.Context()); s != nil {
		return s.SubjectID
	}
	return nil
}

// POST /api/admin/announcements：新建（publish=true 时直接发布）。
func (h *handlers) adminCreateAnnouncement(w http.ResponseWriter, r *http.Request) error {
	var req createAnnouncementReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	req.Title, req.Content = strings.TrimSpace(req.Title), strings.TrimSpace(req.Content)
	if err := validAnnouncement(req.Title, req.Content); err != nil {
		return err
	}
	now := h.now()
	id := ids.New()
	status := enum.AnnounceDraft
	var publishedAt *time.Time
	if req.Publish {
		status, publishedAt = enum.AnnouncePublished, &now
	}
	var out announcementDTO
	err := db.InTx(r.Context(), h.d.DB, func(tx pgx.Tx) error {
		var err error
		out, err = scanAnnouncement(tx.QueryRow(r.Context(), `
			INSERT INTO announcements (id, title, body, status, publish_at, published_at, created_by, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8) RETURNING `+announcementCols,
			id, req.Title, req.Content, status, req.PublishAt, publishedAt, staffID(r), now))
		if err != nil {
			return err
		}
		return audit.Write(r.Context(), tx, audit.Entry{Action: "announcement.create", ObjectType: "announcement",
			ObjectID: out.ID, After: map[string]any{"title": out.Title, "status": out.Status.Code(), "publish_at": out.PublishAt}})
	})
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, out)
	return nil
}

func (h *handlers) adminPublishAnnouncement(w http.ResponseWriter, r *http.Request) error {
	return h.transitionAnnouncement(w, r, "announcement.publish", []int16{enum.AnnounceDraft}, enum.AnnouncePublished)
}

func (h *handlers) adminWithdrawAnnouncement(w http.ResponseWriter, r *http.Request) error {
	return h.transitionAnnouncement(w, r, "announcement.withdraw", []int16{enum.AnnounceDraft, enum.AnnouncePublished}, enum.AnnounceWithdrawn)
}

type reasonReq struct {
	Reason string `json:"reason"`
}

func (h *handlers) transitionAnnouncement(w http.ResponseWriter, r *http.Request, action string, from []int16, to int16) error {
	id, err := httpx.PathID(r, "id", ids.Announcement)
	if err != nil {
		return err
	}
	var req reasonReq
	if r.ContentLength != 0 {
		if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
			return err
		}
	}
	if to == enum.AnnounceWithdrawn && strings.TrimSpace(req.Reason) == "" {
		return httpx.BadRequest("撤回公告必填原因")
	}
	now := h.now()
	var out announcementDTO
	err = db.InTx(r.Context(), h.d.DB, func(tx pgx.Tx) error {
		var status int16
		err := tx.QueryRow(r.Context(), `SELECT status FROM announcements WHERE id = $1 FOR UPDATE`, id).Scan(&status)
		if db.IsNoRows(err) {
			return httpx.NotFound("公告不存在")
		}
		if err != nil {
			return err
		}
		if status == to {
			out, err = scanAnnouncement(tx.QueryRow(r.Context(), `SELECT `+announcementCols+` FROM announcements WHERE id = $1`, id))
			return err // 幂等
		}
		allowed := false
		for _, f := range from {
			allowed = allowed || f == status
		}
		if !allowed {
			return httpx.Conflict("公告当前状态（" + enum.AnnouncementStatus(status).Code() + "）不能执行该操作")
		}
		out, err = scanAnnouncement(tx.QueryRow(r.Context(), `UPDATE announcements SET status = $2::smallint, updated_at = $3,
			published_at = CASE WHEN $2::smallint = 2 THEN $3 ELSE published_at END,
			withdrawn_at = CASE WHEN $2::smallint = 3 THEN $3 ELSE withdrawn_at END
			WHERE id = $1 RETURNING `+announcementCols, id, to, now))
		if err != nil {
			return err
		}
		return audit.Write(r.Context(), tx, audit.Entry{Action: action, ObjectType: "announcement", ObjectID: out.ID,
			Before: map[string]any{"status": enum.AnnouncementStatus(status).Code()},
			After:  map[string]any{"status": out.Status.Code(), "reason": strings.TrimSpace(req.Reason)}})
	})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

type publicAnnouncementDTO struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Content     string    `json:"content"`
	PublishedAt time.Time `json:"published_at"`
}

// GET /api/announcements：已发布且到了展示时间的公告，新的在前。
func (h *handlers) publicAnnouncements(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	now := h.now()
	const where = `status = 2 AND (publish_at IS NULL OR publish_at <= $1)`
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM announcements WHERE `+where, now).Scan(&total); err != nil {
		return err
	}
	rows, err := h.d.DB.Query(ctx, `SELECT id, title, body, GREATEST(COALESCE(publish_at, published_at), published_at)
		FROM announcements WHERE `+where+` ORDER BY COALESCE(publish_at, published_at) DESC, id DESC LIMIT $2 OFFSET $3`,
		now, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []publicAnnouncementDTO
	for rows.Next() {
		var a publicAnnouncementDTO
		var id int64
		if err := rows.Scan(&id, &a.Title, &a.Content, &a.PublishedAt); err != nil {
			return err
		}
		a.ID = ids.Format(ids.Announcement, id)
		items = append(items, a)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, pg))
	return nil
}
