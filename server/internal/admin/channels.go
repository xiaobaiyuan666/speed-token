package admin

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/botwebhook"
	"speedtoken/server/internal/platform/chancfg"
	"speedtoken/server/internal/platform/chancfg/chanbuild"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/moderation"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/redisx"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/report"
)

// 「渠道与告警在后台配置」：管理端「系统设置 › 渠道与站点」（超管）。
//
//	GET  /api/admin/channels               全部渠道：配置结构、非密钥字段的当前值、各密钥字段是否已设置（不返回任何密钥）、本进程状态
//	PUT  /api/admin/channels/{code}        保存：{enabled, values, secrets: {字段: 新值}, clear_secrets: [字段], reason}
//	                                       打开渠道时先按「保存后的配置」试构造客户端（加载私钥、证书、核对格式），失败不保存
//	POST /api/admin/channels/{code}/reveal 查看一个已保存的密钥：
//	                                       {field, otp} 每次都要当场输入两步验证码（同一时间步只能用一次），失败 5 次锁 15 分钟，
//	                                       每小时最多 20 次；审计只记渠道与字段名；响应 no-store，不进日志
//	POST /api/admin/channels/{code}/test   测试已保存的配置：短信发一条验证码到 phone；机器人发一条测试消息（target）；
//	                                       邮件发一封到 to；护栏送检一句「你好」；支付只加载密钥证书（不下单；提示语里的真实验证金额取系统设置 recharge_min 单笔下限，默认 ¥10）
//
// 密钥只写不读：审计只记字段名（secrets_set / secrets_cleared），日志不打明文；保存后本进程立即生效，worker 最长 30 秒。

// 渠道配置在通用设置列表里只读：改动只能走 PUT /api/admin/channels/{code}（完整校验、保存前试构造、密钥另存）。
func init() {
	for _, sp := range chancfg.Specs {
		readOnlyKeys[sp.SettingsKey] = "在「系统设置 › 渠道与站点」里配置（密钥加密保存，保存前核对配置）"
	}
}

// channelEnvHints 是 api 进程里能看出「环境变量配了这个渠道」的变量（邮件在 worker、告警原来在 Alertmanager，api 看不出）。
var channelEnvHints = map[string]string{
	chancfg.SMS: "ST_SMS_PROVIDER", chancfg.Wechat: "ST_PAY_WECHAT_MCH_ID", chancfg.Alipay: "ST_PAY_ALIPAY_APP_ID",
	chancfg.Guard: "ST_MODERATION_PROVIDER",
}

type channelSecretDTO struct {
	Set       bool       `json:"set"`
	UpdatedAt *time.Time `json:"updated_at"`
}

type channelDTO struct {
	chancfg.Spec
	Enabled bool                        `json:"enabled"`
	Values  map[string]string           `json:"values"`
	Secrets map[string]channelSecretDTO `json:"secrets"`
	// Source 是本进程现在用的配置来源：db（后台配置）、env（环境变量）、none（未接入）；站点信息恒为 db
	Source string `json:"source"`
	// SourceLabel 是「当前生效来源」的正式名称：后台配置 / 环境变量 / 未配置（渠道卡片直接显示）
	SourceLabel string `json:"source_label"`
	// EnvConfigured：本进程另有按环境变量构造的客户端。后台生效时它是备用：后台关闭或配置不可用会回落到它
	EnvConfigured bool       `json:"env_configured"`
	Error         string     `json:"error"` // 后台打开了却用不了的原因（不含密钥）
	UpdatedAt     *time.Time `json:"updated_at"`
	UpdatedBy     *string    `json:"updated_by"`
}

func (h *handler) chanEnv() chanbuild.Env { return chanbuild.EnvFrom(os.Getenv, h.d.Log) }

func (h *handler) devMode() bool { return h.d.Config != nil && h.d.Config.IsDev() }

