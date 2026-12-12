package contentsafety

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/moderation/keyword"
)

// 平台敏感词库（第 16 条第一层；CONTRACT 12.5）：
//
//	GET   /api/admin/content-safety/words?q=&category=&enabled=&page=&page_size=
//	POST  /api/admin/content-safety/words            {word, category, note?}
//	PATCH /api/admin/content-safety/words/{id}       {category?, enabled?, note?}（不改词：改词 = 停用后新增）
//	POST  /api/admin/content-safety/words/import     {text, default_category}
//
// 词存规范化后的形式（keyword.Normalize）。每次写操作后 d.Keyword.Reload（本进程立即生效，其他 api 实例 ≤ 60 秒）。
// 词条是运营录入的规则，不是买家正文，可以写进审计；批量导入只记条数。

// importMaxLines 是单次批量导入的最多行数。
const importMaxLines = 5000

// WordItem 是词库一行。
type WordItem struct {
	ID            string    `json:"id"`
	Word          string    `json:"word"`
	Category      string    `json:"category"`
	CategoryLabel string    `json:"category_label"`
	Enabled       bool      `json:"enabled"`
	Note          string    `json:"note"`
	CreatedBy     string    `json:"created_by"` // 员工显示名；空 = 系统（开发种子）
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// WordBody 是新增词条。
type WordBody struct {
	Word     string `json:"word"`
	Category string `json:"category"`
	Note     string `json:"note,omitempty"`
}

// WordPatch 是修改词条。
type WordPatch struct {
	Category *string `json:"category,omitempty"`
	Enabled  *bool   `json:"enabled,omitempty"`
	Note     *string `json:"note,omitempty"`
}

// ImportBody 是批量导入。
type ImportBody struct {
	Text            string `json:"text"`
	DefaultCategory string `json:"default_category"`
}

// ImportResult 是批量导入结果。
type ImportResult struct {
	Added            int   `json:"added"`
	SkippedDuplicate int   `json:"skipped_duplicate"` // 词库里已有或本次重复（按规范化后的形式）
	BadLines         []int `json:"bad_lines"`         // 出错的行号（从 1 起：分类不认识、规范化后为空或超长）
}

var wordCols = `w.id, w.word, w.category, w.enabled, COALESCE(w.note, ''), ` + staffNameSQL("w.created_by") + `, w.created_at, w.updated_at`

func scanWord(row pgx.Row) (WordItem, error) {
	var it WordItem
	var id int64
	var by *string
	if err := row.Scan(&id, &it.Word, &it.Category, &it.Enabled, &it.Note, &by, &it.CreatedAt, &it.UpdatedAt); err != nil {
		return it, err
	}
	it.ID, it.CategoryLabel = ids.Encode(id), keyword.CategoryLabels[it.Category]
	if by != nil {
		it.CreatedBy = *by
	}
	return it, nil
}

func loadWord(ctx context.Context, q db.Querier, id int64) (WordItem, error) {
	it, err := scanWord(q.QueryRow(ctx, `SELECT `+wordCols+` FROM content_safety_words w WHERE w.id = $1`, id))
	if db.IsNoRows(err) {
		return it, httpx.NotFound("词条不存在")
	}
	return it, err
}

func wordID(r *http.Request) (int64, error) {
	id, err := ids.Decode(r.PathValue("id"))
	if err != nil {
		return 0, httpx.NotFound("词条不存在")
	}
	return id, nil
}

func cleanNote(s string) (string, error) {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > 200 {
		return "", httpx.BadRequest("备注不超过 200 字")
	}
	return s, nil
}

// reloadWords 让本进程的词库立即生效；失败只记日志（Checker 沿用上一版，10 秒后重试）。
func (h *handler) reloadWords(ctx context.Context) {
	if err := h.d.Keyword.Reload(ctx); err != nil && h.d.Log != nil {
		h.d.Log.Warn("contentsafety: 词库重新加载失败", "err", err)
	}
}

// GET /api/admin/content-safety/words
func (h *handler) listWords(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	f := &where{}
	if v := keyword.Normalize(q.Get("q")); v != "" {
		f.add("w.word LIKE '%' || ? || '%'", v)
	}
	if v := q.Get("category"); v != "" {
		if !keyword.ValidCategory(v) {
			return httpx.BadParam("category 取值不对")
		}
		f.add("w.category = ?", v)
	}
	switch q.Get("enabled") {
	case "":
	case "true", "1":
		f.conds = append(f.conds, "w.enabled")
	case "false", "0":
		f.conds = append(f.conds, "NOT w.enabled")
	default:
		return httpx.BadRequest("enabled 取 true 或 false")
	}
	ctx := r.Context()
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM content_safety_words w`+f.sql(), f.args...).Scan(&total); err != nil {
		return err
	}
	args := append(append([]any{}, f.args...), p.PageSize, p.Offset())
	rows, err := h.d.DB.Query(ctx, `SELECT `+wordCols+` FROM content_safety_words w`+f.sql()+
		fmt.Sprintf(` ORDER BY w.created_at DESC, w.id DESC LIMIT $%d OFFSET $%d`, len(f.args)+1, len(f.args)+2), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var items []WordItem
	for rows.Next() {
		it, err := scanWord(rows)
		if err != nil {
			return err
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, p))
	return nil
}

// POST /api/admin/content-safety/words
func (h *handler) addWord(w http.ResponseWriter, r *http.Request) error {
	me, err := staffID(r)
	if err != nil {
		return err
	}
	var b WordBody
	if err := httpx.ReadJSON(w, r, &b, 8<<10); err != nil {
		return err
	}
	word := keyword.Normalize(b.Word)
	if n := utf8.RuneCountInString(word); n == 0 || n > keyword.MaxWordChars {
		return httpx.BadRequest(fmt.Sprintf("词条规范化后（去空白与符号、转小写）为空或超过 %d 字", keyword.MaxWordChars))
	}
	if !keyword.ValidCategory(b.Category) {
		return httpx.BadRequest("category 取 " + strings.Join(keyword.Categories, " / "))
	}
	note, err := cleanNote(b.Note)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var out WordItem
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		id := ids.New()
		_, err := tx.Exec(ctx, `INSERT INTO content_safety_words (id, word, category, note, created_by) VALUES ($1, $2, $3, $4, $5)`,
			id, word, b.Category, nullText(note), me)
		if db.IsUniqueViolation(err, "content_safety_words_word_uq") {
			return httpx.Conflict("词库已有该词")
		}
		if err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "content_safety.word_add", ObjectType: "content_safety_word", ObjectID: ids.Encode(id),
			After: map[string]any{"word": word, "category": b.Category}}); err != nil {
			return err
		}
		out, err = loadWord(ctx, tx, id)
		return err
	})
	if err != nil {
		return err
	}
	h.reloadWords(ctx)
	httpx.OK(w, out)
	return nil
}

// PATCH /api/admin/content-safety/words/{id}
func (h *handler) patchWord(w http.ResponseWriter, r *http.Request) error {
	id, err := wordID(r)
	if err != nil {
		return err
	}
	var b WordPatch
	if err := httpx.ReadJSON(w, r, &b, 8<<10); err != nil {
		return err
	}
	if b.Category == nil && b.Enabled == nil && b.Note == nil {
		return httpx.BadRequest("没有要修改的项（category、enabled、note）")
	}
	if b.Category != nil && !keyword.ValidCategory(*b.Category) {
		return httpx.BadRequest("category 取 " + strings.Join(keyword.Categories, " / "))
	}
	if b.Note != nil {
		n, err := cleanNote(*b.Note)
		if err != nil {
			return err
		}
		b.Note = &n
	}
	ctx := r.Context()
	var out WordItem
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		cur, err := scanWord(tx.QueryRow(ctx, `SELECT `+wordCols+` FROM content_safety_words w WHERE w.id = $1 FOR UPDATE`, id))
		if db.IsNoRows(err) {
			return httpx.NotFound("词条不存在")
		} else if err != nil {
			return err
		}
		cat, en, note := cur.Category, cur.Enabled, cur.Note
		if b.Category != nil {
			cat = *b.Category
		}
		if b.Enabled != nil {
			en = *b.Enabled
		}
		if b.Note != nil {
			note = *b.Note
		}
		if _, err := tx.Exec(ctx, `UPDATE content_safety_words SET category = $2, enabled = $3, note = $4, updated_at = now() WHERE id = $1`,
			id, cat, en, nullText(note)); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Action: "content_safety.word_update", ObjectType: "content_safety_word", ObjectID: ids.Encode(id),
			Before: map[string]any{"word": cur.Word, "category": cur.Category, "enabled": cur.Enabled},
			After:  map[string]any{"category": cat, "enabled": en}}); err != nil {
			return err
		}
		out, err = loadWord(ctx, tx, id)
		return err
	})
	if err != nil {
		return err
	}
	h.reloadWords(ctx)
	httpx.OK(w, out)
	return nil
}

// POST /api/admin/content-safety/words/import：一个事务 INSERT … ON CONFLICT (word) DO NOTHING；按规范化后的形式去重。
func (h *handler) importWords(w http.ResponseWriter, r *http.Request) error {
	me, err := staffID(r)
	if err != nil {
		return err
	}
	var b ImportBody
	if err := httpx.ReadJSON(w, r, &b, 2<<20); err != nil {
		return err
	}
	if strings.Count(b.Text, "\n")+1 > importMaxLines {
		return httpx.BadRequest(fmt.Sprintf("单次最多导入 %d 行，请分批导入", importMaxLines))
	}
	def := strings.TrimSpace(b.DefaultCategory)
	if def == "" {
		def = keyword.CatOther
	}
	if !keyword.ValidCategory(def) {
		return httpx.BadRequest("default_category 取 " + strings.Join(keyword.Categories, " / "))
	}
	words, bad := keyword.ParseLines(b.Text, def)
	res := ImportResult{BadLines: bad}
	if res.BadLines == nil {
		res.BadLines = []int{}
	}
	seen := map[string]bool{}
	var idList []int64
	var wordList, catList []string
	for _, wd := range words {
		n := keyword.Normalize(wd.Text)
		if seen[n] {
			res.SkippedDuplicate++
			continue
		}
		seen[n] = true
		idList, wordList, catList = append(idList, ids.New()), append(wordList, n), append(catList, wd.Category)
	}
	ctx := r.Context()
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		added := 0
		if len(idList) > 0 {
			tag, err := tx.Exec(ctx, `INSERT INTO content_safety_words (id, word, category, created_by)
				SELECT x.id, x.word, x.category, $4 FROM unnest($1::bigint[], $2::text[], $3::text[]) AS x(id, word, category)
				ON CONFLICT (word) DO NOTHING`, idList, wordList, catList, me)
			if err != nil {
				return err
			}
			added = int(tag.RowsAffected())
		}
		res.Added = added
		return audit.Write(ctx, tx, audit.Entry{Action: "content_safety.word_import", ObjectType: "content_safety_word", ObjectID: "import",
			After: map[string]any{"added": added, "skipped_duplicate": res.SkippedDuplicate + len(idList) - added, "bad_lines": len(res.BadLines),
				"default_category": def}})
	})
	if err != nil {
		return err
	}
	res.SkippedDuplicate += len(idList) - res.Added
	if res.Added > 0 {
		h.reloadWords(ctx)
	}
	httpx.OK(w, res)
	return nil
}
