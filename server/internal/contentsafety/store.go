package contentsafety

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/retention"
	"speedtoken/server/internal/platform/settings"
)

// Store 读写 content_hits。网关、管理端、清理任务共用。
type Store struct {
	db       *pgxpool.Pool
	settings *settings.Store
	now      func() time.Time
	watch    watchCache // 重点用户（近 N 天有命中）判定的进程内缓存，见 watch.go
}

// NewStore 构造 Store。st 可为 nil（读设置时用默认值）。
func NewStore(pool *pgxpool.Pool, st *settings.Store) *Store {
	return &Store{db: pool, settings: st, now: time.Now}
}

// ErrEscalation 是命中记录已写入、但重复命中升级失败（Record 返回时用 errors.Is 区分）：命中行已经提交，不会丢；
// 升级由下一次命中或 contentsafety.escalate_retry 任务补做。
var ErrEscalation = errors.New("contentsafety: 命中已记录，重复命中升级失败")

// Record 写一条命中记录，再做重复命中升级（escalate：同一用户窗口内命中达到上限生成 L3 风控事件）。
// 两步分开提交：命中行（6 个月留存、复核与重复计数的依据）先单独提交，升级出错（锁等待超时、通知失败等）也不会把它回滚掉；
// 升级在自己的事务里、按用户 advisory lock 串行，此时本条与之前并发的命中都已提交，计数不会漏。
// 网关在命中后的后台协程里调用（rejectionLog 同款：有界并发、超时、写不进去丢弃并计指标），不阻塞买家响应。
// h.ID 为 0 时生成；返回后 h.ID、h.CreatedAt、h.BodyPurgeAt 已填好。
func (s *Store) Record(ctx context.Context, h *Hit) error {
	if err := Insert(ctx, s.db, h, s.now()); err != nil {
		return err
	}
	s.watch.markHit(h.UserID, s.now())
	if err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error { return s.escalate(ctx, tx, h) }); err != nil {
		return errors.Join(ErrEscalation, err)
	}
	return nil
}

