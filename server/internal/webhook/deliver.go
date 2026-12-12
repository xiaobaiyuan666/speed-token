package webhook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/netguard"
	"speedtoken/server/internal/platform/outbox"
)

// ValidateURL 校验买家填的 Webhook 地址。dev 为真（开发 / 测试环境）时另放行 http 与本机回环地址。
// 主机名在这里不解析（解析结果会变），实际连接的 IP 在投递建连时由 safeDialer 再查。
func ValidateURL(raw string, dev bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("请填写 Webhook 地址")
	}
	if len(raw) > MaxURLLen {
		return "", fmt.Errorf("地址最长 %d 个字符", MaxURLLen)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return "", errors.New("地址格式不对，应形如 https://example.com/hooks/speedtoken")
	}
	if u.User != nil {
		return "", errors.New("地址里不能带用户名密码")
	}
	if u.Fragment != "" {
		return "", errors.New("地址里不能带 # 片段")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !dev {
			return "", errors.New("Webhook 地址必须是 https")
		}
	default:
		return "", errors.New("Webhook 地址必须是 https")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return "", errors.New("地址缺少主机名")
	}
	if a, err := netip.ParseAddr(host); err == nil {
		if blockedAddr(a, dev) {
			return "", errors.New("不能填内网、本机或保留地址")
		}
	} else if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		if !(dev && (host == "localhost" || strings.HasSuffix(host, ".localhost"))) {
			return "", errors.New("不能填内网、本机或保留地址")
		}
	} else if !strings.Contains(host, ".") && !dev {
		return "", errors.New("请填写完整的公网域名")
	}
	return u.String(), nil
}

// blockedAddr：netguard 的禁止网段（私网、回环、链路本地含云元数据地址、CGNAT、保留段等）；开发环境放行回环地址。
func blockedAddr(a netip.Addr, dev bool) bool {
	a = a.WithZone("")
	if dev && a.Unmap().IsLoopback() {
		return false
	}
	return netguard.Forbidden(a)
}

// errBlockedDial 是建连时目标 IP 落在禁止网段。
var errBlockedDial = errors.New("目标地址解析到内网或保留地址，已拒绝")

// Client 返回投递用的 http.Client：超时 timeout、不跟随重定向、不读环境代理，建连前按实际 IP 做 SSRF 检查。
func Client(timeout time.Duration, dev bool) *http.Client {
	hc, _ := ClientVia(timeout, dev, "")
	return hc
}

// ClientVia 同 Client；proxy 非空时经该 CONNECT 代理投递（生产 = egress 的买家 Webhook 出口 ST_WEBHOOK_PROXY，
// worker 只在内部网络、没有直连公网的路由，原来生产里 Webhook 一条都发不出去）。
// 走代理时只允许拨代理本身，目标的 SSRF 检查（逐 IP 查禁止网段、按校验过的 IP 拨号）由代理做——本地拨号回调只能看到代理地址；
// 代理之外的地址照旧按实际 IP 检查（不会出现，兜底）。
func ClientVia(timeout time.Duration, dev bool, proxy string) (*http.Client, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	var proxyURL *url.URL
	if proxy = strings.TrimSpace(proxy); proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil || u.Scheme != "http" || u.Host == "" {
			return nil, fmt.Errorf("webhook: ST_WEBHOOK_PROXY 应形如 http://egress-upstream:4752")
		}
		proxyURL = u
	}
	d := &net.Dialer{Timeout: timeout, Control: func(network, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return errBlockedDial
		}
		a, err := netip.ParseAddr(host)
		if err != nil || blockedAddr(a, dev) {
			return errBlockedDial
		}
		return nil
	}}
	tr := &http.Transport{Proxy: nil, DialContext: d.DialContext, TLSHandshakeTimeout: timeout, ResponseHeaderTimeout: timeout,
		MaxIdleConns: 8, IdleConnTimeout: 60 * time.Second, DisableCompression: true}
	if proxyURL != nil {
		proxyAddr := proxyURL.Host
		if proxyURL.Port() == "" {
			proxyAddr = net.JoinHostPort(proxyURL.Hostname(), "80")
		}
		plain := &net.Dialer{Timeout: timeout}
		tr.Proxy = http.ProxyURL(proxyURL)
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr == proxyAddr {
				return plain.DialContext(ctx, network, addr)
			}
			return d.DialContext(ctx, network, addr)
		}
	}
	return &http.Client{Transport: tr, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

// Sender 是 webhook.deliver 的处理函数。
type Sender struct {
	DB     db.Beginner
	Q      db.Querier
	HC     *http.Client
	Dev    bool
	Secret func(salt []byte) (string, error)
	Now    func() time.Time
}

// result 是一次尝试的结果。
type result struct {
	status    int
	err       string
	duration  time.Duration
	permanent bool
}

func (s *Sender) post(ctx context.Context, rawURL, secret, event, deliveryID string, body []byte) result {
	if _, err := ValidateURL(rawURL, s.Dev); err != nil {
		return result{err: err.Error(), permanent: true}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		return result{err: "请求构造失败", permanent: true}
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", "SpeedToken-Webhook/1")
	req.Header.Set(EventHdr, event)
	req.Header.Set(DeliveryHdr, deliveryID)
	req.Header.Set(SignatureHdr, Sign(secret, s.Now(), body))
	start := time.Now()
	resp, err := s.HC.Do(req)
	dur := time.Since(start)
	if err != nil {
		msg := "网络错误或超时"
		if errors.Is(err, errBlockedDial) {
			return result{err: errBlockedDial.Error(), duration: dur, permanent: true}
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			msg = "超时（5 秒内没有响应）"
		}
		return result{err: msg, duration: dur}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, deliveryLimit))
	r := result{status: resp.StatusCode, duration: dur}
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		r.err, r.permanent = fmt.Sprintf("HTTP %d：不跟随重定向，请填写最终地址", resp.StatusCode), true
	case resp.StatusCode == 408 || resp.StatusCode == 429 || resp.StatusCode >= 500:
		r.err = fmt.Sprintf("HTTP %d", resp.StatusCode)
	default:
		r.err, r.permanent = fmt.Sprintf("HTTP %d", resp.StatusCode), true
	}
	return r
}

