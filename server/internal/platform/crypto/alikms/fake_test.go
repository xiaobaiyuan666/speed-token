package alikms

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeKMS 是测试用的假阿里云 KMS（RPC 风格 Encrypt / Decrypt）。
//   - 按官方 V3 签名规则（ACS3-HMAC-SHA256）独立重算并校验 Authorization，签名不符回 SignatureDoesNotMatch；
//   - 按 AccessKeyId 模拟 RAM 权限；
//   - 每个 KeyId 若干版本的内存 AES 密钥；密文里带 KeyId、版本，EncryptionContext 绑进 GCM AAD；
//   - 可以按动作注入故障（限流、5xx、延迟）。
type fakeKMS struct {
	t *testing.T

	mu      sync.Mutex
	secrets map[string]string          // AK → Secret
	encPerm map[string]map[string]bool // AK → 可 Encrypt 的 KeyId
	decPerm map[string]map[string]bool // AK → 可 Decrypt 的 KeyId
	keys    map[string][]fakeVersion   // KeyId → 版本（最后一个是主版本）
	faults  map[string][]fault         // Action → 依次消费的故障
	delay   map[string]time.Duration   // Action → 每次请求的延迟

	calls     sync.Map // Action → *atomic.Int64
	sigErrors atomic.Int64
}

type fakeVersion struct {
	id  string
	key []byte
}

type fault struct {
	status int
	code   string
}

func newFakeKMS(t *testing.T) *fakeKMS {
	return &fakeKMS{
		t:       t,
		secrets: map[string]string{},
		encPerm: map[string]map[string]bool{},
		decPerm: map[string]map[string]bool{},
		keys:    map[string][]fakeVersion{},
		faults:  map[string][]fault{},
		delay:   map[string]time.Duration{},
	}
}

func (f *fakeKMS) addUser(ak, secret string, enc, dec []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.secrets[ak] = secret
	f.encPerm[ak] = set(enc)
	f.decPerm[ak] = set(dec)
}

func set(xs []string) map[string]bool {
	m := map[string]bool{}
	for _, x := range xs {
		m[x] = true
	}
	return m
}

func (f *fakeKMS) addKey(id string) { f.rotate(id) }

// rotate 给主密钥加一个新版本并设为主版本（模拟 KMS 自动轮转）。
func (f *fakeKMS) rotate(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	v := fmt.Sprintf("ver-%s-%d", id, len(f.keys[id])+1)
	f.keys[id] = append(f.keys[id], fakeVersion{id: v, key: k})
	return v
}

func (f *fakeKMS) inject(action string, n int, status int, code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 0; i < n; i++ {
		f.faults[action] = append(f.faults[action], fault{status, code})
	}
}

func (f *fakeKMS) setDelay(action string, d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delay[action] = d
}

func (f *fakeKMS) count(action string) int64 {
	v, _ := f.calls.LoadOrStore(action, new(atomic.Int64))
	return v.(*atomic.Int64).Load()
}

func (f *fakeKMS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	q := r.URL.Query()
	action := r.Header.Get("x-acs-action")
	v, _ := f.calls.LoadOrStore(action, new(atomic.Int64))
	v.(*atomic.Int64).Add(1)

	f.mu.Lock()
	d := f.delay[action]
	var flt *fault
	if fs := f.faults[action]; len(fs) > 0 {
		flt = &fs[0]
		f.faults[action] = fs[1:]
	}
	f.mu.Unlock()
	if d > 0 {
		select {
		case <-time.After(d):
		case <-r.Context().Done():
			return
		}
	}

	if r.Method != http.MethodPost || r.URL.Path != "/" || r.Header.Get("x-acs-version") != "2016-01-20" {
		f.fail(w, 400, "InvalidParameter", "bad request line")
		return
	}
	ak, err := f.verifySignature(r, body)
	if err != nil {
		f.sigErrors.Add(1)
		code := "SignatureDoesNotMatch"
		if strings.HasPrefix(err.Error(), "ak:") {
			code = "InvalidAccessKeyId.NotFound"
		}
		f.fail(w, 400, code, err.Error())
		return
	}
	if flt != nil {
		f.fail(w, flt.status, flt.code, "injected")
		return
	}
	ec := q.Get("EncryptionContext")
	switch action {
	case "Encrypt":
		f.encrypt(w, ak, q.Get("KeyId"), q.Get("Plaintext"), ec)
	case "Decrypt":
		f.decrypt(w, ak, q.Get("CiphertextBlob"), ec)
	default:
		f.fail(w, 400, "InvalidAction.NotFound", action)
	}
}

