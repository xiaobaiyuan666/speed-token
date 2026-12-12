package alioss

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"hash/crc64"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// fakeOSS 是内存版 OSS（路径风格 /<bucket>/<key>），独立实现 V4 验签（按 OSS「V4 签名」文档，
// 并用 SDK 仓库 signer_test.go 里的官方向量校准过，见 TestV4VerifierOfficialVector），
// 校验 Content-MD5、Content-Length、x-oss-server-side-encryption，返回 x-oss-hash-crc64ecma。
type fakeOSS struct {
	bucket string
	akID   string
	secret string
	sse    string // 期望的服务端加密头；空则不检查

	mu       sync.Mutex
	objects  map[string][]byte
	requests []string // "PUT key" 形式的请求记录（含失败的）

	// 故障注入
	failNext   int           // 接下来 N 个请求回 500
	failCode   int           // failNext 用的状态码，默认 500
	delay      time.Duration // 每个请求先等这么久（或等客户端断开）
	badCRC     bool          // 返回错误的 CRC64
	corruptGet bool          // GET 返回的正文被改一个字节（CRC 头仍按原文）
}

func newFakeOSS(bucket, akID, secret string) *fakeOSS {
	return &fakeOSS{bucket: bucket, akID: akID, secret: secret, sse: SSEAES256, objects: map[string][]byte{}}
}

// set 在锁内修改故障注入开关（避免与服务端 goroutine 竞争）。
func (f *fakeOSS) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *fakeOSS) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeOSS) object(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.objects[key]
	return b, ok
}