// buildChannel 试构造渠道客户端（本地校验，不发请求），返回给测试用的对象。
func (h *handler) buildChannel(sp chancfg.Spec, c chancfg.Config) (any, error) {
	env := h.chanEnv()
	switch sp.Code {
	case chancfg.SMS:
		return chanbuild.SMS(c, env)
	case chancfg.Wechat:
		return chanbuild.Wechat(c, env)
	case chancfg.Alipay:
		return chanbuild.Alipay(c, env)
	case chancfg.Guard:
		return chanbuild.Guard(c, env)
	case chancfg.Email:
		return notify.EmailFromChannel(c, env.Proxy)
	case chancfg.Robots:
		if err := botwebhook.Validate(c.Get("alert_kind"), c.Get("alert_url"), h.devMode()); err != nil {
			return nil, fmt.Errorf("值班群机器人：%v", err)
		}
		fk, fu := c.Get("finance_kind"), c.Get("finance_url")
		if (fk == "") != (fu == "") {
			return nil, errors.New("财务群机器人的种类和地址要么都填、要么都不填")
		}
		if err := botwebhook.Validate(fk, fu, h.devMode()); err != nil {
			return nil, fmt.Errorf("财务群机器人：%v", err)
		}
		return nil, nil
	case chancfg.SiteInfo:
		return nil, validSiteInfo(c)
	case chancfg.AlipayCertify:
		// 没有自己的密钥，复用「支付宝」；这里只校验跳回页面，能不能发起看「支付宝」是否已配置并打开（渠道状态里显示）
		if v := c.Get("return_url"); v != "" && !strings.HasPrefix(v, "https://") && !(h.devMode() && strings.HasPrefix(v, "http://")) {
			return nil, errors.New("「刷脸完成跳回页面」必须是 https 地址")
		}
		return nil, nil
	}
	return nil, fmt.Errorf("未知渠道 %s", sp.Code)
}

var siteNoRe = regexp.MustCompile(`^[\p{Han}A-Za-z0-9（）()\-－—_ 号]*$`)

func validSiteInfo(c chancfg.Config) error {
	for _, k := range []string{"icp_no", "psb_no", "vats_no"} {
		if v := c.Get(k); len([]rune(v)) > 60 || !siteNoRe.MatchString(v) {
			f, _ := mustSpec(chancfg.SiteInfo).Field(k)
			return fmt.Errorf("「%s」只能是汉字、字母、数字和 - ，最多 60 字", f.Label)
		}
	}
	for _, k := range []string{"license_url", "rules_url"} {
		v := c.Get(k)
		if v == "" {
			continue
		}
		f, _ := mustSpec(chancfg.SiteInfo).Field(k)
		if strings.HasPrefix(v, "/") && !strings.HasPrefix(v, "//") {
			continue
		}
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
			return fmt.Errorf("「%s」要填 http(s) 地址或以 / 开头的站内路径", f.Label)
		}
	}
	return nil
}

func mustSpec(code string) chancfg.Spec {
	sp, _ := chancfg.SpecOf(code)
	return sp
}

func (h *handler) channelView(ctx context.Context, q db.Querier, sp chancfg.Spec) (channelDTO, error) {
	out := channelDTO{Spec: sp, Values: map[string]string{}, Secrets: map[string]channelSecretDTO{}, Source: "none"}
	var raw []byte
	var by *int64
	var at time.Time
	err := q.QueryRow(ctx, `SELECT value, updated_by, updated_at FROM system_settings WHERE key = $1`, sp.SettingsKey).Scan(&raw, &by, &at)
	if err != nil && !db.IsNoRows(err) {
		return out, err
	}
	if err == nil {
		at = at.UTC()
		out.UpdatedAt = &at
		if by != nil {
			out.UpdatedBy = staffRef(*by)
		}
		var m map[string]json.RawMessage
		_ = json.Unmarshal(raw, &m)
		_ = json.Unmarshal(m["enabled"], &out.Enabled)
		for _, f := range sp.Fields {
			if f.Secret {
				continue
			}
			var s string
			_ = json.Unmarshal(m[f.Name], &s)
			out.Values[f.Name] = s
		}
	}
	if !sp.HasEnabled {
		out.Enabled = true
	}
	states, err := h.d.Channels.SecretStates(ctx, q, sp.Code)
	if err != nil {
		return out, err
	}
	for k, v := range states {
		out.Secrets[k] = channelSecretDTO{Set: v.Set, UpdatedAt: v.UpdatedAt}
	}
	if sp.Code == chancfg.SiteInfo {
		out.Source, out.SourceLabel = "db", channelSourceLabel("db")
		return out, nil
	}
	if out.Enabled {
		c, err := h.d.Channels.Load(ctx, sp.Code)
		switch {
		case err != nil:
			out.Error = "读配置失败"
		case len(c.Problems) > 0:
			out.Error = strings.Join(c.Problems, "；")
		default:
			if _, err := h.buildChannel(sp, c); err != nil {
				out.Error = err.Error()
			} else {
				out.Source = "db"
			}
		}
	}
	// 环境变量版本的客户端以装配层登记的为准（启动时按环境变量构造出来了才算）；没登记过（开发环境、测试）时按变量推断
	if on, known := h.d.Channels.EnvFallback(sp.Code); known {
		out.EnvConfigured = on
	} else if k := channelEnvHints[sp.Code]; k != "" && strings.TrimSpace(os.Getenv(k)) != "" && strings.TrimSpace(os.Getenv(k)) != "none" {
		out.EnvConfigured = true
	}
	if out.Source == "none" && out.EnvConfigured {
		out.Source = "env"
	}
	out.SourceLabel = channelSourceLabel(out.Source)
	return out, nil
}