// verifySignature 按阿里云 V3 签名规则（ACS3-HMAC-SHA256）重算签名：
// CanonicalRequest = Method \n URI \n CanonicalQuery \n CanonicalHeaders \n SignedHeaders \n HashedPayload；
// StringToSign = "ACS3-HMAC-SHA256\n" + hex(sha256(CanonicalRequest))；Signature = hex(hmac_sha256(secret, StringToSign))。
func (f *fakeKMS) verifySignature(r *http.Request, body []byte) (string, error) {
	auth := r.Header.Get("Authorization")
	const algo = "ACS3-HMAC-SHA256 "
	if !strings.HasPrefix(auth, algo) {
		return "", fmt.Errorf("algorithm")
	}
	parts := map[string]string{}
	for _, kv := range strings.Split(strings.TrimPrefix(auth, algo), ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(kv), "=")
		parts[k] = v
	}
	ak := parts["Credential"]
	f.mu.Lock()
	secret, ok := f.secrets[ak]
	f.mu.Unlock()
	if !ok {
		return "", fmt.Errorf("ak: unknown %s", ak)
	}
	// 时间戳：与服务端时间相差 15 分钟以内。
	ts, err := time.Parse("2006-01-02T15:04:05Z", r.Header.Get("x-acs-date"))
	if err != nil || time.Since(ts).Abs() > 15*time.Minute {
		return "", fmt.Errorf("x-acs-date")
	}
	if r.Header.Get("x-acs-signature-nonce") == "" {
		return "", fmt.Errorf("nonce")
	}
	sum := sha256.Sum256(body)
	payload := hex.EncodeToString(sum[:])
	if r.Header.Get("x-acs-content-sha256") != payload {
		return "", fmt.Errorf("payload hash")
	}
	signed := strings.Split(parts["SignedHeaders"], ";")
	if !sort.StringsAreSorted(signed) {
		return "", fmt.Errorf("signed headers order")
	}
	need := map[string]bool{"host": false, "x-acs-action": false, "x-acs-date": false, "x-acs-signature-nonce": false, "x-acs-content-sha256": false}
	var ch strings.Builder
	for _, h := range signed {
		val := r.Header.Get(h)
		if h == "host" {
			val = r.Host
		}
		if _, ok := need[h]; ok {
			need[h] = true
		}
		ch.WriteString(h + ":" + strings.TrimSpace(val) + "\n")
	}
	for h, seen := range need {
		if !seen {
			return "", fmt.Errorf("header %s not signed", h)
		}
	}
	q := r.URL.Query()
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	enc := func(s string) string {
		e := url.QueryEscape(s)
		e = strings.ReplaceAll(e, "+", "%20")
		e = strings.ReplaceAll(e, "*", "%2A")
		return strings.ReplaceAll(e, "%7E", "~")
	}
	qs := make([]string, 0, len(keys))
	for _, k := range keys {
		qs = append(qs, enc(k)+"="+enc(q.Get(k)))
	}
	canon := strings.Join([]string{r.Method, "/", strings.Join(qs, "&"), ch.String(), parts["SignedHeaders"], payload}, "\n")
	h := sha256.Sum256([]byte(canon))
	sts := "ACS3-HMAC-SHA256\n" + hex.EncodeToString(h[:])
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(sts))
	want := hex.EncodeToString(m.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(parts["Signature"])) {
		return "", fmt.Errorf("signature mismatch")
	}
	return ak, nil
}

