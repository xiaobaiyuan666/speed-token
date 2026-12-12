package notify

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"net/textproto"
	"net/url"
	"strings"
	"time"
)

// 通过 SMTP 发送邮件。阿里云邮件推送可使用 smtpdm.aliyun.com，端口 25、80 或 465（SSL）。
// 只用 465（SSL 直连加密）：25 在多数云服务器上被封，80 是明文、SMTP 密码会以明文传输，所以都不提供。
// 生产环境业务层没有直接出网，经业务出站代理（egress-biz，squid）的 CONNECT 隧道到 smtpdm.aliyun.com:465（squid 只对这个主机放行 465）。
// 用户名即发信地址，密码是邮件推送控制台给发信地址设置的 SMTP 密码。

// SMTPPort 是唯一支持的端口（SSL 加密）。
const SMTPPort = "465"

// DefaultSMTPHost 是阿里云邮件推送的 SMTP 服务地址。
const DefaultSMTPHost = "smtpdm.aliyun.com"

// SMTPConfig 是 SMTP 发件配置。
type SMTPConfig struct {
	Host      string // 默认 smtpdm.aliyun.com
	User      string // 发信地址（也是 From）
	Password  string
	FromAlias string
	Proxy     string // 业务出站代理（http://host:port）；空 = 直连（开发环境）
	Timeout   time.Duration
	// Dial 测试注入：返回已建立 TLS 的连接；为空时按 Proxy 建隧道再 TLS 握手
	Dial func(ctx context.Context) (net.Conn, error)
}

// SMTPEmail 是 SMTP 发件适配器。
type SMTPEmail struct {
	cfg SMTPConfig
	now func() time.Time
}

// NewSMTPEmail 校验配置并构造适配器（不建连接）。
func NewSMTPEmail(cfg SMTPConfig) (*SMTPEmail, error) {
	if cfg.Host == "" {
		cfg.Host = DefaultSMTPHost
	}
	if cfg.FromAlias == "" {
		cfg.FromAlias = "SpeedToken"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	if !emailAddrRe.MatchString(cfg.User) {
		return nil, errors.New("「发信地址」格式不对")
	}
	if cfg.Password == "" {
		return nil, errors.New("缺少「SMTP 密码」")
	}
	if strings.ContainsAny(cfg.Host, "/:@ ") {
		return nil, errors.New("「SMTP 服务地址」格式不对")
	}
	if strings.ContainsAny(cfg.FromAlias, "\r\n") {
		return nil, errors.New("「发信人昵称」不能含换行")
	}
	if cfg.Proxy != "" {
		if u, err := url.Parse(cfg.Proxy); err != nil || u.Host == "" {
			return nil, errors.New("notify: 出站代理地址无法解析")
		}
	}
	return &SMTPEmail{cfg: cfg, now: time.Now}, nil
}

// Name 是渠道名。
func (s *SMTPEmail) Name() string { return "aliyun_smtp" }

func (s *SMTPEmail) dial(ctx context.Context) (net.Conn, error) {
	if s.cfg.Dial != nil {
		return s.cfg.Dial(ctx)
	}
	addr := net.JoinHostPort(s.cfg.Host, SMTPPort)
	d := &net.Dialer{Timeout: s.cfg.Timeout}
	var raw net.Conn
	var err error
	if s.cfg.Proxy == "" {
		raw, err = d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, errors.New("连接 SMTP 服务失败（网络或超时）")
		}
	} else {
		pu, _ := url.Parse(s.cfg.Proxy)
		raw, err = d.DialContext(ctx, "tcp", pu.Host)
		if err != nil {
			return nil, errors.New("连接业务出站代理失败")
		}
		if dl, ok := ctx.Deadline(); ok {
			_ = raw.SetDeadline(dl)
		}
		req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: addr}, Host: addr, Header: http.Header{}}
		if err := req.Write(raw); err != nil {
			raw.Close()
			return nil, errors.New("经业务出站代理建立 SMTP 隧道失败")
		}
		br := bufio.NewReader(raw)
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			raw.Close()
			return nil, errors.New("经业务出站代理建立 SMTP 隧道失败")
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			raw.Close()
			return nil, fmt.Errorf("业务出站代理拒绝连接 SMTP 服务（HTTP %d，检查出站白名单是否放行 %s:465）", resp.StatusCode, s.cfg.Host)
		}
		if br.Buffered() > 0 { // 代理不会在 200 之后先发数据；有就是协议错乱
			raw.Close()
			return nil, errors.New("业务出站代理返回了多余数据")
		}
	}
	tc := tls.Client(raw, &tls.Config{ServerName: s.cfg.Host, MinVersion: tls.VersionTLS12})
	if err := tc.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, errors.New("SMTP 服务 TLS 握手失败")
	}
	return tc, nil
}