// channelSourceLabel 是「当前生效来源」的正式名称。
func channelSourceLabel(src string) string {
	switch src {
	case "db":
		return "后台配置"
	case "env":
		return "环境变量"
	}
	return "未配置"
}

// GET /api/admin/channels
func (h *handler) getChannels(w http.ResponseWriter, r *http.Request) error {
	if h.d.Channels == nil {
		return httpx.E(httpx.CodeUnavailable, "本进程没有接后台渠道配置")
	}
	items := make([]channelDTO, 0, len(chancfg.Specs))
	for _, sp := range chancfg.Specs {
		v, err := h.channelView(r.Context(), h.d.DB, sp)
		if err != nil {
			return err
		}
		items = append(items, v)
	}
	httpx.OK(w, map[string]any{"items": items})
	return nil
}

type channelPutReq struct {
	Enabled      *bool             `json:"enabled"`
	Values       map[string]string `json:"values"`
	Secrets      map[string]string `json:"secrets"`
	ClearSecrets []string          `json:"clear_secrets"`
	Reason       string            `json:"reason"`
}

func validationErr(err error) error {
	var ve *chancfg.ValidationError
	if errors.As(err, &ve) {
		return httpx.BadRequest(ve.Msg)
	}
	if errors.Is(err, chancfg.ErrNoChannelKey) {
		return httpx.E(httpx.CodeUnavailable, err.Error())
	}
	return err
}

// PUT /api/admin/channels/{code}
func (h *handler) putChannel(w http.ResponseWriter, r *http.Request) error {
	sp, ok := chancfg.SpecOf(r.PathValue("code"))
	if !ok {
		return httpx.NotFound("没有这个渠道")
	}
	if h.d.Channels == nil {
		return httpx.E(httpx.CodeUnavailable, "本进程没有接后台渠道配置")
	}
	var req channelPutReq
	if err := httpx.ReadJSON(w, r, &req, 256<<10); err != nil {
		return err
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "修改" + sp.Title + "配置"
	}
	if len([]rune(reason)) > 500 {
		return httpx.BadRequest("修改原因不能超过 500 字")
	}
	ctx := r.Context()
	cur, err := h.d.Channels.LoadOwn(ctx, sp.Code) // 只改渠道自己的字段；统一凭证只在检查必填与试构造时补
	if err != nil {
		return err
	}
	ch := chancfg.Change{Enabled: cur.Enabled, Values: req.Values, SetSecrets: req.Secrets, ClearSecrets: req.ClearSecrets}
	if req.Enabled != nil {
		ch.Enabled = *req.Enabled
	}
	if ch.Values == nil { // 没传 values = 非密钥字段不变
		ch.Values = map[string]string{}
		for k, v := range cur.Values {
			ch.Values[k] = v
		}
	}
	norm, err := chancfg.Normalize(sp, ch)
	if err != nil {
		return validationErr(err)
	}
	cand, err := chancfg.Candidate(sp, cur, norm, h.d.Channels.Resolver(ctx))
	if err != nil {
		return validationErr(err)
	}
	if norm.Enabled || sp.Code == chancfg.SiteInfo {
		if _, err := h.buildChannel(sp, cand); err != nil {
			return httpx.BadRequest(sp.Title + "配置有误，未保存：" + err.Error())
		}
	}
	me := staffOf(r)
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		var before []byte
		if err := tx.QueryRow(ctx, `SELECT value FROM system_settings WHERE key = $1 FOR UPDATE`, sp.SettingsKey).Scan(&before); err != nil {
			if db.IsNoRows(err) {
				return fmt.Errorf("缺少系统设置 %s（迁移 20261129000201_admin_channels.sql 未执行）", sp.SettingsKey)
			}
			return err
		}
		if err := h.d.Channels.Save(ctx, tx, sp, norm, me.SubjectID); err != nil {
			return err
		}
		set := make([]string, 0, len(norm.SetSecrets))
		for _, f := range sp.SecretFields() {
			if _, ok := norm.SetSecrets[f]; ok {
				set = append(set, f)
			}
		}
		cleared := append([]string{}, norm.ClearSecrets...)
		return audit.Write(ctx, tx, audit.Entry{Action: "settings.channel_update", ObjectType: "system_setting", ObjectID: sp.SettingsKey,
			Before: map[string]any{"value": json.RawMessage(before)},
			After: map[string]any{"value": chancfg.ValuesJSON(sp, norm.Enabled, norm.Values), "secrets_set": set, "secrets_cleared": cleared,
				"reason": reason}})
	})
	if err != nil {
		return validationErr(err)
	}
	h.d.Channels.Invalidate()
	v, err := h.channelView(ctx, h.d.DB, sp)
	if err != nil {
		return err
	}
	httpx.OK(w, v)
	return nil
}

