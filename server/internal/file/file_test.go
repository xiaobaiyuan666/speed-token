package file

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/dbtest"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/storage"
)

var pngHead = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89")

func TestCleanNameAndPurpose(t *testing.T) {
	for in, want := range map[string]string{"../../etc/passwd": "passwd", `C:\a\b.png`: "b.png", "": "file", "a\x00b\".pdf": "ab.pdf"} {
		if got := CleanName(in); got != want {
			t.Errorf("CleanName(%q)=%q want %q", in, got, want)
		}
	}
	if p, err := ParsePurpose("voucher"); err != nil || p != enum.FileTransferVchr {
		t.Fatal("alias voucher")
	}
	if p, err := ParsePurpose("statement_of_fact"); err != nil || p != enum.FileEvidence {
		t.Fatal("alias sof")
	}
	if _, err := ParsePurpose("nope"); err == nil {
		t.Fatal("unknown purpose")
	}
	if _, _, ok := allowedType(enum.FileKYC, "text/plain; charset=utf-8"); ok {
		t.Fatal("text not allowed for kyc")
	}
	if m, ext, ok := allowedType(enum.FileAgreement, "text/plain; charset=utf-8"); !ok || ext != "md" || !strings.HasPrefix(m, "text/markdown") {
		t.Fatal("agreement text")
	}
}

type env struct {
	t   *testing.T
	d   *app.Deps
	h   http.Handler
	ctx context.Context
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := dbtest.New(t)
	url := os.Getenv("ST_TEST_REDIS_URL")
	if url == "" {
		url = "redis://127.0.0.1:16379/15"
	}
	opt, _ := redis.ParseURL(url)
	rdb := redis.NewClient(opt)
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis unavailable: %v", err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	st, err := storage.NewLocalDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ur, sr := auth.DefaultRealms(time.Hour, time.Hour, time.Hour, time.Hour)
	d := &app.Deps{Process: app.ProcAPI, Config: &config.Config{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		DB: pool, Redis: rdb, Sessions: auth.NewManager(rdb, ur, sr, false), Storage: st}
	mux := http.NewServeMux()
	Register(mux, d)
	return &env{t: t, d: d, h: httpx.Chain(mux, httpx.RequestMeta), ctx: context.Background()}
}

type client struct {
	cookies []*http.Cookie
	csrf    string
}

func (e *env) login(realm auth.Realm, id int64, role int16) client {
	rec := httptest.NewRecorder()
	s, err := e.d.Sessions.Create(e.ctx, rec, realm, id, role)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = e.d.Sessions.DestroyAll(context.Background(), realm, id) })
	return client{rec.Result().Cookies(), s.CSRF}
}

