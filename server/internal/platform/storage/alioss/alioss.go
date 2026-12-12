package alioss

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"hash/crc64"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/retry"

	"speedtoken/server/internal/platform/storage"
)

// 错误分类。调用方可用 errors.Is 区分；storage.ErrNotFound / storage.ErrTooLarge 照接口约定返回。
var (
	// ErrForbidden：鉴权或权限失败（AccessDenied、签名不符、AK 无效），属于配置问题，重试无用。
	ErrForbidden = errors.New("alioss: 无权限或签名不符")
	// ErrUnavailable：超时、网络错误、5xx、限流，或完整性校验失败，可稍后重试。
	ErrUnavailable = errors.New("alioss: OSS 暂不可用")
)

// Store 实现 storage.Store。
type Store struct {
	cfg    Config
	client *oss.Client
}

var _ storage.Store = (*Store)(nil)

// New 创建适配器。不发任何请求（不探测桶），连通性由首次调用或上线检查确认。
func New(cfg Config) (*Store, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	hc := cfg.HTTPClient
	if hc == nil {
		var err error
		if hc, err = newHTTPClient(cfg.Proxy, cfg.Timeout); err != nil {
			return nil, err
		}
	}
	// 空 body 修正：SDK 总是给请求挂一个 body，长度为 0 时 net/http 会改用 chunked 发送，
	// 这里换成 http.NoBody，让空对象以 Content-Length: 0 上传。
	hcCopy := *hc
	base := hcCopy.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	hcCopy.Transport = emptyBodyTransport{base: base}
	hc = &hcCopy

	retryer := retry.NewStandard(func(o *retry.RetryOptions) {
		o.MaxAttempts = cfg.RetryAttempts
		if cfg.retryBaseDelay > 0 {
			o.BaseDelay = cfg.retryBaseDelay
			o.MaxBackoff = cfg.retryBaseDelay * 4
		}
	})
	sc := oss.NewConfig().
		WithRegion(cfg.Region).
		WithEndpoint(cfg.Endpoint).
		// 只用静态 AK：显式不走默认凭证链（ECS 元数据、~/.alibabacloud）。
		WithCredentialsProvider(credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.AccessKeySecret)).
		WithHttpClient(hc).
		WithRetryer(retryer).
		WithSignatureVersion(oss.SignatureVersionV4)
	return &Store{cfg: cfg, client: oss.NewClient(sc)}, nil
}

// newHTTPClient 构造出站客户端：代理只取显式配置；超时由每次操作的 ctx 控制，这里只限连接与握手。
func newHTTPClient(proxy string, timeout time.Duration) (*http.Client, error) {
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil {
			return nil, errors.New("alioss: 出站代理地址无效")
		}
		tr.Proxy = http.ProxyURL(u)
	}
	return &http.Client{Transport: tr}, nil
}

type emptyBodyTransport struct{ base http.RoundTripper }

func (t emptyBodyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.ContentLength == 0 && r.Body != nil && r.Body != http.NoBody {
		_ = r.Body.Close() // SDK 的 body 是 NopCloser，关掉无副作用
		r2 := r.Clone(r.Context())
		r2.Body = http.NoBody
		return t.base.RoundTrip(r2)
	}
	return t.base.RoundTrip(r)
}

func (s *Store) objectKey(key string) (string, error) {
	if err := storage.ValidKey(key); err != nil {
		return "", err
	}
	return s.cfg.Prefix + key, nil
}