type channelTestReq struct {
	Phone  string `json:"phone"`  // 短信
	To     string `json:"to"`     // 邮件
	Target string `json:"target"` // 机器人：alert / finance / staff
}

// testDailyMax 是每个渠道每天的测试次数上限（防误点刷短信、刷邮件）。
const testDailyMax = 20

// POST /api/admin/channels/{code}/test：测试已保存的配置。
func (h *handler) testChannel(w http.ResponseWriter, r *http.Request) error {
	sp, ok := chancfg.SpecOf(r.PathValue("code"))
	if !ok || !sp.Testable {
		return httpx.NotFound("这个渠道没有测试")
	}
	if h.d.Channels == nil {
		return httpx.E(httpx.CodeUnavailable, "本进程没有接后台渠道配置")
	}
	var req channelTestReq
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	ctx := r.Context()
	if h.d.Redis != nil {
		n, err := redisx.CountWindow(ctx, h.d.Redis, redisx.Key("admin", "chantest", sp.Code, time.Now().UTC().Format("20060102")), 25*time.Hour)
		if err == nil && n > testDailyMax {
			return httpx.E(httpx.CodeTooManyRequests, fmt.Sprintf("今天测试次数已达 %d 次，明天再试", testDailyMax))
		}
	}
	c, err := h.d.Channels.Load(ctx, sp.Code)
	if err != nil {
		return err
	}
	if len(c.Problems) > 0 {
		return httpx.BadRequest(strings.Join(c.Problems, "；"))
	}
	msg, testErr := h.runChannelTest(ctx, sp, c, req)
	result := "ok"
	if testErr != nil {
		result = "failed"
	}
	if err := audit.Write(ctx, h.d.DB, audit.Entry{Action: "settings.channel_test", ObjectType: "system_setting", ObjectID: sp.SettingsKey,
		After: map[string]any{"result": result, "target": req.Target}}); err != nil {
		return err
	}
	if testErr != nil {
		var he *httpx.Error
		if errors.As(testErr, &he) {
			return testErr
		}
		return httpx.BadRequest("测试失败：" + testErr.Error())
	}
	httpx.OK(w, map[string]any{"ok": true, "message": msg})
	return nil
}

// rechargeMin 读单笔充值下限（与 payment.Service 下单校验同一个设置 recharge_min），读不到或不合法时按默认 ¥10。
func (h *handler) rechargeMin(ctx context.Context) money.Micros {
	const def = 10_000_000
	if h.d.Settings == nil {
		return def
	}
	v, err := h.d.Settings.Int64(ctx, settings.RechargeMin)
	if err != nil || v <= 0 {
		return def
	}
	return money.Micros(v)
}

func randomCode() string {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "000000"
	}
	return fmt.Sprintf("%06d", n.Int64())
}

