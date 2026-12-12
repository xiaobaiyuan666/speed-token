package webhook

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
)

// Register 注册本模块的接口。
func Register(mux *http.ServeMux, d *app.Deps) {
	r := app.NewRouter(mux, d)
	s := &service{d: d}
	r.Console("GET /api/console/buy/webhooks", httpx.Handle(s.list))
	r.Console("POST /api/console/buy/webhooks", httpx.Handle(s.create))
	r.Console("PATCH /api/console/buy/webhooks/{id}", httpx.Handle(s.patch))
	r.Console("DELETE /api/console/buy/webhooks/{id}", httpx.Handle(s.remove))
	r.Console("POST /api/console/buy/webhooks/{id}/rotate-secret", httpx.Handle(s.rotate))
	r.Console("POST /api/console/buy/webhooks/{id}/test", httpx.Handle(s.test))
	r.Console("GET /api/console/buy/webhooks/{id}/deliveries", httpx.Handle(s.deliveries))
	r.Console("POST /api/console/buy/webhooks/deliveries/{id}/redeliver", httpx.Handle(s.redeliver))
}

// Jobs：无定时任务（投递走 outbox）。
func Jobs(d *app.Deps) []app.Job { return nil }

// SyncHandlers 返回 webhook.deliver 的处理函数（worker）。
func SyncHandlers(d *app.Deps) map[string]outbox.Handler {
	dev := isDev(d)
	// 生产经 egress 的买家 Webhook 出口投递（ST_WEBHOOK_PROXY）；配错时退回直连并告警（生产直连发不出去）
	proxy := strings.TrimSpace(os.Getenv("ST_WEBHOOK_PROXY"))
	hc, err := ClientVia(5*time.Second, dev, proxy)
	if err != nil {
		if d.Log != nil {
			d.Log.Error("webhook: 代理配置无效，退回直连", "err", err)
		}
		hc = Client(5*time.Second, dev)
	} else if proxy == "" && !dev && d.Log != nil {
		d.Log.Warn("webhook: 未配置 ST_WEBHOOK_PROXY，买家 Webhook 直连投递（生产 worker 没有直连公网的路由，会全部失败）")
	}
	s := &Sender{DB: d.DB, Q: d.DB, HC: hc, Dev: dev, Secret: secretFunc(d.Hasher), Now: time.Now}
	return map[string]outbox.Handler{TaskDeliver: s.Handle}
}

func isDev(d *app.Deps) bool { return d.Config != nil && d.Config.IsDev() }

// secretFunc 由盐派生签名密钥（whsec_ + HMAC(ST_HASH_PEPPER, 'buyer_webhook', hex(盐))）。
func secretFunc(h *crypto.Hasher) func(salt []byte) (string, error) {
	return func(salt []byte) (string, error) {
		if h == nil || len(salt) != saltBytes {
			return "", httpx.E(httpx.CodeUnavailable, "Webhook 暂不可用（服务端密钥未配置）")
		}
		return SecretPrefix + h.Hash(hmacKind, hex.EncodeToString(salt)), nil
	}
}

type service struct{ d *app.Deps }

// DTO 是 Webhook 的对外形式（不含密钥，只给后四位）。
type DTO struct {
	ID           string        `json:"id"`
	URL          string        `json:"url"`
	Events       []string      `json:"events"` // 空数组 = 全部事件
	Enabled      bool          `json:"enabled"`
	Remark       *string       `json:"remark"`
	SecretMasked string        `json:"secret_masked"`
	CreatedAt    time.Time     `json:"created_at"`
	UpdatedAt    time.Time     `json:"updated_at"`
	LastDelivery *DeliveryDTO  `json:"last_delivery"`
	Stats        deliveryStats `json:"stats"` // 近 7 天
}

type deliveryStats struct {
	Sent   int64 `json:"sent"`
	Failed int64 `json:"failed"`
}