// Put 实现 storage.Store：先完整缓冲（≤SpillBytes 在内存，超过落 0600 临时文件），
// 同时算 SHA-256 与 MD5 并检查上限；超限直接返回 ErrTooLarge，不发请求，所以不留残片。
// 有确定长度、可重放的 body，SDK 才能安全重试；Content-MD5 与 CRC64 让 OSS 和 SDK 双向校验内容。
func (s *Store) Put(ctx context.Context, key string, r io.Reader, maxBytes int64) (obj storage.Object, err error) {
	defer observe("put", time.Now(), &err)
	full, err := s.objectKey(key)
	if err != nil {
		return storage.Object{}, err
	}
	limit := maxBytes
	if limit <= 0 || limit > s.cfg.MaxObjectBytes {
		limit = s.cfg.MaxObjectBytes
	}
	buf, err := bufferBody(ctx, r, limit, s.cfg.SpillBytes, s.cfg.TempDir)
	if err != nil {
		return storage.Object{}, err
	}
	defer buf.close()

	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	_, err = s.client.PutObject(ctx, &oss.PutObjectRequest{
		Bucket:               oss.Ptr(s.cfg.Bucket),
		Key:                  oss.Ptr(full),
		Body:                 buf.reader(),
		ContentLength:        oss.Ptr(buf.size),
		ContentMD5:           oss.Ptr(buf.md5),
		ContentType:          oss.Ptr("application/octet-stream"),
		ServerSideEncryption: oss.Ptr(s.cfg.SSE),
	})
	if err != nil {
		return storage.Object{}, mapErr("put", key, err)
	}
	return storage.Object{Key: key, Size: buf.size, SHA256: buf.sha256}, nil
}

// Open 实现 storage.Store。Timeout 约束到拿到响应头为止；之后读正文时每次 Read 之间的空闲不超过 Timeout。
// 响应带 x-oss-hash-crc64ecma 时，读到 EOF 校验 CRC64，不符返回 ErrUnavailable 而不是 EOF。
func (s *Store) Open(ctx context.Context, key string) (rc io.ReadCloser, err error) {
	defer observe("get", time.Now(), &err)
	full, err := s.objectKey(key)
	if err != nil {
		return nil, err
	}
	parent := ctx
	ctx, cancel := context.WithCancel(parent)
	headerTimer := time.AfterFunc(s.cfg.Timeout, cancel)
	res, err := s.client.GetObject(ctx, &oss.GetObjectRequest{
		Bucket: oss.Ptr(s.cfg.Bucket),
		Key:    oss.Ptr(full),
	})
	fired := !headerTimer.Stop()
	if err != nil {
		cancel()
		if fired && parent.Err() == nil {
			return nil, fmt.Errorf("alioss: get %s: %w: %w", key, ErrUnavailable, context.DeadlineExceeded)
		}
		return nil, mapErr("get", key, err)
	}
	b := &body{rc: res.Body, cancel: cancel, idle: s.cfg.Timeout, key: key}
	if res.HashCRC64 != nil && *res.HashCRC64 != "" {
		if want, perr := strconv.ParseUint(*res.HashCRC64, 10, 64); perr == nil {
			b.crc, b.wantCRC = crc64.New(crcTable), want
		}
	}
	return b, nil
}

// Delete 实现 storage.Store：OSS 删除不存在的对象本来就回 204；404（如桶内路径不存在）同样视为成功。
// 桶开了版本控制时只是加删除标记，旧版本由生命周期规则 30 天后清除。
func (s *Store) Delete(ctx context.Context, key string) (err error) {
	defer observe("delete", time.Now(), &err)
	full, err := s.objectKey(key)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	_, err = s.client.DeleteObject(ctx, &oss.DeleteObjectRequest{
		Bucket: oss.Ptr(s.cfg.Bucket),
		Key:    oss.Ptr(full),
	})
	if err != nil {
		if mapped := mapErr("delete", key, err); !errors.Is(mapped, storage.ErrNotFound) {
			return mapped
		}
	}
	return nil
}

// mapErr 把 SDK 错误映射为 storage / 本包的哨兵错误。错误文本里只有业务键、状态码、错误码和 RequestId，没有凭证。
func mapErr(op, key string, err error) error {
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("alioss: %s %s: %w", op, key, err)
	}
	var se *oss.ServiceError
	if errors.As(err, &se) {
		switch {
		case se.StatusCode == http.StatusNotFound && (se.Code == "NoSuchKey" || se.Code == ""):
			return storage.ErrNotFound
		case se.StatusCode == http.StatusNotFound:
			// NoSuchBucket 等：配置错误，不能当成对象不存在。
			return fmt.Errorf("alioss: %s %s: %d %s (RequestId %s): %w", op, key, se.StatusCode, se.Code, se.RequestID, ErrForbidden)
		case se.StatusCode == http.StatusForbidden || se.StatusCode == http.StatusUnauthorized:
			return fmt.Errorf("alioss: %s %s: %d %s (RequestId %s): %w", op, key, se.StatusCode, se.Code, se.RequestID, ErrForbidden)
		case se.StatusCode >= 500 || se.StatusCode == http.StatusTooManyRequests || se.StatusCode == http.StatusRequestTimeout:
			return fmt.Errorf("alioss: %s %s: %d %s (RequestId %s): %w", op, key, se.StatusCode, se.Code, se.RequestID, ErrUnavailable)
		default:
			return fmt.Errorf("alioss: %s %s: %d %s (RequestId %s)", op, key, se.StatusCode, se.Code, se.RequestID)
		}
	}
	// 超时、连接错误、CRC 不一致等客户端侧错误。
	return fmt.Errorf("alioss: %s %s: %w: %w", op, key, ErrUnavailable, err)
}