func (h *handler) runChannelTest(ctx context.Context, sp chancfg.Spec, c chancfg.Config, req channelTestReq) (string, error) {
	tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	switch sp.Code {
	case chancfg.SMS:
		phone, err := auth.NormalizePhone(req.Phone)
		if err != nil {
			return "", httpx.BadRequest("请填写接收测试短信的手机号")
		}
		s, err := chanbuild.SMS(c, h.chanEnv())
		if err != nil {
			return "", err
		}
		if err := s.SendCode(tctx, phone, randomCode(), auth.PurposeLogin); err != nil {
			return "", err
		}
		return "已发出一条测试验证码（登录用模板），请查收；收不到时检查签名、模板是否审核通过", nil
	case chancfg.Wechat, chancfg.Alipay:
		if _, err := h.buildChannel(sp, c); err != nil {
			return "", err
		}
		return fmt.Sprintf("密钥与证书加载成功、格式正确（没有下单）。真实可用性请在控制台充值 ¥%s（单笔下限）验证到账，再退款验证原路退回",
			money.FormatYuan(h.rechargeMin(ctx), 2)), nil
	case chancfg.Guard:
		g, err := chanbuild.Guard(c, h.chanEnv())
		if err != nil {
			return "", err
		}
		v, err := g.Check(tctx, moderation.Req{Direction: moderation.DirInput, Text: "你好，这是一条接入测试。"})
		if err != nil {
			return "", err
		}
		return "护栏接口调用成功（建议：" + v.Suggestion + "）。这次调用按次计费", nil
	case chancfg.Email:
		to := strings.TrimSpace(req.To)
		if !strings.Contains(to, "@") || len(to) > 200 {
			return "", httpx.BadRequest("请填写接收测试邮件的邮箱")
		}
		e, err := notify.EmailFromChannel(c, h.chanEnv().Proxy)
		if err != nil {
			return "", err
		}
		if _, err := e.SendEmail(tctx, notify.EmailMsg{To: to, Subject: "SpeedToken 邮件推送测试",
			Text: "这是一封接入测试邮件，收到说明「邮件推送」配置正确。"}); err != nil {
			return "", err
		}
		return "测试邮件已发出，请查收（可能在垃圾邮件里）", nil
	case chancfg.Robots:
		var t report.RobotTarget
		switch req.Target {
		case "", "alert":
			t = report.RobotTarget{Kind: c.Get("alert_kind"), URL: c.Get("alert_url"), Secret: c.Get("alert_secret")}
		case "finance":
			t = report.RobotTarget{Kind: c.Get("finance_kind"), URL: c.Get("finance_url"), Secret: c.Get("finance_secret")}
		case "staff":
			var cfg struct {
				Kind string `json:"kind"`
				URL  string `json:"url"`
			}
			if h.d.Settings != nil {
				_ = h.d.Settings.Get(ctx, "staff_notify_webhook", &cfg)
			}
			t = report.RobotTarget{Kind: cfg.Kind, URL: cfg.URL, Secret: report.StaffRobotSecret(ctx, h.d.Channels, os.Getenv("ST_STAFF_WEBHOOK_SECRET"))}
		default:
			return "", httpx.BadRequest("target 只能是 alert、finance、staff")
		}
		if t.Kind == "" || t.URL == "" {
			return "", httpx.BadRequest("这个机器人还没填种类和地址")
		}
		hc, err := botwebhook.Client(5*time.Second, h.chanEnv().Proxy)
		if err != nil {
			return "", err
		}
		if err := botwebhook.Send(tctx, hc, t.Kind, t.URL, t.Secret, "【SpeedToken】机器人接入测试：收到这条说明配置正确。", time.Now(), h.devMode()); err != nil {
			return "", err
		}
		return "测试消息已发到群里", nil
	}
	return "", httpx.NotFound("这个渠道没有测试")
}

const (
	revealFailMax  = 5
	revealHourMax  = 20
	revealLockTime = 15 * time.Minute
)

type channelRevealReq struct {
	Field string `json:"field"`
	OTP   string `json:"otp"`
}