func ossError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("x-oss-request-id", "FAKE-REQ-0001")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<Error><Code>%s</Code><Message>%s</Message><RequestId>FAKE-REQ-0001</RequestId><HostId>fake</HostId></Error>`, code, msg)
}

func (f *fakeOSS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(path, "/")

	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+key)
	delay := f.delay
	fail := f.failNext > 0
	if fail {
		f.failNext--
	}
	failCode := f.failCode
	f.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	body, _ := io.ReadAll(r.Body)

	if bucket != f.bucket {
		ossError(w, 404, "NoSuchBucket", "The specified bucket does not exist.")
		return
	}
	if code, msg := f.verify(r, bucket, key); code != "" {
		ossError(w, 403, code, msg)
		return
	}
	if fail {
		if failCode == 0 {
			failCode = 500
		}
		ossError(w, failCode, "InternalError", "injected")
		return
	}

	switch r.Method {
	case http.MethodPut:
		if r.ContentLength != int64(len(body)) {
			ossError(w, 400, "IncompleteBody", fmt.Sprintf("content-length mismatch %d %d %v", r.ContentLength, len(body), r.TransferEncoding))
			return
		}
		sum := md5.Sum(body)
		if r.Header.Get("Content-MD5") != base64.StdEncoding.EncodeToString(sum[:]) {
			ossError(w, 400, "InvalidDigest", "md5 mismatch")
			return
		}
		f.mu.Lock()
		sse := f.sse
		f.mu.Unlock()
		if sse != "" && r.Header.Get("x-oss-server-side-encryption") != sse {
			ossError(w, 400, "InvalidEncryptionAlgorithmError", "sse")
			return
		}
		f.mu.Lock()
		f.objects[key] = body
		badCRC := f.badCRC
		f.mu.Unlock()
		crc := crc64.Checksum(body, crc64.MakeTable(crc64.ECMA))
		if badCRC {
			crc++
		}
		w.Header().Set("x-oss-hash-crc64ecma", strconv.FormatUint(crc, 10))
		w.Header().Set("ETag", `"`+strings.ToUpper(hex.EncodeToString(sum[:]))+`"`)
		w.WriteHeader(200)
	case http.MethodGet:
		f.mu.Lock()
		b, ok := f.objects[key]
		corrupt := f.corruptGet
		f.mu.Unlock()
		if !ok {
			ossError(w, 404, "NoSuchKey", "The specified key does not exist.")
			return
		}
		crc := crc64.Checksum(b, crc64.MakeTable(crc64.ECMA))
		out := append([]byte(nil), b...)
		if corrupt && len(out) > 0 {
			out[0] ^= 0xff
		}
		w.Header().Set("x-oss-hash-crc64ecma", strconv.FormatUint(crc, 10))
		w.Header().Set("Content-Length", strconv.Itoa(len(out)))
		w.WriteHeader(200)
		_, _ = w.Write(out)
	case http.MethodDelete:
		f.mu.Lock()
		delete(f.objects, key)
		f.mu.Unlock()
		w.WriteHeader(204)
	default:
		ossError(w, 405, "MethodNotAllowed", r.Method)
	}
}

// verify 校验 V4 Authorization 头；返回 OSS 错误码，空表示通过。
func (f *fakeOSS) verify(r *http.Request, bucket, key string) (string, string) {
	auth := r.Header.Get("Authorization")
	const algo = "OSS4-HMAC-SHA256 "
	if !strings.HasPrefix(auth, algo) {
		return "AccessDenied", "missing v4 authorization"
	}
	fields := map[string]string{}
	for _, part := range strings.Split(strings.TrimPrefix(auth, algo), ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		fields[k] = v
	}
	cred := strings.Split(fields["Credential"], "/")
	if len(cred) != 5 || cred[4] != "aliyun_v4_request" {
		return "AccessDenied", "bad credential"
	}
	if cred[0] != f.akID {
		return "InvalidAccessKeyId", "The OSS Access Key Id you provided does not exist in our records."
	}
	datetime := r.Header.Get("x-oss-date")
	ts, err := time.Parse("20060102T150405Z", datetime)
	if err != nil || cred[1] != ts.Format("20060102") {
		return "AccessDenied", "bad date"
	}
	if d := time.Since(ts); d > 15*time.Minute || d < -15*time.Minute {
		return "RequestTimeTooSkewed", "skew"
	}
	var additional []string
	if v := fields["AdditionalHeaders"]; v != "" {
		additional = strings.Split(v, ";")
	}
	want := v4Signature(f.secret, r.Method, bucket, key, r.URL.RawQuery, r.Header, additional,
		datetime, cred[2], cred[3])
	if !hmac.Equal([]byte(want), []byte(fields["Signature"])) {
		return "SignatureDoesNotMatch", "The request signature we calculated does not match the signature you provided."
	}
	return "", ""
}

// v4Signature 按 OSS V4 规则计算签名（独立实现，不调用 SDK 的 signer）。
func v4Signature(secret, method, bucket, key, rawQuery string, h http.Header, additional []string,
	datetime, region, product string) string {
	uri := "/"
	if bucket != "" {
		uri += bucket + "/"
	}
	uri += key
	var cu strings.Builder
	for i := 0; i < len(uri); i++ {
		c := uri[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("-._~/", c) >= 0 {
			cu.WriteByte(c)
		} else {
			fmt.Fprintf(&cu, "%%%02X", c)
		}
	}

	q := strings.ReplaceAll(rawQuery, "+", "%20")
	vals := map[string]string{}
	var keys []string
	for _, kv := range strings.Split(q, "&") {
		if kv == "" {
			continue
		}
		k, v, _ := strings.Cut(kv, "=")
		vals[k] = v
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var cq []string
	for _, k := range keys {
		if vals[k] != "" {
			cq = append(cq, k+"="+vals[k])
		} else {
			cq = append(cq, k)
		}
	}

	addl := map[string]bool{}
	for _, a := range additional {
		addl[strings.ToLower(a)] = true
	}
	var hk []string
	for k := range h {
		l := strings.ToLower(k)
		if strings.HasPrefix(l, "x-oss-") || l == "content-type" || l == "content-md5" || addl[l] {
			hk = append(hk, l)
		}
	}
	sort.Strings(hk)
	var ch strings.Builder
	for _, k := range hk {
		vs := append([]string(nil), h.Values(k)...)
		for i := range vs {
			vs[i] = strings.TrimSpace(vs[i])
		}
		ch.WriteString(k + ":" + strings.Join(vs, ",") + "\n")
	}
	payload := h.Get("x-oss-content-sha256")
	if payload == "" {
		payload = "UNSIGNED-PAYLOAD"
	}
	canonical := method + "\n" + cu.String() + "\n" + strings.Join(cq, "&") + "\n" + ch.String() + "\n" +
		strings.Join(additional, ";") + "\n" + payload

	date := datetime[:8]
	scope := date + "/" + region + "/" + product + "/aliyun_v4_request"
	ch256 := sha256.Sum256([]byte(canonical))
	sts := "OSS4-HMAC-SHA256\n" + datetime + "\n" + scope + "\n" + hex.EncodeToString(ch256[:])

	mac := func(k []byte, s string) []byte {
		m := hmac.New(sha256.New, k)
		m.Write([]byte(s))
		return m.Sum(nil)
	}
	k := mac([]byte("aliyun_v4"+secret), date)
	k = mac(k, region)
	k = mac(k, product)
	k = mac(k, "aliyun_v4_request")
	return hex.EncodeToString(mac(k, sts))
}