// Handle 投递一条（outbox 处理函数）。地址已删除或停用时记「跳过」并成功返回；失败时更新投递记录后返回错误交给 outbox 重试。
func (s *Sender) Handle(ctx context.Context, t outbox.Task) error {
	did, err := ids.Parse(KindDelivery, t.ObjectID)
	if err != nil {
		return outbox.Permanent(err)
	}
	var (
		status        int16
		event, rawURL string
		payload, salt []byte
		enabled       bool
		deleted       bool
	)
	err = s.Q.QueryRow(ctx, `SELECT d.status, d.event, d.payload, w.url, w.secret_salt, w.enabled, w.deleted_at IS NOT NULL
		FROM webhook_deliveries d JOIN buyer_webhooks w ON w.id = d.webhook_id WHERE d.id = $1`, did).
		Scan(&status, &event, &payload, &rawURL, &salt, &enabled, &deleted)
	if db.IsNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if status == DeliverySent || status == DeliverySkipped {
		return nil
	}
	if deleted || (!enabled && event != EventTest) {
		_, err := s.Q.Exec(ctx, `UPDATE webhook_deliveries SET status = $2, last_error = $3, last_try_at = now() WHERE id = $1`,
			did, DeliverySkipped, "地址已停用或删除，未投递")
		return err
	}
	// 拿不到签名密钥时也要把投递记录收口，否则 outbox 放弃后投递行一直停在「待投递」、重新投递又只认失败 / 跳过。
	//   - 盐长度不对是永久错误（数据损坏）：直接记失败；
	//   - 服务端密钥未配置：留给 outbox 重试（运维配置后自动补发），用完本模块的 MaxAttempts 次后记失败。
	permanentSalt := len(salt) != saltBytes
	secret, err := "", error(nil)
	if permanentSalt {
		err = errors.New("签名密钥盐损坏")
	} else {
		secret, err = s.Secret(salt)
	}
	if err != nil {
		if !permanentSalt && t.Attempts < MaxAttempts {
			return err
		}
		msg := "无法生成签名密钥（服务端密钥未配置），未投递"
		if permanentSalt {
			msg = "签名密钥数据损坏，未投递"
		}
		if _, e := s.Q.Exec(ctx, `UPDATE webhook_deliveries SET status = $2, last_error = $3, last_try_at = now() WHERE id = $1`,
			did, DeliveryFailed, msg); e != nil {
			return e
		}
		return outbox.Permanent(fmt.Errorf("webhook: %s: %w", msg, err))
	}
	r := s.post(ctx, rawURL, secret, event, t.ObjectID, payload)
	final := r.err == "" || r.permanent || t.Attempts >= MaxAttempts
	st := DeliveryPending
	switch {
	case r.err == "":
		st = DeliverySent
	case final:
		st = DeliveryFailed
	}
	var httpStatus any
	if r.status != 0 {
		httpStatus = r.status
	}
	if _, err := s.Q.Exec(ctx, `UPDATE webhook_deliveries SET status = $2::smallint, attempts = attempts + 1, http_status = $3, last_error = NULLIF($4, ''),
		duration_ms = $5, last_try_at = now(), delivered_at = CASE WHEN $2::smallint = 2 THEN now() ELSE delivered_at END WHERE id = $1`,
		did, st, httpStatus, r.err, int(r.duration.Milliseconds())); err != nil {
		return err
	}
	if r.err == "" {
		return nil
	}
	if final {
		return outbox.Permanent(errors.New("webhook: " + r.err))
	}
	return errors.New("webhook: " + r.err)
}