// RetryEscalations 给近 1 小时内有命中、最新一条还没挂风控事件的用户重做一次升级（升级失败的补做；没到次数的照旧什么也不做）。
// escalate 幂等：已有待处理事件时复用，Key 已停用不重复记动作、不重复发信。返回重做的用户数。
func (s *Store) RetryEscalations(ctx context.Context) (int, error) {
	rows, err := s.db.Query(ctx, `SELECT DISTINCT ON (user_id) id, user_id, COALESCE(api_key_id, 0), created_at FROM content_hits
		WHERE created_at > $1 ORDER BY user_id, created_at DESC, id DESC`, s.now().Add(-time.Hour))
	if err != nil {
		return 0, err
	}
	var todo []*Hit
	for rows.Next() {
		h := &Hit{}
		if err := rows.Scan(&h.ID, &h.UserID, &h.APIKeyID, &h.CreatedAt); err != nil {
			rows.Close()
			return 0, err
		}
		todo = append(todo, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, h := range todo {
		var pending bool
		if err := s.db.QueryRow(ctx, `SELECT risk_event_id IS NULL FROM content_hits WHERE id = $1`, h.ID).Scan(&pending); err != nil || !pending {
			continue
		}
		if err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error { return s.escalate(ctx, tx, h) }); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// Insert 写一行 content_hits（不做升级；Record 之外只有测试与工具直接用）。now 用于 CreatedAt 为零值时。
func Insert(ctx context.Context, q db.Querier, h *Hit, now time.Time) error {
	if h.UserID == 0 || h.RequestID == "" || h.ModelCode == "" || h.Action == 0 || h.Stage == 0 {
		return errors.New("contentsafety: 命中记录缺少用户、请求 ID、模型、阶段或处置")
	}
	if h.Direction != DirectionInput && h.Direction != DirectionOutput {
		return errors.New("contentsafety: 命中方向只能是输入或输出")
	}
	if h.ID == 0 {
		h.ID = ids.New()
	}
	if h.CreatedAt.IsZero() {
		h.CreatedAt = now
	}
	h.CreatedAt = h.CreatedAt.UTC()
	if h.BodyPurgeAt.IsZero() {
		h.BodyPurgeAt = retention.ContentHitBodyPurgeAt(h.CreatedAt)
	}
	if h.Status == 0 {
		h.Status = StatusPending
	}
	if h.Provider == "" {
		h.Provider = "unknown"
	}
	labels := h.Labels
	if labels == nil {
		labels = []string{}
	}
	lb, err := json.Marshal(labels)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO content_hits (id, request_id, call_id, user_id, api_key_id, project_id, model_code, listing_id, seller_id,
			call_type, is_stream, direction, stage, provider, provider_request_id, suggestion, labels, risk_level, body_enc, body_chars,
			body_truncated, action, client_ip, created_at, body_purge_at, status)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23::inet,$24,$25,$26)`,
		h.ID, h.RequestID, nullText(h.CallID), h.UserID, nonZero(h.APIKeyID), nonZero(h.ProjectID), truncate(h.ModelCode, 200),
		nonZero(h.ListingID), nonZero(h.SellerID), h.CallType, h.IsStream, h.Direction, h.Stage, truncate(h.Provider, 32),
		nullText(truncate(h.ProviderRequestID, 128)), h.Suggestion, lb, nullText(h.RiskLevel), h.BodyEnc, h.BodyChars,
		h.BodyTruncated, h.Action, nullText(h.ClientIP), h.CreatedAt, h.BodyPurgeAt.UTC(), h.Status)
	return err
}

func nonZero(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func nullText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// ---- 正文加解密 ----

// Body 是留存的正文（JSON 后整体加密）：本次请求送检的输入文本，以及截至命中的输出（输入命中时为空）。
type Body struct {
	Input  string `json:"input"`
	Output string `json:"output,omitempty"`
}

// BodyAAD 返回正文密文绑定的 AAD（"content_hit:csh_…"）：密文只能在这一行解开。
func BodyAAD(hitID int64) string { return "content_hit:" + ids.Format(ids.ContentHit, hitID) }

// SealBody 把正文截断到 maxBytes（JSON 前的 UTF-8 字节；<= 0 时按 64KB）后用 crypto.PurposeContentHit 加密，
// 返回 Sealed.Pack() 的结果（写 content_hits.body_enc）、截断前的字数、是否截断。
// 截断规则：输出保留最后的部分（命中处在末尾），先给输出一半额度，余下给输入（保留最新的部分），输入用不完的再还给输出。
// 明文 JSON 用完即清零；调用方传进来的字符串由 GC 回收，不要另外保存或打日志。
func SealBody(ctx context.Context, enc crypto.Encrypter, hitID int64, b Body, maxBytes int) (packed []byte, chars int, truncated bool, err error) {
	if enc == nil {
		return nil, 0, false, errors.New("contentsafety: 没有 Encrypter，不能留存正文")
	}
	if maxBytes <= 0 {
		maxBytes = 64 << 10
	}
	chars = utf8.RuneCountInString(b.Input) + utf8.RuneCountInString(b.Output)
	if len(b.Input)+len(b.Output) > maxBytes {
		truncated = true
		outBudget := min(len(b.Output), maxBytes/2)
		inBudget := min(len(b.Input), maxBytes-outBudget)
		outBudget = min(len(b.Output), maxBytes-inBudget)
		b.Input, b.Output = tailBytes(b.Input, inBudget), tailBytes(b.Output, outBudget)
	}
	plain, err := json.Marshal(b)
	if err != nil {
		return nil, 0, false, err
	}
	defer crypto.Zero(plain)
	sealed, err := enc.SealFor(ctx, crypto.PurposeContentHit, plain, BodyAAD(hitID))
	if err != nil {
		return nil, 0, false, err
	}
	return sealed.Pack(), chars, truncated, nil
}

// OpenBody 解开 body_enc。只在两人审批通过的查看接口里调用（api 进程的 d.Opener 允许 content_hit 用途），
// 调用方必须在同一事务里写 kms.decrypt 审计；返回的明文不进日志、不进 audit_logs，响应头 Cache-Control: no-store。
func OpenBody(ctx context.Context, op crypto.PurposeOpener, hitID int64, packed []byte) (Body, error) {
	if op == nil {
		return Body{}, crypto.ErrDecryptNotPermitted
	}
	if len(packed) == 0 {
		return Body{}, ErrBodyPurged
	}
	sealed, err := crypto.Unpack(packed)
	if err != nil {
		return Body{}, err
	}
	plain, err := op.OpenFor(ctx, crypto.PurposeContentHit, sealed, BodyAAD(hitID))
	if err != nil {
		return Body{}, err
	}
	defer crypto.Zero(plain)
	var b Body
	if err := json.Unmarshal(plain, &b); err != nil {
		return Body{}, err
	}
	return b, nil
}

// ErrBodyPurged 表示正文已清除（满 6 个月）或没有留存。
var ErrBodyPurged = errors.New("contentsafety: 正文已清除或未留存")

// tailBytes 取 s 的最后不超过 n 个字节，不切断多字节字符。
func tailBytes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return strings.Clone(s[i:])
}