func (e *env) user(phone string) (int64, client) {
	id := ids.New()
	if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO users (id, phone) VALUES ($1, $2)`, id, phone); err != nil {
		e.t.Fatal(err)
	}
	return id, e.login(e.d.Sessions.User, id, 0)
}

func (e *env) upload(c client, purpose, name string, content []byte) *httptest.ResponseRecorder {
	return e.uploadTo("/api/console/files", c, purpose, name, content)
}

func (e *env) uploadTo(path string, c client, purpose, name string, content []byte) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", name)
	_, _ = fw.Write(content)
	if purpose != "" {
		_ = mw.WriteField("purpose", purpose) // 前端先 append file 再 append purpose
	}
	_ = mw.Close()
	r := httptest.NewRequest("POST", path, &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	for _, ck := range c.cookies {
		r.AddCookie(ck)
	}
	r.Header.Set(auth.CSRFHeader, c.csrf)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	return rec
}

func (e *env) get(c client, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	for _, ck := range c.cookies {
		r.AddCookie(ck)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, r)
	return rec
}

func TestUploadAndDownload(t *testing.T) {
	e := newEnv(t)
	uid, c := e.user("13800002001")
	_, other := e.user("13800002002")

	content := append(append([]byte{}, pngHead...), bytes.Repeat([]byte{1}, 1000)...)
	rec := e.upload(c, "kyc", "营业执照.png", content)
	if rec.Code != 201 {
		t.Fatalf("upload %d %s", rec.Code, rec.Body.String())
	}
	var dto DTO
	_ = json.Unmarshal(rec.Body.Bytes(), &dto)
	if dto.Purpose != "kyc" || dto.ContentType != "image/png" || dto.Size != int64(len(content)) || dto.Name != "营业执照.png" ||
		!strings.HasPrefix(dto.Key, "kyc/") || !strings.HasSuffix(dto.Key, ".png") || len(dto.SHA256) != 64 {
		t.Fatalf("dto %+v", dto)
	}
	if err := storage.ValidKey(dto.Key); err != nil {
		t.Fatal(err)
	}

	// 本人能下载，别人 404
	if rec := e.get(c, dto.PreviewURL); rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), content) || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("download %d", rec.Code)
	}
	if rec := e.get(other, dto.PreviewURL); rec.Code != 404 {
		t.Fatalf("other download %d", rec.Code)
	}

	// 归属校验
	fs, err := RequireOwned(e.ctx, e.d.DB, uid, enum.FileKYC, []string{dto.Key, dto.Key})
	if err != nil || len(fs) != 1 {
		t.Fatalf("require owned %v %d", err, len(fs))
	}
	if _, err := RequireOwned(e.ctx, e.d.DB, uid, enum.FileInvoice, []string{dto.Key}); err == nil {
		t.Fatal("wrong purpose should fail")
	}
	if _, err := RequireOwned(e.ctx, e.d.DB, uid+1, enum.FileKYC, []string{dto.Key}); err == nil {
		t.Fatal("wrong owner should fail")
	}

	// 管理端：财务看不了实名材料，运营可以且写审计
	fin := e.login(e.d.Sessions.Staff, 7001, enum.RoleFinance)
	op := e.login(e.d.Sessions.Staff, 7002, enum.RoleOperator)
	adminURL := AdminURL(fs[0].ID)
	if rec := e.get(fin, adminURL); rec.Code != 403 {
		t.Fatalf("finance kyc %d", rec.Code)
	}
	if rec := e.get(op, adminURL); rec.Code != 200 {
		t.Fatalf("operator kyc %d", rec.Code)
	}
	var n int
	_ = e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM audit_logs WHERE action = 'file.view'`).Scan(&n)
	if n != 1 {
		t.Fatalf("audit %d", n)
	}

	// PDF 发票：别名 voucher
	rec = e.upload(c, "voucher", "a.pdf", []byte("%PDF-1.4\n%...."))
	if rec.Code != 201 || !strings.Contains(rec.Body.String(), `"transfer_voucher"`) {
		t.Fatalf("pdf %d %s", rec.Code, rec.Body.String())
	}
}