// DeliveryDTO 是一条投递记录。
type DeliveryDTO struct {
	ID          string          `json:"id"`
	Event       string          `json:"event"`
	Test        bool            `json:"test"`
	Status      string          `json:"status"` // pending / sent / failed / skipped
	Attempts    int             `json:"attempts"`
	HTTPStatus  *int32          `json:"http_status"`
	LastError   *string         `json:"last_error"`
	DurationMS  *int32          `json:"duration_ms"`
	Payload     json.RawMessage `json:"payload"`
	CreatedAt   time.Time       `json:"created_at"`
	LastTryAt   *time.Time      `json:"last_try_at"`
	DeliveredAt *time.Time      `json:"delivered_at"`
}

func statusCode(s int16) string {
	switch s {
	case DeliverySent:
		return "sent"
	case DeliveryFailed:
		return "failed"
	case DeliverySkipped:
		return "skipped"
	}
	return "pending"
}

type createdDTO struct {
	DTO
	Secret string `json:"secret"` // 只在这一次响应里出现
}

type listDTO struct {
	Items          []DTO       `json:"items"`
	Limit          int         `json:"limit"`
	Events         []EventInfo `json:"events"`
	AllowHTTP      bool        `json:"allow_http"` // 开发 / 测试环境：放行 http 与本机地址
	SignatureHdr   string      `json:"signature_header"`
	MaxAttempts    int         `json:"max_attempts"`
	TimeoutSeconds int         `json:"timeout_seconds"`
}

func userID(r *http.Request) (int64, error) {
	uid, ok := auth.UserID(r.Context())
	if !ok {
		return 0, httpx.E(httpx.CodeUnauthorized, "请先登录")
	}
	return uid, nil
}

