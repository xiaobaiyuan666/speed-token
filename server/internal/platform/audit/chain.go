package audit

// 审计哈希链与每日根哈希（迁移 20261121000401_audit_hash_chain.sql）。
//
// 上链（Seal）：在全局 advisory 事务锁下，按 (created_at, id) 取已提交、未上链的行，依次分配 chain_seq（连续递增）、
// sealed_at（同一批相同），hash = hex(sha256(Canonical(row) ‖ prev_hash))。审计写入（Write）本身不变、不抢全局锁：
// 业务事务里先锁业务行再等全局锁、另一事务反过来，会互相死锁；长事务也会拖住全部审计写。链序因此是「上链顺序」，
// 同一锁下串行，没有分叉；行在提交后最多一个任务周期（10 秒）内上链。
//
// 每日根（ComputeRoots）：北京时间每天一行，root_hash = 截至当天结束（按 sealed_at）最后一条的 hash；当天没有新行沿用上一天。
// 链是累积的，某天的根就是对此前全部历史的承诺：改任何一行（哪怕把后面的 hash 全部重算）都对不上已写进对象存储（生产 WORM）的根。
//
// 校验（Verify）：重算区间内每一行的 hash，检查 chain_seq 连续（删行）、prev_hash 衔接、内容哈希（改行），
// 再把每天重算出的根与 audit_chain_roots、对象存储里的根文件比对（整段重算）。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/storage"
)

// GenesisHash 是链上第一条的 prev_hash。
var GenesisHash = strings.Repeat("0", 64)

// chainLockKey 是上链与算根共用的 advisory 锁（任意固定值）。
const chainLockKey int64 = 0x5354_4155_4449_5431 // "STAUDIT1"

// RootMargin 是当天结束后多久才算当天的根。
const RootMargin = 5 * time.Minute

// SealBatch 是每轮上链的最大行数。
const SealBatch = 5000

// ChainRow 是参与哈希的一行（全部取库里的规范文本：jsonb::text、host(ip)，时间取微秒）。
type ChainRow struct {
	ChainSeq        int64
	ID              int64
	ActorType       int16
	ActorID         *int64
	Action          string
	ObjectType      string
	ObjectID        string
	Before          *string
	After           *string
	IP              *string
	UserAgent       *string
	RequestID       *string
	CreatedAt       time.Time
	AutoRule        *string
	AutoRuleVersion *int32
	AutoBasis       *string
	SealedAt        time.Time
	PrevHash        string // 库里存的（校验时用）
	Hash            string // 库里存的（校验时用）
}

// chainCols 与 scanChainRow 对应。
const chainCols = `chain_seq, id, actor_type, actor_id, action, object_type, object_id, before::text, after::text, host(ip), user_agent, request_id,
	created_at, auto_rule, auto_rule_version, auto_basis::text, sealed_at, prev_hash, hash`

func scanChainRow(row pgx.Row) (ChainRow, error) {
	var x ChainRow
	var seq *int64
	var sealed *time.Time
	var prev, h *string
	err := row.Scan(&seq, &x.ID, &x.ActorType, &x.ActorID, &x.Action, &x.ObjectType, &x.ObjectID, &x.Before, &x.After, &x.IP, &x.UserAgent,
		&x.RequestID, &x.CreatedAt, &x.AutoRule, &x.AutoRuleVersion, &x.AutoBasis, &sealed, &prev, &h)
	if seq != nil {
		x.ChainSeq = *seq
	}
	if sealed != nil {
		x.SealedAt = *sealed
	}
	if prev != nil {
		x.PrevHash = *prev
	}
	if h != nil {
		x.Hash = *h
	}
	return x, err
}

// Canonical 是一行的规范串：版本行 + 每个字段「长度:值\n」（空值写 "~\n"），字段顺序固定，长度前缀杜绝拼接歧义。
func (x ChainRow) Canonical() []byte {
	var b bytes.Buffer
	b.WriteString("st-audit-chain-v1\n")
	put := func(s string) {
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
		b.WriteByte('\n')
	}
	putP := func(s *string) {
		if s == nil {
			b.WriteString("~\n")
			return
		}
		put(*s)
	}
	putI := func(v int64) { put(strconv.FormatInt(v, 10)) }
	put(strconv.FormatInt(x.ChainSeq, 10))
	putI(x.ID)
	putI(int64(x.ActorType))
	if x.ActorID == nil {
		b.WriteString("~\n")
	} else {
		putI(*x.ActorID)
	}
	put(x.Action)
	put(x.ObjectType)
	put(x.ObjectID)
	putP(x.Before)
	putP(x.After)
	putP(x.IP)
	putP(x.UserAgent)
	putP(x.RequestID)
	putI(x.CreatedAt.UnixMicro())
	putP(x.AutoRule)
	if x.AutoRuleVersion == nil {
		b.WriteString("~\n")
	} else {
		putI(int64(*x.AutoRuleVersion))
	}
	putP(x.AutoBasis)
	putI(x.SealedAt.UnixMicro())
	return b.Bytes()
}