func TestUploadRejects(t *testing.T) {
	e := newEnv(t)
	_, c := e.user("13800002011")
	cases := []struct {
		purpose string
		content []byte
		code    int
	}{
		{"kyc", []byte("<html><script>alert(1)</script></html>"), 400}, // 类型不允许（嗅探）
		{"payout_voucher", pngHead, 400},                               // 后台专用用途
		{"agreement", pngHead, 400},
		{"", pngHead, 400},
		{"kyc", []byte{}, 400},
		{"kyc", append(append([]byte{}, pngHead...), make([]byte, MaxUploadBytes)...), 413},
	}
	for i, tc := range cases {
		if rec := e.upload(c, tc.purpose, "x.png", tc.content); rec.Code != tc.code {
			t.Errorf("case %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	// 未登录
	if rec := e.upload(client{}, "kyc", "x.png", pngHead); rec.Code != 401 {
		t.Fatalf("anon %d", rec.Code)
	}
	var n int
	_ = e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM files`).Scan(&n)
	if n != 0 {
		t.Fatalf("no rows expected, got %d", n)
	}
}

func TestSaveStaffAgreementText(t *testing.T) {
	e := newEnv(t)
	f, err := Save(e.ctx, e.d.Storage, e.d.DB, Upload{OwnerType: enum.FileOwnerStaff, OwnerID: 1, Purpose: enum.FileAgreement,
		Name: "user.md", Body: strings.NewReader("# 用户服务协议\n\n第一条 ……")})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(f.Key, ".md") || !strings.HasPrefix(f.Mime, "text/markdown") {
		t.Fatalf("%+v", f)
	}
	rc, err := Open(e.ctx, e.d.Storage, f)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if !strings.Contains(string(b), "第一条") {
		t.Fatal("content")
	}
	got, err := ByKey(e.ctx, e.d.DB, f.Key)
	if err != nil || got.ID != f.ID {
		t.Fatal("by key")
	}
}

// 管理端上传银行回单：财务、超管可传 transfer_voucher / payout_voucher，运营 403，用户会话 401；
// 认定程序证据 case_evidence 反过来只有运营（与超管）能传；
// 文件归后台账号，写审计 file.upload，返回管理端预览地址。
func TestAdminUpload(t *testing.T) {
	e := newEnv(t)
	fin := e.login(e.d.Sessions.Staff, 7101, enum.RoleFinance)
	op := e.login(e.d.Sessions.Staff, 7102, enum.RoleOperator)
	_, user := e.user("13800002021")
	content := append(append([]byte{}, pngHead...), bytes.Repeat([]byte{2}, 100)...)

	rec := e.uploadTo("/api/admin/files", fin, "payout_voucher", "回单.png", content)
	if rec.Code != 201 {
		t.Fatalf("finance upload %d %s", rec.Code, rec.Body.String())
	}
	var dto DTO
	_ = json.Unmarshal(rec.Body.Bytes(), &dto)
	if dto.Purpose != "payout_voucher" || !strings.HasPrefix(dto.PreviewURL, "/api/admin/files/") {
		t.Fatalf("dto %+v", dto)
	}
	f, err := ByKey(e.ctx, e.d.DB, dto.Key)
	if err != nil || f.OwnerType != enum.FileOwnerStaff || f.OwnerID != 7101 {
		t.Fatalf("owner %+v %v", f, err)
	}
	if rec := e.get(fin, dto.PreviewURL); rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), content) {
		t.Fatalf("admin download %d", rec.Code)
	}
	var n int
	_ = e.d.DB.QueryRow(e.ctx, `SELECT count(*) FROM audit_logs WHERE action = 'file.upload'`).Scan(&n)
	if n != 1 {
		t.Fatalf("audit %d", n)
	}
	if rec := e.uploadTo("/api/admin/files", fin, "transfer_voucher", "到账.pdf", []byte("%PDF-1.4\n%....")); rec.Code != 201 {
		t.Fatalf("transfer voucher %d %s", rec.Code, rec.Body.String())
	}
	for i, tc := range []struct {
		c       client
		purpose string
		code    int
	}{
		{fin, "kyc", 400}, {fin, "evidence", 400}, {op, "payout_voucher", 403}, {user, "payout_voucher", 401},
		{fin, "case_evidence", 403}, {op, "case_evidence", 201}, // 认定程序证据只有运营（与超管）上传
	} {
		if rec := e.uploadTo("/api/admin/files", tc.c, tc.purpose, "x.png", content); rec.Code != tc.code {
			t.Errorf("case %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
}

// 供应商资质里的法人证件财务不能看（与实名材料同口径）；营业执照财务可看；没挂到申请上的资质文件财务也不能看。
func TestSupplierQualLegalIDHiddenFromFinance(t *testing.T) {
	e := newEnv(t)
	fin := e.login(e.d.Sessions.Staff, 7201, enum.RoleFinance)
	op := e.login(e.d.Sessions.Staff, 7202, enum.RoleOperator)
	uid, user := e.user("13800002031")
	content := append(append([]byte{}, pngHead...), bytes.Repeat([]byte{3}, 100)...)
	up := func(name string) DTO {
		rec := e.upload(user, "supplier_qual", name, content)
		if rec.Code != 201 {
			t.Fatalf("upload %d %s", rec.Code, rec.Body.String())
		}
		var d DTO
		_ = json.Unmarshal(rec.Body.Bytes(), &d)
		return d
	}
	lic, legal, loose := up("营业执照.png"), up("法人身份证.png"), up("未使用.png")
	qual, _ := json.Marshal([]map[string]string{{"key": lic.Key, "kind": "business_license", "name": "营业执照.png"}, {"key": legal.Key, "kind": "legal_id", "name": "法人身份证.png"}})
	if _, err := e.d.DB.Exec(e.ctx, `INSERT INTO supplier_applications (id, app_no, user_id, kind, status, qual_files, submitted_at) VALUES ($1, 'SA-T1', $2, 1, 2, $3, now())`,
		ids.New(), uid, string(qual)); err != nil {
		t.Fatal(err)
	}
	adminURL := func(d DTO) string {
		f, err := ByKey(e.ctx, e.d.DB, d.Key)
		if err != nil {
			t.Fatal(err)
		}
		return AdminURL(f.ID)
	}
	for i, tc := range []struct {
		c    client
		d    DTO
		code int
	}{
		{fin, lic, 200}, {fin, legal, 403}, {fin, loose, 403}, {op, legal, 200}, {op, lic, 200},
	} {
		if rec := e.get(tc.c, adminURL(tc.d)); rec.Code != tc.code {
			t.Errorf("case %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
}
