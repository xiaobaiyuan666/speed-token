package file

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/storage"
)

// MaxUploadBytes 是单个文件的上限（「凭证上传」：PDF / JPG / PNG，单个 ≤ 10MB）。
const MaxUploadBytes int64 = 10 << 20

// File 是 files 表的一行。
type File struct {
	ID        int64
	Key       string
	Name      string
	Purpose   int16 // enum.File*
	OwnerType int16 // enum.FileOwner*
	OwnerID   int64
	Mime      string
	Size      int64
	SHA256    string
	CreatedAt time.Time
}

// ExternalID 返回对外 ID（fil_…）。
func (f File) ExternalID() string { return ids.Format(ids.File, f.ID) }

// ConsoleURL 是本人在控制台预览 / 下载的地址（经会话鉴权，不是直链）。
func ConsoleURL(id int64) string { return "/api/console/files/" + ids.Format(ids.File, id) }

// AdminURL 是管理端预览 / 下载的地址（实名材料只有运营、超管能看，查看写审计）。
func AdminURL(id int64) string { return "/api/admin/files/" + ids.Format(ids.File, id) }

// 允许的类型：普通凭证只收 PDF、JPG、PNG；协议正文另收纯文本（Markdown）。按内容嗅探，不信任客户端的 Content-Type。
var docTypes = map[string]string{"application/pdf": "pdf", "image/jpeg": "jpg", "image/png": "png"}

func allowedType(purpose int16, sniffed string) (mime, ext string, ok bool) {
	base := strings.TrimSpace(strings.SplitN(sniffed, ";", 2)[0])
	if e, ok := docTypes[base]; ok {
		return base, e, true
	}
	if purpose == enum.FileAgreement && base == "text/plain" {
		return "text/markdown; charset=utf-8", "md", true
	}
	return "", "", false
}

// UserPurposes 是用户在控制台可以上传的用途；打款凭证、协议正文只能由后台上传。
var UserPurposes = map[int16]bool{enum.FileKYC: true, enum.FileInvoice: true, enum.FileTransferVchr: true, enum.FileEvidence: true, enum.FileSupplierQual: true}

// ParsePurpose 解析用途英文码；兼容前端早期写法（voucher → transfer_voucher，dispute / statement_of_fact → evidence）。
func ParsePurpose(s string) (int16, error) {
	switch strings.TrimSpace(s) {
	case "voucher":
		return enum.FileTransferVchr, nil
	case "dispute", "statement_of_fact":
		return enum.FileEvidence, nil
	}
	return enum.ParseFilePurpose(strings.TrimSpace(s))
}

// Upload 是一次写入。
type Upload struct {
	OwnerType int16
	OwnerID   int64
	Purpose   int16
	Name      string    // 原始文件名，只做展示
	Body      io.Reader // 内容
	MaxBytes  int64     // ≤ 0 时取 MaxUploadBytes
	Now       time.Time
}

// ErrUnsupportedType 表示文件类型不在允许范围内。
var ErrUnsupportedType = httpx.BadRequest("只支持 PDF、JPG、PNG 文件")