// ---- 上传缓冲 ----

type buffered struct {
	mem    []byte
	file   *os.File
	size   int64
	sha256 string
	md5    string
}

func (b *buffered) reader() io.Reader {
	if b.file != nil {
		// SectionReader 是 io.ReadSeeker，SDK 重试时会 Seek 回起点。
		return io.NewSectionReader(b.file, 0, b.size)
	}
	return bytes.NewReader(b.mem)
}

func (b *buffered) close() {
	if b.file != nil {
		name := b.file.Name()
		_ = b.file.Close()
		_ = os.Remove(name)
		b.file = nil
	}
}

// bufferBody 读完 r（最多 limit+1 字节），超过 limit 返回 ErrTooLarge；超过 spill 字节时改写临时文件。
func bufferBody(ctx context.Context, r io.Reader, limit, spill int64, dir string) (*buffered, error) {
	hs, hm := sha256.New(), md5.New()
	src := io.TeeReader(&ctxReader{ctx: ctx, r: io.LimitReader(r, limit+1)}, io.MultiWriter(hs, hm))
	out := &buffered{}

	var mem bytes.Buffer
	n, err := io.Copy(&mem, io.LimitReader(src, spill+1))
	if err != nil {
		return nil, err
	}
	if n > spill {
		f, err := os.CreateTemp(dir, "alioss-put-*") // 0600
		if err != nil {
			return nil, fmt.Errorf("alioss: 创建临时文件失败: %w", err)
		}
		out.file = f
		if _, err := f.Write(mem.Bytes()); err != nil {
			out.close()
			return nil, err
		}
		m, err := io.Copy(f, src)
		if err != nil {
			out.close()
			return nil, err
		}
		n += m
	} else {
		out.mem = mem.Bytes()
	}
	if n > limit {
		out.close()
		return nil, storage.ErrTooLarge
	}
	out.size = n
	out.sha256 = hex.EncodeToString(hs.Sum(nil))
	out.md5 = base64.StdEncoding.EncodeToString(hm.Sum(nil))
	return out, nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// ---- 下载正文 ----

var crcTable = crc64.MakeTable(crc64.ECMA) // OSS 用 CRC-64/ECMA-182（与 SDK 相同）

type body struct {
	rc     io.ReadCloser
	cancel context.CancelFunc
	idle   time.Duration
	key    string

	crc     hash.Hash64
	wantCRC uint64

	once  sync.Once
	timer *time.Timer
	mu    sync.Mutex
}

func (b *body) Read(p []byte) (int, error) {
	b.mu.Lock()
	if b.timer == nil {
		b.timer = time.AfterFunc(b.idle, b.cancel)
	} else {
		b.timer.Reset(b.idle)
	}
	b.mu.Unlock()
	n, err := b.rc.Read(p)
	b.mu.Lock()
	b.timer.Stop()
	b.mu.Unlock()
	if n > 0 && b.crc != nil {
		_, _ = b.crc.Write(p[:n])
	}
	if errors.Is(err, io.EOF) && b.crc != nil && b.crc.Sum64() != b.wantCRC {
		readErrors.Inc()
		return n, fmt.Errorf("alioss: get %s: CRC64 不一致: %w", b.key, ErrUnavailable)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return n, fmt.Errorf("alioss: get %s: %w: %w", b.key, ErrUnavailable, err)
	}
	return n, err
}

func (b *body) Close() error {
	var err error
	b.once.Do(func() {
		err = b.rc.Close()
		b.cancel()
	})
	return err
}