// HashRow 计算 hash = hex(sha256(Canonical ‖ prev))。
func HashRow(x ChainRow, prev string) string {
	h := sha256.New()
	h.Write(x.Canonical())
	h.Write([]byte(prev))
	return hex.EncodeToString(h.Sum(nil))
}

// chainHead 返回链尾的 chain_seq 与 hash（空链返回 0、GenesisHash）。
func chainHead(ctx context.Context, q db.Querier) (int64, string, error) {
	var seq int64
	var h string
	err := q.QueryRow(ctx, `SELECT chain_seq, hash FROM audit_logs WHERE chain_seq IS NOT NULL ORDER BY chain_seq DESC LIMIT 1`).Scan(&seq, &h)
	if db.IsNoRows(err) {
		return 0, GenesisHash, nil
	}
	return seq, h, err
}

// Seal 把已提交、未上链的审计行接到链尾（每次最多 SealBatch 行），返回本次上链行数。now 写 sealed_at。
func Seal(ctx context.Context, pool *pgxpool.Pool, now time.Time) (int, error) {
	n := 0
	err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		n = 0
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, chainLockKey); err != nil {
			return err
		}
		seq, prev, err := chainHead(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+chainCols+` FROM audit_logs WHERE hash IS NULL ORDER BY created_at, id LIMIT $1`, SealBatch)
		if err != nil {
			return err
		}
		list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ChainRow, error) { return scanChainRow(r) })
		if err != nil {
			return err
		}
		if len(list) == 0 {
			return nil
		}
		// 与库里 timestamptz 的微秒精度一致，避免重算时差纳秒
		sealed := now.UTC().Truncate(time.Microsecond)
		idv := make([]int64, len(list))
		seqv := make([]int64, len(list))
		prevv := make([]string, len(list))
		hashv := make([]string, len(list))
		for i := range list {
			seq++
			list[i].ChainSeq, list[i].SealedAt = seq, sealed
			h := HashRow(list[i], prev)
			idv[i], seqv[i], prevv[i], hashv[i] = list[i].ID, seq, prev, h
			prev = h
		}
		if _, err := tx.Exec(ctx, `UPDATE audit_logs a SET chain_seq = v.seq, sealed_at = $5, prev_hash = v.prev, hash = v.hash
			FROM unnest($1::bigint[], $2::bigint[], $3::text[], $4::text[]) AS v(id, seq, prev, hash) WHERE a.id = v.id`,
			idv, seqv, prevv, hashv, sealed); err != nil {
			return err
		}
		n = len(list)
		return nil
	})
	return n, err
}

// DayStart 返回北京日期 d（YYYY-MM-DD）零点。
func DayStart(d string) (time.Time, error) {
	return time.ParseInLocation(time.DateOnly, d, clock.Shanghai)
}

func dayOf(t time.Time) string { return t.In(clock.Shanghai).Format(time.DateOnly) }

func nextDay(d string) string {
	t, _ := DayStart(d)
	return t.AddDate(0, 0, 1).Format(time.DateOnly)
}

// Root 是一天的根哈希。
type Root struct {
	Day           string     `json:"day"`
	FirstSeq      *int64     `json:"first_seq"`
	LastSeq       int64      `json:"last_seq"`
	RowCount      int        `json:"row_count"`
	RootHash      string     `json:"root_hash"`
	ComputedAt    time.Time  `json:"computed_at"`
	StorageKey    *string    `json:"storage_key"`
	StorageSHA256 *string    `json:"storage_sha256"`
	StoredAt      *time.Time `json:"stored_at"`
}

const rootCols = `to_char(day, 'YYYY-MM-DD'), first_seq, last_seq, row_count, root_hash, computed_at, storage_key, storage_sha256, stored_at`