type row struct {
	ID         int64
	UserID     int64
	URL        string
	Events     []string
	Enabled    bool
	Remark     *string
	SecretTail string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

const cols = `id, user_id, url, events, enabled, remark, secret_tail, created_at, updated_at`

func scanRow(r pgx.Row) (*row, error) {
	var x row
	if err := r.Scan(&x.ID, &x.UserID, &x.URL, &x.Events, &x.Enabled, &x.Remark, &x.SecretTail, &x.CreatedAt, &x.UpdatedAt); err != nil {
		return nil, err
	}
	if x.Events == nil {
		x.Events = []string{}
	}
	return &x, nil
}

var errNotFound = httpx.NotFound("Webhook 不存在")

func get(ctx context.Context, q db.Querier, uid, id int64, forUpdate bool) (*row, error) {
	sql := `SELECT ` + cols + ` FROM buyer_webhooks WHERE id = $1 AND user_id = $2 AND deleted_at IS NULL`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	x, err := scanRow(q.QueryRow(ctx, sql, id, uid))
	if db.IsNoRows(err) {
		return nil, errNotFound
	}
	return x, err
}

func toDTO(x *row) DTO {
	return DTO{ID: ids.Format(KindWebhook, x.ID), URL: x.URL, Events: x.Events, Enabled: x.Enabled, Remark: x.Remark,
		SecretMasked: SecretPrefix + "****" + x.SecretTail, CreatedAt: x.CreatedAt, UpdatedAt: x.UpdatedAt}
}

func scanDelivery(r pgx.Row) (DeliveryDTO, error) {
	var d DeliveryDTO
	var id int64
	var st int16
	var payload []byte
	err := r.Scan(&id, &d.Event, &d.Test, &st, &d.Attempts, &d.HTTPStatus, &d.LastError, &d.DurationMS, &payload, &d.CreatedAt, &d.LastTryAt, &d.DeliveredAt)
	d.ID, d.Status, d.Payload = ids.Format(KindDelivery, id), statusCode(st), payload
	return d, err
}

const deliveryCols = `id, event, is_test, status, attempts, http_status, last_error, duration_ms, payload, created_at, last_try_at, delivered_at`

func (s *service) enrich(ctx context.Context, x *row) (DTO, error) {
	out := toDTO(x)
	d, err := scanDelivery(s.d.DB.QueryRow(ctx, `SELECT `+deliveryCols+` FROM webhook_deliveries WHERE webhook_id = $1
		ORDER BY created_at DESC, id DESC LIMIT 1`, x.ID))
	if err == nil {
		out.LastDelivery = &d
	} else if !db.IsNoRows(err) {
		return out, err
	}
	err = s.d.DB.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status = 2), count(*) FILTER (WHERE status = 3)
		FROM webhook_deliveries WHERE webhook_id = $1 AND created_at >= now() - interval '7 days'`, x.ID).Scan(&out.Stats.Sent, &out.Stats.Failed)
	return out, err
}

func (s *service) list(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	rows, err := s.d.DB.Query(ctx, `SELECT `+cols+` FROM buyer_webhooks WHERE user_id = $1 AND deleted_at IS NULL ORDER BY created_at, id`, uid)
	if err != nil {
		return err
	}
	var xs []*row
	for rows.Next() {
		x, err := scanRow(rows)
		if err != nil {
			rows.Close()
			return err
		}
		xs = append(xs, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	items := make([]DTO, 0, len(xs))
	for _, x := range xs {
		d, err := s.enrich(ctx, x)
		if err != nil {
			return err
		}
		items = append(items, d)
	}
	httpx.OK(w, listDTO{Items: items, Limit: MaxPerUser, Events: Events, AllowHTTP: isDev(s.d), SignatureHdr: SignatureHdr,
		MaxAttempts: MaxAttempts, TimeoutSeconds: 5})
	return nil
}

func normalizeEvents(in []string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, e := range in {
		e = strings.TrimSpace(e)
		if e == "" || seen[e] {
			continue
		}
		if !knownEvent(e) {
			return nil, httpx.BadRequest("未知的事件 " + e)
		}
		seen[e] = true
		out = append(out, e)
	}
	if len(out) == len(Events) {
		return []string{}, nil // 全选等同于全部（以后新增的事件也会推）
	}
	return out, nil
}

func validRemark(p *string) (*string, error) {
	if p == nil {
		return nil, nil
	}
	v := strings.TrimSpace(*p)
	if v == "" {
		return nil, nil
	}
	if utf8.RuneCountInString(v) > MaxRemarkLen {
		return nil, httpx.BadRequest("备注最长 100 字")
	}
	return &v, nil
}

func newSalt() ([]byte, error) {
	b := make([]byte, saltBytes)
	_, err := rand.Read(b)
	return b, err
}

type createReq struct {
	URL    string   `json:"url"`
	Events []string `json:"events"`
	Remark *string  `json:"remark"`
}

func (s *service) create(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	var req createReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	u, err := ValidateURL(req.URL, isDev(s.d))
	if err != nil {
		return httpx.BadRequest(err.Error())
	}
	events, err := normalizeEvents(req.Events)
	if err != nil {
		return err
	}
	remark, err := validRemark(req.Remark)
	if err != nil {
		return err
	}
	salt, err := newSalt()
	if err != nil {
		return err
	}
	secret, err := secretFunc(s.d.Hasher)(salt)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var x *row
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, uid); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM buyer_webhooks WHERE user_id = $1 AND deleted_at IS NULL`, uid).Scan(&n); err != nil {
			return err
		}
		if n >= MaxPerUser {
			return httpx.Conflict("每个账号最多配置 3 个 Webhook 地址，请先删除不用的")
		}
		x, err = scanRow(tx.QueryRow(ctx, `INSERT INTO buyer_webhooks (id, user_id, url, events, remark, secret_salt, secret_tail)
			VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+cols, ids.New(), uid, u, events, remark, salt, crypto.Tail(secret, 4)))
		if err != nil {
			return err
		}
		return writeAudit(ctx, tx, "webhook.create", x, nil)
	})
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, createdDTO{DTO: toDTO(x), Secret: secret})
	return nil
}

func writeAudit(ctx context.Context, tx pgx.Tx, action string, x *row, before any) error {
	return audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "buyer_webhook", ObjectID: ids.Format(KindWebhook, x.ID), Before: before,
		After: map[string]any{"url": x.URL, "events": x.Events, "enabled": x.Enabled, "secret_tail": x.SecretTail}})
}

func (s *service) patch(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", KindWebhook)
	if err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := httpx.ReadJSON(w, r, &raw, 8<<10); err != nil {
		return err
	}
	ctx := r.Context()
	var out *row
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		x, err := get(ctx, tx, uid, id, true)
		if err != nil {
			return err
		}
		before := map[string]any{"url": x.URL, "events": x.Events, "enabled": x.Enabled}
		n := *x
		for k, v := range raw {
			switch k {
			case "url":
				var sv string
				if err := json.Unmarshal(v, &sv); err != nil {
					return httpx.BadRequest("url 必须是字符串")
				}
				if n.URL, err = ValidateURL(sv, isDev(s.d)); err != nil {
					return httpx.BadRequest(err.Error())
				}
			case "events":
				var ev []string
				if err := json.Unmarshal(v, &ev); err != nil {
					return httpx.BadRequest("events 必须是事件码数组")
				}
				if n.Events, err = normalizeEvents(ev); err != nil {
					return err
				}
			case "enabled":
				if err := json.Unmarshal(v, &n.Enabled); err != nil {
					return httpx.BadRequest("enabled 必须是布尔值")
				}
			case "remark":
				var sv *string
				if err := json.Unmarshal(v, &sv); err != nil {
					return httpx.BadRequest("remark 必须是字符串或 null")
				}
				if n.Remark, err = validRemark(sv); err != nil {
					return err
				}
			default:
				return httpx.BadRequest("不支持修改字段 " + k)
			}
		}
		out, err = scanRow(tx.QueryRow(ctx, `UPDATE buyer_webhooks SET url = $2, events = $3, enabled = $4, remark = $5, updated_at = now()
			WHERE id = $1 RETURNING `+cols, id, n.URL, n.Events, n.Enabled, n.Remark))
		if err != nil {
			return err
		}
		return writeAudit(ctx, tx, "webhook.update", out, before)
	})
	if err != nil {
		return err
	}
	dto, err := s.enrich(ctx, out)
	if err != nil {
		return err
	}
	httpx.OK(w, dto)
	return nil
}

func (s *service) rotate(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", KindWebhook)
	if err != nil {
		return err
	}
	salt, err := newSalt()
	if err != nil {
		return err
	}
	secret, err := secretFunc(s.d.Hasher)(salt)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var out *row
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		x, err := get(ctx, tx, uid, id, true)
		if err != nil {
			return err
		}
		out, err = scanRow(tx.QueryRow(ctx, `UPDATE buyer_webhooks SET secret_salt = $2, secret_tail = $3, updated_at = now()
			WHERE id = $1 RETURNING `+cols, id, salt, crypto.Tail(secret, 4)))
		if err != nil {
			return err
		}
		return writeAudit(ctx, tx, "webhook.rotate_secret", out, map[string]any{"secret_tail": x.SecretTail})
	})
	if err != nil {
		return err
	}
	httpx.OK(w, createdDTO{DTO: toDTO(out), Secret: secret})
	return nil
}

func (s *service) remove(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", KindWebhook)
	if err != nil {
		return err
	}
	ctx := r.Context()
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		x, err := get(ctx, tx, uid, id, true)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE buyer_webhooks SET deleted_at = now(), enabled = false, updated_at = now() WHERE id = $1`, id); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "webhook.delete", ObjectType: "buyer_webhook", ObjectID: ids.Format(KindWebhook, x.ID),
			Before: map[string]any{"url": x.URL, "events": x.Events}})
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// test 发一条测试事件（不需订阅、停用的地址也能测）。同一地址 10 秒内只能发一次（按秒级时间做幂等键）。
func (s *service) test(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", KindWebhook)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var did int64
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		if _, err := get(ctx, tx, uid, id, true); err != nil {
			return err
		}
		var recent bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM webhook_deliveries WHERE webhook_id = $1 AND is_test
			AND created_at > now() - interval '10 seconds')`, id).Scan(&recent); err != nil {
			return err
		}
		if recent {
			return httpx.E(httpx.CodeTooManyRequests, "测试太频繁，请 10 秒后再试")
		}
		key := "test:" + time.Now().UTC().Format(time.RFC3339Nano)
		did, err = insertDelivery(ctx, tx, id, uid, EventTest, key, map[string]any{
			"message": "这是一条来自 SpeedToken 的测试事件，用来确认地址可达、签名校验正确。"}, true)
		return err
	})
	if err != nil {
		return err
	}
	d, err := scanDelivery(s.d.DB.QueryRow(ctx, `SELECT `+deliveryCols+` FROM webhook_deliveries WHERE id = $1`, did))
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusAccepted, d)
	return nil
}

func (s *service) deliveries(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", KindWebhook)
	if err != nil {
		return err
	}
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var owner int64
	if err := s.d.DB.QueryRow(ctx, `SELECT user_id FROM buyer_webhooks WHERE id = $1 AND user_id = $2`, id, uid).Scan(&owner); err != nil {
		if db.IsNoRows(err) {
			return errNotFound
		}
		return err
	}
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*) FROM webhook_deliveries WHERE webhook_id = $1`, id).Scan(&total); err != nil {
		return err
	}
	rows, err := s.d.DB.Query(ctx, `SELECT `+deliveryCols+` FROM webhook_deliveries WHERE webhook_id = $1
		ORDER BY created_at DESC, id DESC LIMIT $2 OFFSET $3`, id, p.PageSize, p.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []DeliveryDTO
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return err
		}
		items = append(items, d)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, p))
	return nil
}