// Save 嗅探类型 → 写对象存储 → 写 files 行（失败时删掉已写的对象）。对象键 <用途>/<yyyy>/<mm>/fil_xxx.<ext>。
// 供本包的上传接口和其他模块的后台上传（打款凭证等）使用。
func Save(ctx context.Context, st storage.Store, q db.Querier, u Upload) (File, error) {
	if st == nil {
		return File{}, httpx.E(httpx.CodeUnavailable, "文件存储未配置")
	}
	if !enum.FilePurpose(u.Purpose).Valid() || !enum.FileOwnerType(u.OwnerType).Valid() || u.OwnerID == 0 {
		return File{}, errors.New("file: 用途或上传者不合法")
	}
	max := u.MaxBytes
	if max <= 0 {
		max = MaxUploadBytes
	}
	if u.Now.IsZero() {
		u.Now = time.Now().UTC()
	}
	head := make([]byte, 512)
	n, err := io.ReadFull(u.Body, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return File{}, err
	}
	head = head[:n]
	if n == 0 {
		return File{}, httpx.BadRequest("文件为空")
	}
	mime, ext, ok := allowedType(u.Purpose, http.DetectContentType(head))
	if !ok {
		return File{}, ErrUnsupportedType
	}
	if ext == "md" && !validUTF8Head(head, n == cap(head)) {
		return File{}, httpx.BadRequest("协议正文必须是 UTF-8 文本")
	}
	id := ids.New()
	f := File{ID: id, Name: CleanName(u.Name), Purpose: u.Purpose, OwnerType: u.OwnerType, OwnerID: u.OwnerID, Mime: mime, CreatedAt: u.Now.UTC()}
	f.Key = fmt.Sprintf("%s/%s/%s.%s", enum.FilePurpose(u.Purpose).Code(), u.Now.UTC().Format("2006/01"), f.ExternalID(), ext)
	obj, err := st.Put(ctx, f.Key, io.MultiReader(bytes.NewReader(head), u.Body), max)
	if errors.Is(err, storage.ErrTooLarge) {
		return File{}, httpx.E(httpx.CodeRequestTooLarge, fmt.Sprintf("单个文件不能超过 %d MB", max>>20))
	}
	if err != nil {
		return File{}, httpx.Wrap(httpx.CodeUnavailable, "文件存储暂不可用", err)
	}
	f.Size, f.SHA256 = obj.Size, obj.SHA256
	if _, err := q.Exec(ctx, `INSERT INTO files (id, key, purpose, owner_type, owner_id, mime, size, sha256, name, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		f.ID, f.Key, f.Purpose, f.OwnerType, f.OwnerID, f.Mime, f.Size, f.SHA256, f.Name, f.CreatedAt); err != nil {
		_ = st.Delete(context.WithoutCancel(ctx), f.Key)
		return File{}, err
	}
	return f, nil
}

// validUTF8Head 判断嗅探用的开头一段是不是 UTF-8。truncated 表示这段是从更长的正文里截出来的：
// 截断处可能切开一个多字节字符（最多留下 3 个字节的不完整字符），只允许去掉末尾这一个不完整字符。
// （原来一律去掉末尾 3 字节，会把截断点前一个完整的中文字符切开，长度超过 512 字节的中文正文按对齐情况被误拒，发现。）
func validUTF8Head(head []byte, truncated bool) bool {
	if utf8.Valid(head) {
		return true
	}
	if !truncated {
		return false
	}
	for k := 1; k <= utf8.UTFMax-1 && k < len(head); k++ {
		if utf8.Valid(head[:len(head)-k]) {
			tail := head[len(head)-k:]
			return utf8.RuneStart(tail[0]) && !utf8.FullRune(tail)
		}
	}
	return false
}

// CleanName 去掉路径与控制字符，截到 200 字；空名给 "file"。
func CleanName(name string) string {
	name = filepath.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '"' {
			return -1
		}
		return r
	}, name)
	if name == "." || name == "/" || name == "" {
		name = "file"
	}
	if utf8.RuneCountInString(name) > 200 {
		name = string([]rune(name)[:200])
	}
	return name
}

const fileCols = `id, key, name, purpose, owner_type, owner_id, mime, size, sha256, created_at`

type scanner interface{ Scan(dest ...any) error }

func scanFile(s scanner) (File, error) {
	var f File
	err := s.Scan(&f.ID, &f.Key, &f.Name, &f.Purpose, &f.OwnerType, &f.OwnerID, &f.Mime, &f.Size, &f.SHA256, &f.CreatedAt)
	return f, err
}

// Get 按 ID 读一行；不存在返回 404。
func Get(ctx context.Context, q db.Querier, id int64) (File, error) {
	f, err := scanFile(q.QueryRow(ctx, `SELECT `+fileCols+` FROM files WHERE id = $1`, id))
	if db.IsNoRows(err) {
		return File{}, httpx.NotFound("文件不存在")
	}
	return f, err
}

// ByKey 按对象键读一行；不存在返回 404。
func ByKey(ctx context.Context, q db.Querier, key string) (File, error) {
	f, err := scanFile(q.QueryRow(ctx, `SELECT `+fileCols+` FROM files WHERE key = $1`, key))
	if db.IsNoRows(err) {
		return File{}, httpx.NotFound("文件不存在")
	}
	return f, err
}

// ByKeys 批量按对象键读，返回 key → File（不存在的键不在结果里）。
func ByKeys(ctx context.Context, q db.Querier, keys []string) (map[string]File, error) {
	out := map[string]File{}
	if len(keys) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT `+fileCols+` FROM files WHERE key = ANY($1)`, keys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out[f.Key] = f
	}
	return out, rows.Err()
}

// RequireOwned 校验 keys 全部是该用户上传的、用途为 purpose 的文件（提交表单引用材料时用，防止引用别人的文件）。
// 不满足时返回 400 invalid_request（不区分「不存在」与「不是你的」）。按 keys 顺序返回，重复的键去重。
func RequireOwned(ctx context.Context, q db.Querier, userID int64, purpose int16, keys []string) ([]File, error) {
	uniq := make([]string, 0, len(keys))
	seen := map[string]bool{}
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		uniq = append(uniq, k)
	}
	m, err := ByKeys(ctx, q, uniq)
	if err != nil {
		return nil, err
	}
	out := make([]File, 0, len(uniq))
	for _, k := range uniq {
		f, ok := m[k]
		if !ok || f.OwnerType != enum.FileOwnerUser || f.OwnerID != userID || f.Purpose != purpose {
			return nil, httpx.BadRequest("材料文件不存在或不属于当前账号，请重新上传")
		}
		out = append(out, f)
	}
	return out, nil
}

// Open 读对象内容（调用方负责 Close）。对象缺失返回 404。
func Open(ctx context.Context, st storage.Store, f File) (io.ReadCloser, error) {
	if st == nil {
		return nil, httpx.E(httpx.CodeUnavailable, "文件存储未配置")
	}
	rc, err := st.Open(ctx, f.Key)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, httpx.NotFound("文件内容不存在")
	}
	if err != nil {
		return nil, httpx.Wrap(httpx.CodeUnavailable, "文件存储暂不可用", err)
	}
	return rc, nil
}

func asMaxBytes(err error, target **http.MaxBytesError) bool { return errors.As(err, target) }