// SendEmail 发一封纯文本邮件。5xx（地址被拒、认证失败等）不重试。
func (s *SMTPEmail) SendEmail(ctx context.Context, msg EmailMsg) (string, error) {
	if !emailAddrRe.MatchString(msg.To) {
		return "", ErrEmailPermanent{errors.New("收件地址格式不对")}
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	conn, err := s.dial(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	c, err := smtp.NewClient(conn, s.cfg.Host)
	if err != nil {
		return "", errors.New("SMTP 服务握手失败")
	}
	defer c.Close()
	if err := c.Auth(smtp.PlainAuth("", s.cfg.User, s.cfg.Password, s.cfg.Host)); err != nil {
		return "", smtpErr("SMTP 登录失败（检查发信地址与 SMTP 密码）", err)
	}
	if err := c.Mail(s.cfg.User); err != nil {
		return "", smtpErr("发信地址被拒绝", err)
	}
	if err := c.Rcpt(msg.To); err != nil {
		return "", smtpErr("收件地址被拒绝", err)
	}
	wc, err := c.Data()
	if err != nil {
		return "", smtpErr("SMTP 服务拒绝发送", err)
	}
	id := s.messageID()
	if _, err := wc.Write(s.build(msg, id)); err != nil {
		return "", errors.New("写入邮件内容失败")
	}
	if err := wc.Close(); err != nil {
		return "", smtpErr("SMTP 服务拒绝邮件", err)
	}
	_ = c.Quit()
	return id, nil
}

func (s *SMTPEmail) messageID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	dom := s.cfg.User[strings.LastIndexByte(s.cfg.User, '@')+1:]
	return "<" + hex.EncodeToString(b) + "@" + dom + ">"
}

// build 组装 RFC 5322 邮件：主题与昵称按 RFC 2047 编码，正文 UTF-8 + base64（每行 76 字符）。
func (s *SMTPEmail) build(msg EmailMsg, id string) []byte {
	var b strings.Builder
	hdr := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	hdr("From", mime.BEncoding.Encode("UTF-8", s.cfg.FromAlias)+" <"+s.cfg.User+">")
	hdr("To", "<"+msg.To+">")
	hdr("Subject", mime.BEncoding.Encode("UTF-8", strings.NewReplacer("\r", " ", "\n", " ").Replace(msg.Subject)))
	hdr("Date", s.now().Format(time.RFC1123Z))
	hdr("Message-ID", id)
	hdr("MIME-Version", "1.0")
	hdr("Content-Type", "text/plain; charset=UTF-8")
	hdr("Content-Transfer-Encoding", "base64")
	b.WriteString("\r\n")
	enc := base64.StdEncoding.EncodeToString([]byte(msg.Text))
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
	return []byte(b.String())
}

// smtpErr 把服务端拒绝转成给运营看的说明（不带服务端原文）；5xx 不重试。
func smtpErr(msg string, err error) error {
	var te *textproto.Error
	if errors.As(err, &te) {
		e := fmt.Errorf("%s（SMTP %d）", msg, te.Code)
		if te.Code >= 500 {
			return ErrEmailPermanent{e}
		}
		return e
	}
	return errors.New(msg + "（网络或超时）")
}