// redeliver 把一条失败（或跳过）的投递重新放回队列（attempts 清零）。
func (s *service) redeliver(w http.ResponseWriter, r *http.Request) error {
	uid, err := userID(r)
	if err != nil {
		return err
	}
	did, err := httpx.PathID(r, "id", KindDelivery)
	if err != nil {
		return err
	}
	ctx := r.Context()
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		var st int16
		var hookDeleted bool
		err := tx.QueryRow(ctx, `SELECT d.status, w.deleted_at IS NOT NULL FROM webhook_deliveries d JOIN buyer_webhooks w ON w.id = d.webhook_id
			WHERE d.id = $1 AND d.user_id = $2 FOR UPDATE OF d`, did, uid).Scan(&st, &hookDeleted)
		if db.IsNoRows(err) {
			return httpx.NotFound("投递记录不存在")
		}
		if err != nil {
			return err
		}
		if hookDeleted {
			return httpx.Conflict("这个 Webhook 已删除")
		}
		if st != DeliveryFailed && st != DeliverySkipped {
			return httpx.Conflict("只有失败或跳过的投递可以重新投递")
		}
		if _, err := tx.Exec(ctx, `UPDATE webhook_deliveries SET status = 1, attempts = 0, last_error = NULL WHERE id = $1`, did); err != nil {
			return err
		}
		// 失败的投递：把原 outbox 任务置回待执行（同对象较早的失败任务会挡住新版本，不能另入队）；
		// 跳过的投递：原任务已成功结束，另入队一个新版本
		obj := ids.Format(KindDelivery, did)
		var taskID int64
		var taskStatus int16
		err = tx.QueryRow(ctx, `SELECT id, status FROM engine_sync_tasks WHERE kind = $1 AND object_id = $2
			ORDER BY object_version DESC LIMIT 1`, TaskDeliver, obj).Scan(&taskID, &taskStatus)
		if err != nil && !db.IsNoRows(err) {
			return err
		}
		if err == nil && (taskStatus == enum.SyncFailed || taskStatus == enum.SyncAbandoned) {
			return outbox.Retry(ctx, tx, taskID)
		}
		_, err = outbox.Enqueue(ctx, tx, outbox.Task{Kind: TaskDeliver, ObjectID: obj, ObjectVersion: time.Now().UnixMilli()})
		return err
	})
	if err != nil {
		return err
	}
	d, err := scanDelivery(s.d.DB.QueryRow(ctx, `SELECT `+deliveryCols+` FROM webhook_deliveries WHERE id = $1`, did))
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusAccepted, d)
	return nil
}