// POST /api/admin/channels/{code}/reveal：查看一个已保存的密钥（超管，当场两步验证）。
func (h *handler) revealChannelSecret(w http.ResponseWriter, r *http.Request) error {
	sp, ok := chancfg.SpecOf(r.PathValue("code"))
	if !ok {
		return httpx.NotFound("没有这个渠道")
	}
	if h.d.Channels == nil {
		return httpx.E(httpx.CodeUnavailable, "本进程没有接后台渠道配置")
	}
	var req channelRevealReq
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	f, ok := sp.Field(req.Field)
	if !ok || !f.Secret {
		return httpx.BadRequest("没有这个密钥字段")
	}
	ctx := r.Context()
	// 先看有没有可查看的值（不消耗验证码）；是否已设置本来就在 GET 里公开
	c, err := h.d.Channels.LoadOwn(ctx, sp.Code)
	if err != nil {
		return err
	}
	for _, p := range c.Problems {
		if strings.HasPrefix(p, f.Name+" ") {
			return httpx.BadRequest(p)
		}
	}
	v, ok := c.Secrets[f.Name]
	if !ok || v == "" {
		return httpx.NotFound(f.Label + " 未设置")
	}
	if err := h.stepUp(r, req.OTP, sp.SettingsKey, f.Name); err != nil {
		return err
	}
	if err := audit.Write(ctx, h.d.DB, audit.Entry{Action: "settings.channel_secret_reveal", ObjectType: "system_setting", ObjectID: sp.SettingsKey,
		After: map[string]any{"field": f.Name}}); err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.OK(w, map[string]string{"field": f.Name, "value": v})
	return nil
}

// stepUp 是查看密钥前的当场两步验证（同一时间步只能用一次）：连续输错 5 次锁 15 分钟，每小时最多 20 次；
// 输错写审计 settings.channel_secret_reveal_denied（对象 objectID，after 只记 field）。开发环境跳过两步验证时直接通过。
func (h *handler) stepUp(r *http.Request, otp, objectID, field string) error {
	ctx := r.Context()
	me := staffOf(r)
	who := ids.Format(ids.Staff, me.SubjectID)
	failK := redisx.Key("admin", "reveal_fail", who)
	if h.d.Redis != nil {
		if n, err := h.d.Redis.Get(ctx, failK).Int(); err == nil && n >= revealFailMax {
			return httpx.E(httpx.CodeTooManyRequests, "两步验证码连续输错次数过多，请 15 分钟后再试")
		}
		if n, err := redisx.CountWindow(ctx, h.d.Redis, redisx.Key("admin", "reveal", who, time.Now().UTC().Format("2006010215")), 2*time.Hour); err == nil && n > revealHourMax {
			return httpx.E(httpx.CodeTooManyRequests, fmt.Sprintf("每小时最多查看 %d 次，请稍后再试", revealHourMax))
		}
	}
	if !h.skipTOTP {
		st, err := loadStaff(ctx, h.d.DB, "id = $1", me.SubjectID)
		if err != nil {
			return err
		}
		if st == nil || len(st.TOTPEnc) == 0 {
			return httpx.E(httpx.CodeForbidden, "当前后台账号未绑定两步验证，不能查看密钥")
		}
		secret, err := h.openTOTP(ctx, st)
		if err != nil {
			return err
		}
		step, ok := auth.VerifyTOTP(secret, strings.TrimSpace(otp), h.now())
		if ok {
			tag, err := h.d.DB.Exec(ctx, `UPDATE staff SET totp_last_step = $2
				WHERE id = $1 AND status = $3 AND (totp_last_step IS NULL OR totp_last_step < $2)`, st.ID, step, enum.StaffActive)
			if err != nil {
				return err
			}
			ok = tag.RowsAffected() == 1
		}
		if !ok {
			if h.d.Redis != nil {
				if n, _ := h.d.Redis.Incr(ctx, failK).Result(); n == 1 {
					h.d.Redis.Expire(ctx, failK, revealLockTime)
				}
			}
			_ = audit.Write(ctx, h.d.DB, audit.Entry{Action: "settings.channel_secret_reveal_denied", ObjectType: "system_setting", ObjectID: objectID,
				After: map[string]any{"field": field}})
			return httpx.BadRequest("两步验证码不对或已用过，请等下一个验证码")
		}
	}
	if h.d.Redis != nil {
		h.d.Redis.Del(ctx, failK)
	}
	return nil
}