func (f *fakeKMS) encrypt(w http.ResponseWriter, ak, keyID, pt64, ec string) {
	f.mu.Lock()
	allowed := f.encPerm[ak][keyID]
	vers := f.keys[keyID]
	f.mu.Unlock()
	if !allowed {
		f.fail(w, 403, "Forbidden.NoPermission", "no kms:Encrypt")
		return
	}
	if len(vers) == 0 {
		f.fail(w, 404, "Forbidden.KeyNotFound", keyID)
		return
	}
	pt, err := base64.StdEncoding.DecodeString(pt64)
	if err != nil {
		f.fail(w, 400, "InvalidParameter", "Plaintext")
		return
	}
	cur := vers[len(vers)-1]
	blob := sealBlob(keyID, cur, pt, ec)
	f.ok(w, map[string]string{"KeyId": keyID, "KeyVersionId": cur.id, "CiphertextBlob": base64.StdEncoding.EncodeToString(blob)})
}

func (f *fakeKMS) decrypt(w http.ResponseWriter, ak, blob64, ec string) {
	blob, err := base64.StdEncoding.DecodeString(blob64)
	if err != nil {
		f.fail(w, 400, "InvalidParameter", "CiphertextBlob")
		return
	}
	var b struct {
		K, V string
		N, C []byte
	}
	if err := json.Unmarshal(blob, &b); err != nil {
		f.fail(w, 400, "Rejected.InvalidCiphertext", "blob")
		return
	}
	f.mu.Lock()
	allowed := f.decPerm[ak][b.K]
	var ver *fakeVersion
	for i := range f.keys[b.K] {
		if f.keys[b.K][i].id == b.V {
			ver = &f.keys[b.K][i]
		}
	}
	f.mu.Unlock()
	if !allowed {
		f.fail(w, 403, "Forbidden.NoPermission", "no kms:Decrypt")
		return
	}
	if ver == nil {
		f.fail(w, 404, "Forbidden.KeyNotFound", b.K)
		return
	}
	g := gcm(ver.key)
	pt, err := g.Open(nil, b.N, b.C, []byte(b.K+"|"+b.V+"|"+canonCtx(ec)))
	if err != nil {
		f.fail(w, 400, "Rejected.InvalidCiphertext", "context or ciphertext mismatch")
		return
	}
	f.ok(w, map[string]string{"KeyId": b.K, "KeyVersionId": b.V, "Plaintext": base64.StdEncoding.EncodeToString(pt)})
}

func sealBlob(keyID string, v fakeVersion, pt []byte, ec string) []byte {
	g := gcm(v.key)
	n := make([]byte, g.NonceSize())
	_, _ = rand.Read(n)
	c := g.Seal(nil, n, pt, []byte(keyID+"|"+v.id+"|"+canonCtx(ec)))
	b, _ := json.Marshal(struct {
		K, V string
		N, C []byte
	}{keyID, v.id, n, c})
	return b
}

// canonCtx 把 EncryptionContext（JSON 对象）规范成排序后的 k=v 串；空或解析失败时原样返回。
func canonCtx(ec string) string {
	var m map[string]string
	if ec == "" || json.Unmarshal([]byte(ec), &m) != nil {
		return ec
	}
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	var sb strings.Builder
	for _, k := range ks {
		sb.WriteString(k + "=" + m[k] + ";")
	}
	return sb.String()
}

func gcm(key []byte) cipher.AEAD {
	b, _ := aes.NewCipher(key)
	g, _ := cipher.NewGCM(b)
	return g
}

func (f *fakeKMS) ok(w http.ResponseWriter, m map[string]string) {
	m["RequestId"] = "req-ok"
	w.Header().Set("Content-Type", "application/json;charset=utf-8")
	_ = json.NewEncoder(w).Encode(m)
}

func (f *fakeKMS) fail(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json;charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"RequestId": "req-" + code, "Code": code, "Message": msg, "HostId": "kms.test"})
}

// guardTransport：只允许连回环地址，防止测试误连真实阿里云。
type guardTransport struct {
	t    *testing.T
	base http.RoundTripper
}

func (g guardTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if h := r.URL.Hostname(); h != "127.0.0.1" && h != "::1" && h != "localhost" {
		g.t.Errorf("测试试图连接非本机地址 %s", r.URL.Host)
		return nil, fmt.Errorf("blocked host %s", r.URL.Host)
	}
	return g.base.RoundTrip(r)
}