func scanRoot(row pgx.Row) (Root, error) {
	var r Root
	err := row.Scan(&r.Day, &r.FirstSeq, &r.LastSeq, &r.RowCount, &r.RootHash, &r.ComputedAt, &r.StorageKey, &r.StorageSHA256, &r.StoredAt)
	return r, err
}

// ComputeRoots 为已结束（北京时间）、还没有根的日子补算根哈希，返回新增天数。
// 起点是表里最后一天的次日；表为空时从第一条上链行的日期开始（链为空则不算）。
// 调用前应先 Seal：任务里两者在同一个函数里串行，且 now 之前上链的行 sealed_at 都早于 now。
func ComputeRoots(ctx context.Context, pool *pgxpool.Pool, now time.Time) (int, error) {
	added := 0
	err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
		added = 0
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, chainLockKey); err != nil {
			return err
		}
		var last *string
		if err := tx.QueryRow(ctx, `SELECT to_char(max(day), 'YYYY-MM-DD') FROM audit_chain_roots`).Scan(&last); err != nil {
			return err
		}
		var day string
		if last != nil {
			day = nextDay(*last)
		} else {
			var first *time.Time
			if err := tx.QueryRow(ctx, `SELECT min(sealed_at) FROM audit_logs WHERE sealed_at IS NOT NULL`).Scan(&first); err != nil {
				return err
			}
			if first == nil {
				return nil
			}
			day = dayOf(*first)
		}
		// 留 5 分钟余量：当天结束 5 分钟后才算根（多副本时钟偏差下，迟到的上链行不会落进已算过根的日子）
		today := dayOf(now.Add(-RootMargin))
		for i := 0; day < today && i < 400; i++ {
			start, _ := DayStart(day)
			end := start.AddDate(0, 0, 1)
			var lastSeq int64
			var rootHash *string
			if err := tx.QueryRow(ctx, `SELECT chain_seq, hash FROM audit_logs WHERE chain_seq IS NOT NULL AND sealed_at < $1
				ORDER BY chain_seq DESC LIMIT 1`, end).Scan(&lastSeq, &rootHash); err != nil && !db.IsNoRows(err) {
				return err
			}
			root := GenesisHash
			if rootHash != nil {
				root = *rootHash
			}
			var firstSeq *int64
			var cnt int
			if err := tx.QueryRow(ctx, `SELECT min(chain_seq), count(*) FROM audit_logs WHERE sealed_at >= $1 AND sealed_at < $2`, start, end).
				Scan(&firstSeq, &cnt); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO audit_chain_roots (day, first_seq, last_seq, row_count, root_hash, computed_at)
				VALUES ($1::date, $2, $3, $4, $5, $6) ON CONFLICT (day) DO NOTHING`, day, firstSeq, lastSeq, cnt, root, now); err != nil {
				return err
			}
			added++
			day = nextDay(day)
		}
		return nil
	})
	return added, err
}

// RootKey 是根文件在对象存储里的键。
func RootKey(day string) string {
	return "audit/roots/" + day[:4] + "/" + day[5:7] + "/" + day + ".json"
}

// rootDoc 是写进对象存储的根文件内容。
type rootDoc struct {
	Schema     string    `json:"schema"`
	Day        string    `json:"day"`
	Timezone   string    `json:"timezone"`
	FirstSeq   *int64    `json:"first_seq"`
	LastSeq    int64     `json:"last_seq"`
	RowCount   int       `json:"row_count"`
	RootHash   string    `json:"root_hash"`
	ComputedAt time.Time `json:"computed_at"`
}

func rootJSON(r Root) []byte {
	b, _ := json.MarshalIndent(rootDoc{Schema: "st-audit-root-v1", Day: r.Day, Timezone: "Asia/Shanghai", FirstSeq: r.FirstSeq,
		LastSeq: r.LastSeq, RowCount: r.RowCount, RootHash: r.RootHash, ComputedAt: r.ComputedAt.UTC()}, "", "  ")
	return append(b, '\n')
}

// PublishRoots 把还没写入对象存储的根写进去（每次最多 60 天），返回写入天数。store 为 nil 时不做（生产 worker 没有对象存储，由 probe 写）。
// store 由调用方传 Deps.AuditStorage（生产设 ST_AUDIT_ROOT_BUCKET 时是单独的 WORM 桶，未设时同主存储）。
func PublishRoots(ctx context.Context, pool *pgxpool.Pool, store storage.Store, now time.Time) (int, error) {
	if store == nil {
		return 0, nil
	}
	rows, err := pool.Query(ctx, `SELECT `+rootCols+` FROM audit_chain_roots WHERE storage_key IS NULL ORDER BY day LIMIT 60`)
	if err != nil {
		return 0, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Root, error) { return scanRoot(r) })
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range list {
		key := RootKey(r.Day)
		body := rootJSON(r)
		obj, err := store.Put(ctx, key, bytes.NewReader(body), 1<<16)
		if err != nil {
			// WORM 桶里已有的对象不能覆盖。上一轮写成功、回填库失败时，这一轮 Put 会被拒；
			// 读回已有对象，内容与本次完全一致就照常回填（内容不同说明库里的根被改过或配错桶，照旧报错）。
			sum, ok := sameStoredRoot(ctx, store, key, body)
			if !ok {
				return n, fmt.Errorf("audit: 写入根文件 %s 失败: %w", key, err)
			}
			obj = storage.Object{Key: key, Size: int64(len(body)), SHA256: sum}
		}
		if _, err := pool.Exec(ctx, `UPDATE audit_chain_roots SET storage_key = $2, storage_sha256 = $3, stored_at = $4
			WHERE day = $1::date AND storage_key IS NULL`, r.Day, key, obj.SHA256, now); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// sameStoredRoot 读回 key 处已有的根文件，与 want 逐字节相同时返回其 sha256。
func sameStoredRoot(ctx context.Context, store storage.Store, key string, want []byte) (string, bool) {
	rc, err := store.Open(ctx, key)
	if err != nil {
		return "", false
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, 1<<16+1))
	if err != nil || !bytes.Equal(b, want) {
		return "", false
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), true
}

// ListRoots 返回 [from, to] 的根（按日期升序）。
func ListRoots(ctx context.Context, q db.Querier, from, to string) ([]Root, error) {
	rows, err := q.Query(ctx, `SELECT `+rootCols+` FROM audit_chain_roots WHERE day >= $1::date AND day <= $2::date ORDER BY day`, from, to)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Root, error) { return scanRoot(r) })
}

// ChainStatus 是链的概况。
type ChainStatus struct {
	SealedRows   int64      `json:"sealed_rows"`
	UnsealedRows int64      `json:"unsealed_rows"`
	LastSeq      int64      `json:"last_seq"`
	LastHash     string     `json:"last_hash"`
	LastSealedAt *time.Time `json:"last_sealed_at"`
	OldestUnseal *time.Time `json:"oldest_unsealed_created_at"`
	RootsPending int64      `json:"roots_unpublished"` // 尚未写入对象存储的天数
	LastRootDay  *string    `json:"last_root_day"`
}

// Status 返回链的概况。
func Status(ctx context.Context, q db.Querier) (ChainStatus, error) {
	var s ChainStatus
	if err := q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE hash IS NOT NULL), count(*) FILTER (WHERE hash IS NULL),
		max(sealed_at), min(created_at) FILTER (WHERE hash IS NULL) FROM audit_logs`).Scan(&s.SealedRows, &s.UnsealedRows, &s.LastSealedAt, &s.OldestUnseal); err != nil {
		return s, err
	}
	var err error
	if s.LastSeq, s.LastHash, err = chainHead(ctx, q); err != nil {
		return s, err
	}
	err = q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE storage_key IS NULL), to_char(max(day), 'YYYY-MM-DD') FROM audit_chain_roots`).
		Scan(&s.RootsPending, &s.LastRootDay)
	return s, err
}

// Break 是一处校验不通过。
type Break struct {
	ChainSeq int64  `json:"chain_seq"`
	AuditID  int64  `json:"-"`
	Kind     string `json:"kind"` // hash_mismatch 内容被改 | prev_mismatch 前后衔接断开 | gap 序号不连续（有行被删）
	Detail   string `json:"detail"`
}

// DayCheck 是一天的根比对结果。
type DayCheck struct {
	Day            string  `json:"day"`
	RowCount       int     `json:"row_count"` // 重算时当天上链行数
	LastSeq        int64   `json:"last_seq"`
	Recomputed     string  `json:"recomputed_root"`
	Stored         *string `json:"stored_root"` // audit_chain_roots；nil = 还没算（当天未结束或任务未跑）
	StoredMatch    *bool   `json:"stored_match"`
	Storage        string  `json:"storage"` // ok | mismatch | missing（对象不存在）| not_published | unavailable（本进程没有对象存储）| not_computed
	StorageDetail  string  `json:"storage_detail,omitempty"`
	OK             bool    `json:"ok"`
	StoredRowCount *int    `json:"stored_row_count"`
}

// VerifyResult 是区间校验结果。
type VerifyResult struct {
	From        string     `json:"from"`
	To          string     `json:"to"`
	OK          bool       `json:"ok"`
	RowsChecked int64      `json:"rows_checked"`
	AnchorSeq   int64      `json:"anchor_seq"` // 区间前一条（0 = 从链首开始）
	FirstSeq    *int64     `json:"first_seq"`
	LastSeq     *int64     `json:"last_seq"`
	Unsealed    int64      `json:"unsealed_in_range"` // 区间内创建、尚未上链的行（不算失败）
	Breaks      []Break    `json:"breaks"`
	Truncated   bool       `json:"breaks_truncated"`
	Days        []DayCheck `json:"days"`
	CheckedAt   time.Time  `json:"checked_at"`
}

// MaxVerifyDays 是一次校验的最长天数。
const MaxVerifyDays = 92

const maxBreaks = 50

// Verify 校验北京日期 [from, to] 内上链的全部行与每天的根。store 为 nil 时不比对对象存储（storage=unavailable）。
func Verify(ctx context.Context, pool *pgxpool.Pool, store storage.Store, from, to string, now time.Time) (VerifyResult, error) {
	res := VerifyResult{From: from, To: to, Breaks: []Break{}, Days: []DayCheck{}, CheckedAt: now}
	start, err := DayStart(from)
	if err != nil {
		return res, errors.New("from 必须是 YYYY-MM-DD")
	}
	toStart, err := DayStart(to)
	if err != nil {
		return res, errors.New("to 必须是 YYYY-MM-DD")
	}
	if toStart.Before(start) {
		return res, errors.New("to 不能早于 from")
	}
	if toStart.Sub(start) >= MaxVerifyDays*24*time.Hour {
		return res, fmt.Errorf("一次最多校验 %d 天", MaxVerifyDays)
	}
	end := toStart.AddDate(0, 0, 1)

	// 用同一个只读快照，避免校验途中上链的新行造成假阳性
	err = db.InTxOpts(ctx, pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		res.Breaks, res.Days, res.RowsChecked, res.Truncated, res.FirstSeq, res.LastSeq = []Break{}, []DayCheck{}, 0, false, nil, nil
		// 锚点：区间第一条之前的那一行（按 chain_seq）
		var firstSeq *int64
		if err := tx.QueryRow(ctx, `SELECT min(chain_seq) FROM audit_logs WHERE sealed_at >= $1 AND sealed_at < $2`, start, end).Scan(&firstSeq); err != nil {
			return err
		}
		if firstSeq == nil {
			// 区间内没有上链行：锚点取区间开始前的链尾
			if err := tx.QueryRow(ctx, `SELECT COALESCE(max(chain_seq), 0) FROM audit_logs WHERE chain_seq IS NOT NULL AND sealed_at < $1`, start).Scan(&res.AnchorSeq); err != nil {
				return err
			}
		} else {
			res.AnchorSeq = *firstSeq - 1
		}
		prev := GenesisHash
		if res.AnchorSeq > 0 {
			if err := tx.QueryRow(ctx, `SELECT hash FROM audit_logs WHERE chain_seq = $1`, res.AnchorSeq).Scan(&prev); err != nil {
				if db.IsNoRows(err) {
					res.Breaks = append(res.Breaks, Break{ChainSeq: res.AnchorSeq, Kind: "gap", Detail: "区间前一条不存在（序号缺失，可能被删除）"})
				} else {
					return err
				}
			}
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE hash IS NULL AND created_at >= $1 AND created_at < $2`, start, end).Scan(&res.Unsealed); err != nil {
			return err
		}
		roots, err := ListRoots(ctx, tx, from, to)
		if err != nil {
			return err
		}
		rootBy := map[string]Root{}
		for _, r := range roots {
			rootBy[r.Day] = r
		}

		addBreak := func(b Break) {
			if len(res.Breaks) >= maxBreaks {
				res.Truncated = true
				return
			}
			res.Breaks = append(res.Breaks, b)
		}
		rows, err := tx.Query(ctx, `SELECT `+chainCols+` FROM audit_logs WHERE chain_seq > $1 AND sealed_at < $2 ORDER BY chain_seq`, res.AnchorSeq, end)
		if err != nil {
			return err
		}
		defer rows.Close()
		expectSeq := res.AnchorSeq + 1
		storedPrev := prev // 上一行库里存的 hash
		recomputed := prev // 按重算链推进的 hash
		day := from
		dayEnd := start.AddDate(0, 0, 1)
		dayRows := 0
		var lastSeq int64 = res.AnchorSeq
		closeDay := func() {
			res.Days = append(res.Days, DayCheck{Day: day, RowCount: dayRows, LastSeq: lastSeq, Recomputed: recomputed})
			day, dayEnd, dayRows = nextDay(day), dayEnd.AddDate(0, 0, 1), 0
		}
		for rows.Next() {
			x, err := scanChainRow(rows)
			if err != nil {
				return err
			}
			for !x.SealedAt.Before(dayEnd) && day <= to {
				closeDay()
			}
			if x.ChainSeq != expectSeq {
				addBreak(Break{ChainSeq: x.ChainSeq, AuditID: x.ID, Kind: "gap", Detail: fmt.Sprintf("应为第 %d 条，实际是第 %d 条：中间 %d 条缺失（可能被删除）", expectSeq, x.ChainSeq, x.ChainSeq-expectSeq)})
			}
			if x.PrevHash != storedPrev {
				addBreak(Break{ChainSeq: x.ChainSeq, AuditID: x.ID, Kind: "prev_mismatch", Detail: "prev_hash 与上一条的 hash 不一致（链被截断或重写）"})
			}
			h := HashRow(x, x.PrevHash)
			if h != x.Hash {
				addBreak(Break{ChainSeq: x.ChainSeq, AuditID: x.ID, Kind: "hash_mismatch", Detail: "按内容重算的 hash 与库里不一致（这一行内容被改过）"})
			}
			recomputed = HashRow(x, recomputed)
			storedPrev, expectSeq, lastSeq = x.Hash, x.ChainSeq+1, x.ChainSeq
			dayRows++
			res.RowsChecked++
			if res.FirstSeq == nil {
				v := x.ChainSeq
				res.FirstSeq = &v
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for day <= to {
			closeDay()
		}
		if res.FirstSeq != nil {
			v := lastSeq
			res.LastSeq = &v
		}
		for i := range res.Days {
			dc := &res.Days[i]
			r, ok := rootBy[dc.Day]
			if !ok {
				dc.Storage = "not_computed"
				dc.OK = len(res.Breaks) == 0 // 根还没算（当天未结束）：只看行级校验
				continue
			}
			match := r.RootHash == dc.Recomputed && r.LastSeq == dc.LastSeq
			dc.Stored, dc.StoredMatch, dc.StoredRowCount = &r.RootHash, &match, &r.RowCount
			dc.Storage, dc.StorageDetail = checkStoredRoot(ctx, store, r)
			dc.OK = match && (dc.Storage == "ok" || dc.Storage == "unavailable" || dc.Storage == "not_published")
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	res.OK = len(res.Breaks) == 0
	for _, d := range res.Days {
		if !d.OK {
			res.OK = false
		}
	}
	return res, nil
}

func checkStoredRoot(ctx context.Context, store storage.Store, r Root) (string, string) {
	if r.StorageKey == nil {
		return "not_published", "根哈希尚未写入对象存储"
	}
	if store == nil {
		return "unavailable", "本进程没有对象存储，未比对根文件"
	}
	rc, err := store.Open(ctx, *r.StorageKey)
	if errors.Is(err, storage.ErrNotFound) {
		return "missing", "对象存储里找不到根文件"
	}
	if err != nil {
		return "unavailable", "读取根文件失败"
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, 1<<16))
	if err != nil {
		return "unavailable", "读取根文件失败"
	}
	var doc rootDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		return "mismatch", "根文件不是合法 JSON"
	}
	if doc.RootHash != r.RootHash || doc.LastSeq != r.LastSeq || doc.Day != r.Day {
		return "mismatch", "根文件里的根哈希与库里不一致（库里的根被改过）"
	}
	if r.StorageSHA256 != nil {
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) != *r.StorageSHA256 {
			return "mismatch", "根文件的 sha256 与写入时记录的不一致"
		}
	}
	return "ok", ""
}
