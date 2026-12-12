package notify

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

func (h *handlers) wrap(f httpx.HandlerFunc) http.Handler { return httpx.Handle(f) }

type messageDTO struct {
	ID        string     `json:"id"`
	Kind      Kind       `json:"kind"`
	Category  Category   `json:"category"`
	Side      Side       `json:"side"` // 工作台口径：buy / sell / system（资金类按单据拆开）
	Title     string     `json:"title"`
	Content   string     `json:"content"`
	Target    *string    `json:"target"`
	Read      bool       `json:"read"`
	ReadAt    *time.Time `json:"read_at"`
	CreatedAt time.Time  `json:"created_at"`
}

type messagePage struct {
	httpx.List[messageDTO]
	UnreadCount int64 `json:"unread_count"`
	// 各工作台口径的未读数（buy / sell / system 三个键恒在），卖家中心铃铛读 sell
	UnreadBySide map[Side]int64 `json:"unread_by_side"`
}

// unreadStats 返回全部未读数和按工作台口径的未读数。
func (h *handlers) unreadStats(ctx context.Context, uid int64) (int64, map[Side]int64, error) {
	by := make(map[Side]int64, len(Sides))
	for _, s := range Sides {
		by[s] = 0
	}
	rows, err := h.d.DB.Query(ctx, `SELECT kind, count(*) FROM messages WHERE user_id = $1 AND read_at IS NULL GROUP BY kind`, uid)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var total int64
	for rows.Next() {
		var kind int16
		var n int64
		if err := rows.Scan(&kind, &n); err != nil {
			return 0, nil, err
		}
		total += n
		by[Kind(kind).Side()] += n
	}
	return total, by, rows.Err()
}

func currentUser(r *http.Request) (int64, error) {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return uid, nil
}

// GET /api/console/messages?category=&side=&unread=true&page=&page_size=
// side（buy / sell / system）与 category 同时给时取交集。
func (h *handlers) listMessages(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	cat, err := ParseCategory(q.Get("category"))
	if err != nil {
		return httpx.BadRequest("category 取 buy、sell、funds、system")
	}
	side, err := ParseSide(q.Get("side"))
	if err != nil {
		return httpx.BadRequest("side 取 buy、sell、system")
	}
	unreadOnly := false
	if s := q.Get("unread"); s != "" {
		if unreadOnly, err = strconv.ParseBool(s); err != nil {
			return httpx.BadRequest("unread 取 true 或 false")
		}
	}
	kinds := kindFilter(cat, side)
	ctx := r.Context()
	const where = `user_id = $1 AND ($2::smallint[] IS NULL OR kind = ANY($2)) AND (NOT $3 OR read_at IS NULL)`
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM messages WHERE `+where, uid, kinds, unreadOnly).Scan(&total); err != nil {
		return err
	}
	unread, bySide, err := h.unreadStats(ctx, uid)
	if err != nil {
		return err
	}
	rows, err := h.d.DB.Query(ctx, `SELECT id, kind, title, body, target, read_at, created_at FROM messages
		WHERE `+where+` ORDER BY created_at DESC, id DESC LIMIT $4 OFFSET $5`, uid, kinds, unreadOnly, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []messageDTO
	for rows.Next() {
		var m messageDTO
		var id int64
		var kind int16
		if err := rows.Scan(&id, &kind, &m.Title, &m.Content, &m.Target, &m.ReadAt, &m.CreatedAt); err != nil {
			return err
		}
		m.ID, m.Kind = ids.Format(ids.Message, id), Kind(kind)
		m.Category, m.Side, m.Read = m.Kind.Category(), m.Kind.Side(), m.ReadAt != nil
		items = append(items, m)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, messagePage{List: httpx.NewList(items, total, pg), UnreadCount: unread, UnreadBySide: bySide})
	return nil
}

type readResp struct {
	Updated      int64          `json:"updated"`
	UnreadCount  int64          `json:"unread_count"`
	UnreadBySide map[Side]int64 `json:"unread_by_side"`
}

// POST /api/console/messages/{id}/read：幂等；不是本人的消息按不存在处理。
func (h *handlers) readMessage(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.Message)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var readAt *time.Time
	err = h.d.DB.QueryRow(ctx, `SELECT read_at FROM messages WHERE id = $1 AND user_id = $2`, id, uid).Scan(&readAt)
	if db.IsNoRows(err) {
		return httpx.NotFound("消息不存在")
	}
	if err != nil {
		return err
	}
	tag, err := h.d.DB.Exec(ctx, `UPDATE messages SET read_at = $3 WHERE id = $1 AND user_id = $2 AND read_at IS NULL`, id, uid, h.now())
	if err != nil {
		return err
	}
	unread, bySide, err := h.unreadStats(ctx, uid)
	if err != nil {
		return err
	}
	httpx.OK(w, readResp{Updated: tag.RowsAffected(), UnreadCount: unread, UnreadBySide: bySide})
	return nil
}

// POST /api/console/messages/read-all?category=&side=：全部（或某分类、某工作台口径）标为已读。
func (h *handlers) readAll(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	cat, err := ParseCategory(r.URL.Query().Get("category"))
	if err != nil {
		return httpx.BadRequest("category 取 buy、sell、funds、system")
	}
	side, err := ParseSide(r.URL.Query().Get("side"))
	if err != nil {
		return httpx.BadRequest("side 取 buy、sell、system")
	}
	ctx := r.Context()
	tag, err := h.d.DB.Exec(ctx, `UPDATE messages SET read_at = $3 WHERE user_id = $1 AND read_at IS NULL
		AND ($2::smallint[] IS NULL OR kind = ANY($2))`, uid, kindFilter(cat, side), h.now())
	if err != nil {
		return err
	}
	unread, bySide, err := h.unreadStats(ctx, uid)
	if err != nil {
		return err
	}
	httpx.OK(w, readResp{Updated: tag.RowsAffected(), UnreadCount: unread, UnreadBySide: bySide})
	return nil
}
