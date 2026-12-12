package report

import (
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// 联系平台：冻结横幅、目录缺失、挂牌上限、被运营暂停等处统一的「联系平台」入口。
// 用户的留言自动带上当时所在页面（page）和对象编号（object_ref），进运营的统一待办（contact_requests，员工通知同时提醒）；
// 运营在管理端「用户留言」页（/admin/contacts，有待回复时显示在「交易与售后」）里回复，回复以站内信发给用户（同一个页面链接）。占位的运营邮箱已去掉。

// 留言状态（contact_requests.status）。
const (
	contactOpen    int16 = 1
	contactReplied int16 = 2
	contactClosed  int16 = 3
)

var contactStatusCode = map[int16]string{contactOpen: "open", contactReplied: "replied", contactClosed: "closed"}

// contactTopics 是可选的主题（前端按入口预选）。补了买家常用的四类：充值与退款、调用报错、账号与安全、投诉与申诉。
var contactTopics = map[string]string{
	"recharge":         "充值与退款",
	"call_error":       "调用报错",
	"account_security": "账号与安全",
	"complaint":        "投诉与申诉",
	"sell_frozen":      "卖出能力冻结",
	"catalog":          "目录里没有的模型",
	"listing_limit":    "在售挂牌上限",
	"listing_pause":    "挂牌被运营暂停",
	"settlement":       "对账与结算",
	"invoice":          "开票",
	"kyc":              "实名认证",
	"other":            "其他",
}

// contactDailyMax：每人每天最多留言几条（防刷）。
const contactDailyMax = 10

type contactReq struct {
	Topic     string `json:"topic"`
	Page      string `json:"page"`
	ObjectRef string `json:"object_ref"`
	Body      string `json:"body"`
}

// ContactDTO 是一条留言。
type ContactDTO struct {
	ID         string     `json:"id"`
	UserID     string     `json:"user_id,omitempty"`
	UserName   string     `json:"user_name,omitempty"`
	Topic      string     `json:"topic"`
	TopicLabel string     `json:"topic_label"`
	Page       string     `json:"page"`
	ObjectRef  *string    `json:"object_ref"`
	Body       string     `json:"body"`
	Status     string     `json:"status"` // open / replied / closed
	Reply      *string    `json:"reply"`
	HandledAt  *time.Time `json:"handled_at"`
	CreatedAt  time.Time  `json:"created_at"`
}

func cleanPage(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || utf8.RuneCountInString(s) > 300 {
		return "/"
	}
	return s
}

// POST /api/console/contact
func (h *handlers) createContact(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	var req contactReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	topic := strings.TrimSpace(req.Topic)
	if _, ok := contactTopics[topic]; !ok {
		topic = "other"
	}
	body := strings.TrimSpace(req.Body)
	if body == "" || utf8.RuneCountInString(body) > 2000 {
		return httpx.BadRequest("请写清楚要咨询的事（2000 字以内）")
	}
	obj := strings.TrimSpace(req.ObjectRef)
	if utf8.RuneCountInString(obj) > 100 {
		obj = string([]rune(obj)[:100])
	}
	now := h.now()
	id := ids.New()
	err = db.InTx(r.Context(), h.d.DB, func(tx pgx.Tx) error {
		var n int64
		if err := tx.QueryRow(r.Context(), `SELECT count(*) FROM contact_requests WHERE user_id = $1 AND created_at > $2`, uid, now.Add(-24*time.Hour)).Scan(&n); err != nil {
			return err
		}
		if n >= contactDailyMax {
			return httpx.E(httpx.CodeTooManyRequests, "今天留言次数太多了，请等运营回复后再留言")
		}
		var objRef any
		if obj != "" {
			objRef = obj
		}
		if _, err := tx.Exec(r.Context(), `INSERT INTO contact_requests (id, user_id, topic, page, object_ref, body, status, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, id, uid, topic, cleanPage(req.Page), objRef, body, contactOpen, now); err != nil {
			return err
		}
		return audit.Write(r.Context(), tx, audit.Entry{Action: "contact_request.create", ObjectType: "contact_request", ObjectID: ids.Format(ids.ContactRequest, id),
			After: map[string]any{"topic": topic, "page": cleanPage(req.Page), "object_ref": obj}})
	})
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"id": ids.Format(ids.ContactRequest, id), "status": "open",
		"message": "已发给平台运营，一般 1 个工作日内回复，回复会通过站内信通知你。"})
	return nil
}

const contactCols = `c.id, c.user_id, c.topic, c.page, c.object_ref, c.body, c.status, c.reply, c.handled_at, c.created_at`

func scanContact(row pgx.Row, admin bool) (ContactDTO, error) {
	var x ContactDTO
	var id, uid int64
	var st int16
	var name string
	dest := []any{&id, &uid, &x.Topic, &x.Page, &x.ObjectRef, &x.Body, &st, &x.Reply, &x.HandledAt, &x.CreatedAt}
	if admin {
		dest = append(dest, &name)
	}
	if err := row.Scan(dest...); err != nil {
		return x, err
	}
	x.ID, x.Status, x.TopicLabel = ids.Format(ids.ContactRequest, id), contactStatusCode[st], contactTopics[x.Topic]
	if admin {
		x.UserID, x.UserName = ids.Format(ids.User, uid), name
	}
	return x, nil
}

// GET /api/console/contact：我的留言（最近 50 条）。
func (h *handlers) myContacts(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	rows, err := h.d.DB.Query(r.Context(), `SELECT `+contactCols+` FROM contact_requests c WHERE c.user_id = $1 ORDER BY c.created_at DESC LIMIT 50`, uid)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []ContactDTO{}
	for rows.Next() {
		x, err := scanContact(rows, false)
		if err != nil {
			return err
		}
		out = append(out, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"items": out, "topics": contactTopics})
	return nil
}

// GET /api/admin/contact-requests?status=open|replied|closed
func (h *handlers) adminContacts(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	st := contactOpen
	switch r.URL.Query().Get("status") {
	case "", "open":
	case "replied":
		st = contactReplied
	case "closed":
		st = contactClosed
	default:
		return httpx.BadRequest("status 取 open、replied、closed")
	}
	var total int64
	if err := h.d.DB.QueryRow(r.Context(), `SELECT count(*) FROM contact_requests WHERE status = $1`, st).Scan(&total); err != nil {
		return err
	}
	order := "c.created_at"
	if st != contactOpen {
		order = "c.handled_at DESC NULLS LAST"
	}
	rows, err := h.d.DB.Query(r.Context(), `SELECT `+contactCols+`, `+adminNameSQL("c.user_id")+` FROM contact_requests c
		WHERE c.status = $1 ORDER BY `+order+` LIMIT $2 OFFSET $3`, st, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []ContactDTO{}
	for rows.Next() {
		x, err := scanContact(rows, true)
		if err != nil {
			return err
		}
		out = append(out, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(out, total, pg))
	return nil
}

type contactReplyReq struct {
	Reply string `json:"reply"`
	Close bool   `json:"close"` // true = 不回复直接关闭（如重复留言），reply 写原因
}

// POST /api/admin/contact-requests/{id}/reply：回复（站内信发给用户）或关闭。
func (h *handlers) replyContact(w http.ResponseWriter, r *http.Request) error {
	ss := auth.StaffSession(r.Context())
	if ss == nil {
		return httpx.E(httpx.CodeUnauthorized, "请先登录管理端")
	}
	id, err := httpx.PathID(r, "id", ids.ContactRequest)
	if err != nil {
		return err
	}
	var req contactReplyReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	reply := strings.TrimSpace(req.Reply)
	if reply == "" || utf8.RuneCountInString(reply) > 2000 {
		return httpx.BadRequest("请写回复内容（关闭时写原因），2000 字以内")
	}
	now := h.now()
	to := contactReplied
	if req.Close {
		to = contactClosed
	}
	err = db.InTx(r.Context(), h.d.DB, func(tx pgx.Tx) error {
		var uid int64
		var topic, page string
		err := tx.QueryRow(r.Context(), `UPDATE contact_requests SET status = $2, reply = $3, handled_by = $4, handled_at = $5
			WHERE id = $1 AND status = $6 RETURNING user_id, topic, page`, id, to, reply, ss.SubjectID, now, contactOpen).Scan(&uid, &topic, &page)
		if db.IsNoRows(err) {
			return httpx.Conflict("留言不存在或已处理")
		}
		if err != nil {
			return err
		}
		if !req.Close {
			if _, err := notify.Send(r.Context(), tx, notify.Message{UserID: uid, Kind: notify.KindSystemNotice, Title: "平台回复了你的留言：" + contactTopics[topic],
				Body: reply, Target: page, DedupeKey: "contact:" + ids.Format(ids.ContactRequest, id)}); err != nil {
				return err
			}
		}
		return audit.Write(r.Context(), tx, audit.Entry{Action: "contact_request." + contactStatusCode[to], ObjectType: "contact_request",
			ObjectID: ids.Format(ids.ContactRequest, id), After: map[string]any{"status": contactStatusCode[to], "reply": reply}})
	})
	if err != nil {
		return err
	}
	httpx.OK(w, map[string]any{"id": ids.Format(ids.ContactRequest, id), "status": contactStatusCode[to]})
	return nil
}
