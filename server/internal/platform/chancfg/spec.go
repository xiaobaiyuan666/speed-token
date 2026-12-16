// Package chancfg 管理后台「系统设置 › 渠道与站点」中的第三方渠道配置。
//
// 管理员可在后台配置短信（阿里云）、在线支付（微信支付、支付宝）、告警与员工通知机器人、站点信息（页脚备案号、许可证号、
// 亮照链接、投诉方式、规则中心）、阿里云 AI 安全护栏、邮件推送。不再要求在服务器上改 env 文件、放密钥文件、重建容器。
//
// 存放：
//   - 非密钥字段是系统设置里的一个对象（system_settings，键见各 Spec.SettingsKey，形如 {"enabled": true, "sign_name": "…"}），
//     与其他系统设置一样走审计、30 秒缓存；在通用设置列表里只读展示（改动只能经渠道专用接口，那里有完整校验）。
//   - 密钥字段（AccessKey Secret、商户私钥、APIv3 密钥、证书、机器人地址与加签密钥）不进 system_settings：
//     每个字段一行 channel_secrets（cipher = crypto.Sealed.Pack，用途 channel_secret，AAD = "channel_secret:<渠道>:<字段>"）。
//     管理端只写不读：GET 只返回「已设置 / 未设置」与修改时间，审计只记字段名，日志不打明文。
//
// 生效：各使用方每次用时调 Store.Load（30 秒缓存，保存后本进程立即失效、其他进程最长 30 秒），客户端由 Live 按配置指纹重建，
// 不用重启。优先级：后台里打开了（enabled）且配置完整的渠道优先；没打开时沿用环境变量（ST_SMS_* 等，向后兼容）；
// 都没有时该渠道不可用（行为同的「不接」）。
package chancfg

import (
	"net/mail"
	"strings"
)

// 渠道代码（管理端接口 /api/admin/channels/{code}）。
const (
	SMS    = "sms"
	Wechat = "wechat_pay"
	Alipay = "alipay"
	// AlipayCertify 是支付宝「身份验证」（个人实名刷脸）：复用支付宝支付的应用，本渠道只有开关与跳回页面
	AlipayCertify = "alipay_certify"
	Robots        = "robots"
	Guard         = "guard"
	Email         = "email"
	SiteInfo      = "site"
)

// ProviderAliyun 是访问凭证库里的阿里云 AccessKey。
const ProviderAliyun = "aliyun"

// Field 是一个配置项。
type Field struct {
	Name     string   `json:"name"`
	Label    string   `json:"label"`
	Hint     string   `json:"hint,omitempty"`
	Secret   bool     `json:"secret"`             // 加密存 channel_secrets，管理端只写不读
	PEM      bool     `json:"pem,omitempty"`      // 多行（私钥、证书），管理端用多行输入
	Required bool     `json:"required,omitempty"` // 打开渠道时必填
	Options  []string `json:"options,omitempty"`  // 只能取这几个值（空串表示不填）
	Max      int      `json:"-"`                  // 最长字符数（0 = 默认：普通 300、PEM 20000）
	Email    bool     `json:"-"`                  // 非空时须是邮箱地址（保存时校验，Normalize）
	// When 是字段生效条件，形如 "mode=smtp"、"mode!=smtp"，多个条件用 "&" 连接（空 = 总是）：不生效时界面隐藏、不算必填。
	When string `json:"when,omitempty"`
	// Credential 非空表示这是「从访问凭证库选择」的字段（值为服务商，目前只有 aliyun），存凭证 ID（akc_…）；空 = 在本渠道单独填写。
	Credential string `json:"credential,omitempty"`
}

// Active 报告字段在这份配置下是否生效（When 条件，全部满足）。
func (f Field) Active(get func(string) string) bool {
	if f.When == "" {
		return true
	}
	for _, cond := range strings.Split(f.When, "&") {
		if k, v, ok := strings.Cut(cond, "!="); ok {
			if get(k) == v {
				return false
			}
			continue
		}
		k, v, _ := strings.Cut(cond, "=")
		if get(k) != v {
			return false
		}
	}
	return true
}

// validEmail 做最基本的邮箱格式校验（与 kyc.ValidEmail 同口径：能被 net/mail 解析、不带显示名、域名含「.」）。
func validEmail(s string) bool {
	if len(s) > 254 {
		return false
	}
	a, err := mail.ParseAddress(s)
	return err == nil && a.Address == s && strings.Contains(s[strings.LastIndexByte(s, '@')+1:], ".")
}

// MaxLen 返回字段的最长字符数。
func (f Field) MaxLen() int {
	switch {
	case f.Max > 0:
		return f.Max
	case f.PEM:
		return 20000
	}
	return 300
}

// Spec 是一个渠道（或站点信息）的配置结构。
type Spec struct {
	Code        string `json:"code"`
	Title       string `json:"title"`
	Group       string `json:"group"`        // 系统设置分组（与 admin/settings_registry.go 登记的分组一致，测试核对）
	SettingsKey string `json:"settings_key"` // 非密钥字段所在的系统设置键
	Hint        string `json:"hint"`
	HasEnabled  bool   `json:"has_enabled"` // 有「开通」开关（站点信息没有）
	// CredentialField 是本渠道「从访问凭证库选择 AccessKey」的字段名（空 = 不支持）。选了凭证时 access_key_id / access_key_secret 取自凭证。
	CredentialField string  `json:"credential_field,omitempty"`
	Testable        bool    `json:"testable"` // 有「测试」按钮
	Fields          []Field `json:"fields"`
}

// Field 按名查字段。
func (s Spec) Field(name string) (Field, bool) {
	for _, f := range s.Fields {
		if f.Name == name {
			return f, true
		}
	}
	return Field{}, false
}

// SecretFields 返回密钥字段名。
func (s Spec) SecretFields() []string {
	var out []string
	for _, f := range s.Fields {
		if f.Secret {
			out = append(out, f.Name)
		}
	}
	return out
}

var robotKinds = []string{"", "wecom", "dingtalk", "feishu"}

// Specs 是全部渠道，按管理端展示顺序。
var Specs = []Spec{
	{Code: SMS, Title: "短信（阿里云）", Group: "sms", SettingsKey: "channel_sms", HasEnabled: true, Testable: true, CredentialField: CredentialIDField,
		Hint: "用于注册、验证码登录、找回密码与绑定手机。未开通时以上功能不可用，后台登录不受影响。签名与模板须先通过阿里云审核。",
		Fields: []Field{
			{Name: "sign_name", Label: "短信签名", Required: true, Hint: "阿里云审核通过的签名名称"},
			{Name: "template_code", Label: "验证码模板 CODE", Required: true, Hint: "如 SMS_123456789，模板变量名为 code；各用途未单独填写时均使用该模板"},
			{Name: "template_code_register", Label: "注册用模板 CODE", Hint: "可选"},
			{Name: "template_code_login", Label: "登录用模板 CODE", Hint: "可选"},
			{Name: "template_code_reset", Label: "找回密码用模板 CODE", Hint: "可选"},
			{Name: "template_code_bind", Label: "绑定手机用模板 CODE", Hint: "可选"},
			{Name: "notice_balance", Label: "余额预警模板 CODE", Hint: "可选。填写审核通过的无变量通知模板，用户订阅后才发送。不可复用验证码模板"},
			{Name: "notice_quota", Label: "额度提醒模板 CODE", Hint: "可选。用于 Key 与项目预算预警和用尽提醒，须使用无变量通知模板"},
			{Name: "notice_statement", Label: "对账单提醒模板 CODE", Hint: "可选。用于对账单出单与催确认，须使用无变量通知模板"},
			{Name: CredentialIDField, Label: "AccessKey", Credential: ProviderAliyun, Hint: "从「访问凭证」中选择；选「在本渠道单独填写」时在下方填写"},
			{Name: "access_key_id", Label: "AccessKey ID", Required: true, When: "credential_id="},
			{Name: "access_key_secret", Label: "AccessKey Secret", Secret: true, Required: true, When: "credential_id="},
			{Name: "endpoint", Label: "接口地址", Hint: "选填，留空使用默认地址"},
		}},
	{Code: Wechat, Title: "微信支付", Group: "pay_online", SettingsKey: "channel_wechat_pay", HasEnabled: true, Testable: true,
		Hint: "用于买家在线充值。商户号、证书与密钥在微信支付商户平台「账户中心 › API 安全」中获取。保存时校验密钥与证书，校验不通过无法保存。",
		Fields: []Field{
			{Name: "mch_id", Label: "商户号", Required: true},
			{Name: "app_id", Label: "AppID", Required: true, Hint: "与商户号绑定的公众号或网站应用 AppID"},
			{Name: "cert_serial", Label: "商户 API 证书序列号", Required: true},
			{Name: "private_key", Label: "商户 API 私钥（apiclient_key.pem）", Secret: true, PEM: true, Required: true, Hint: "粘贴完整文件内容，含 BEGIN / END 行"},
			{Name: "api_v3_key", Label: "APIv3 密钥", Secret: true, Required: true, Hint: "32 位，用于回调解密"},
			{Name: "public_key_id", Label: "微信支付公钥 ID", Hint: "使用平台证书时可不填"},
			{Name: "public_key", Label: "微信支付公钥（pub_key.pem）", Secret: true, PEM: true, Hint: "用于回调验签；与平台证书至少填写一种"},
			{Name: "platform_certs", Label: "平台证书（可选）", Secret: true, PEM: true, Hint: "仅在平台证书切换期需要，可粘贴多张"},
			{Name: "notify_base", Label: "回调地址前缀", Hint: "选填，默认使用服务器配置"},
		}},
	{Code: Alipay, Title: "支付宝", Group: "pay_online", SettingsKey: "channel_alipay", HasEnabled: true, Testable: true,
		Hint: "用于买家在线充值（证书模式）。应用私钥与三张证书在支付宝开放平台下载。保存时校验密钥与证书，校验不通过无法保存。",
		Fields: []Field{
			{Name: "app_id", Label: "APPID", Required: true},
			{Name: "seller_id", Label: "商户 PID", Required: true, Hint: "2088 开头"},
			{Name: "private_key", Label: "应用私钥", Secret: true, PEM: true, Required: true},
			{Name: "app_cert", Label: "应用公钥证书（appCertPublicKey_…crt）", Secret: true, PEM: true, Required: true},
			{Name: "public_cert", Label: "支付宝公钥证书（alipayCertPublicKey_RSA2.crt）", Secret: true, PEM: true, Required: true},
			{Name: "root_cert", Label: "支付宝根证书（alipayRootCert.crt）", Secret: true, PEM: true, Required: true},
			{Name: "return_url", Label: "支付完成跳回页面", Required: true, Hint: "如 https://www.speedtoken.example/wallet?tab=orders"},
			{Name: "gateway", Label: "网关地址", Hint: "选填，留空使用正式网关"},
			{Name: "notify_base", Label: "回调地址前缀", Hint: "选填，默认使用服务器配置"},
		}},
	{Code: AlipayCertify, Title: "支付宝身份验证（个人实名）", Group: "pay_online", SettingsKey: "channel_alipay_certify", HasEnabled: true,
		Hint: "个人实名改为「姓名 + 身份证号 + 支付宝刷脸」，由支付宝核验本人，通过后自动实名。复用上方「支付宝」的应用与证书：先在支付宝开放平台为同一个应用签约「身份验证」产品，并配置、打开「支付宝」，再打开这里。未打开时个人实名转人工审核。",
		Fields: []Field{
			{Name: "return_url", Label: "刷脸完成跳回页面", Hint: "选填，默认 https://<站点>/account?tab=kyc；手机上在支付宝里做完后回到这里"},
		}},
	{Code: Robots, Title: "告警与员工通知机器人", Group: "alert", SettingsKey: "channel_robots", HasEnabled: true, Testable: true,
		Hint: "监控告警推送至值班群；钱包、对账、充值类告警另推送至财务群（未填写财务群时推送至值班群）。员工通知机器人的地址在「业务规则 › 通知」中设置，此处仅填写其加签密钥。机器人地址按密钥加密存储。",
		Fields: []Field{
			{Name: "alert_kind", Label: "值班群机器人种类", Options: robotKinds, Required: true, Hint: "企业微信、钉钉或飞书"},
			{Name: "alert_url", Label: "值班群机器人地址", Secret: true, Required: true, Max: 1000},
			{Name: "alert_secret", Label: "值班群加签密钥", Secret: true, Hint: "钉钉、飞书开启加签时填写"},
			{Name: "finance_kind", Label: "财务群机器人种类", Options: robotKinds},
			{Name: "finance_url", Label: "财务群机器人地址", Secret: true, Max: 1000},
			{Name: "finance_secret", Label: "财务群加签密钥", Secret: true},
			{Name: "staff_secret", Label: "员工通知机器人加签密钥", Secret: true, Hint: "选填，默认使用服务器配置"},
		}},
	{Code: Guard, Title: "阿里云 AI 安全护栏", Group: "guard", SettingsKey: "channel_moderation", HasEnabled: true, Testable: true, CredentialField: CredentialIDField,
		Hint: "内容安全第二层检查（按次计费）。此处仅配置接入；启用方式（关闭 / 抽检 / 全量）在「风控与安全 › 内容安全」中设置，默认关闭。",
		Fields: []Field{
			{Name: "region", Label: "地域", Required: true, Hint: "如 cn-shanghai"},
			{Name: CredentialIDField, Label: "AccessKey", Credential: ProviderAliyun, Hint: "从「访问凭证」中选择；选「在本渠道单独填写」时在下方填写"},
			{Name: "access_key_id", Label: "AccessKey ID", Required: true, When: "credential_id="},
			{Name: "access_key_secret", Label: "AccessKey Secret", Secret: true, Required: true, When: "credential_id="},
			{Name: "endpoint", Label: "接口主机名", Hint: "选填，留空使用该地域的内网地址；服务器不在阿里云内网时填写公网主机名"},
			{Name: "service_input", Label: "输入检查服务", Hint: "选填，留空使用默认服务"},
			{Name: "service_output", Label: "输出检查服务", Hint: "选填，留空使用默认服务"},
		}},
	{Code: Email, Title: "邮件推送（阿里云）", Group: "email", SettingsKey: "channel_email", HasEnabled: true, Testable: true, CredentialField: CredentialIDField,
		Hint: "余额预警、Key 额度、涨价、对账单等通知在站内消息之外另发邮件。未开通时仅发送站内消息。发送方式二选一：API 接口（AccessKey）或 SMTP（发信地址 + SMTP 密码）。",
		Fields: []Field{
			{Name: "mode", Label: "发送方式", Options: []string{"", EmailModeSMTP}, Hint: "API 接口使用 AccessKey；SMTP 使用邮件推送控制台为发信地址设置的 SMTP 密码"},
			{Name: "account_name", Label: "发信地址", Required: true, Hint: "邮件推送控制台创建的发信地址，如 notice@mail.example.com；SMTP 方式下同时作为登录用户名"},
			{Name: "from_alias", Label: "发信人昵称", Hint: "选填，默认 SpeedToken"},
			{Name: CredentialIDField, Label: "AccessKey", Credential: ProviderAliyun, When: "mode!=smtp", Hint: "从「访问凭证」中选择；选「在本渠道单独填写」时在下方填写"},
			{Name: "access_key_id", Label: "AccessKey ID", Required: true, When: "mode!=smtp&credential_id="},
			{Name: "access_key_secret", Label: "AccessKey Secret", Secret: true, Required: true, When: "mode!=smtp&credential_id="},
			{Name: "endpoint", Label: "接口地址", When: "mode!=" + EmailModeSMTP, Hint: "选填，留空使用默认地址"},
			{Name: "smtp_host", Label: "SMTP 服务地址", When: "mode=" + EmailModeSMTP, Options: []string{"", "smtpdm.aliyun.com"}, Hint: "不选即 smtpdm.aliyun.com"},
			{Name: "smtp_password", Label: "SMTP 密码", Secret: true, Required: true, When: "mode=" + EmailModeSMTP, Hint: "在邮件推送控制台「发信地址 › 设置 SMTP 密码」中设置；端口固定 465（SSL 加密）"},
			// 告警机器人不可用时，服务器运行告警改发到这个邮箱（report/alertforward.go）
			{Name: "alert_to", Label: "运行告警接收邮箱", Max: 200, Email: true, Hint: "选填。告警机器人未启用或发送失败时，服务器运行告警（服务中断、磁盘将满等）发送到此邮箱；未填写时发送到运营主体的联系邮箱"},
		}},
	{Code: SiteInfo, Title: "站点信息（页脚公示）", Group: "site", SettingsKey: "site_info",
		Hint: "显示在登录页与公开页页脚，保存后刷新页面生效。经营者名称与联系方式取自「基本信息 › 运营主体」。",
		Fields: []Field{
			{Name: "icp_no", Label: "ICP 备案号", Hint: "如 苏ICP备2026000000号-1；链接到工信部备案系统"},
			{Name: "psb_no", Label: "公安联网备案号", Hint: "网站开通后 30 日内办理；如 苏公网安备32000000000000号"},
			{Name: "vats_no", Label: "增值电信业务经营许可证号", Hint: "如 苏B2-20260000"},
			{Name: "license_url", Label: "营业执照亮照链接", Hint: "电子营业执照亮照页或本站执照公示页，http(s) 地址"},
			{Name: "complaint_contact", Label: "投诉联系方式", Hint: "运营主体未填写电话与邮箱时使用"},
			{Name: "rules_url", Label: "规则中心链接", Hint: "http(s) 地址或站内路径，如 /rules"},
		}},
}

// CredentialIDField 是渠道里「所选访问凭证」的字段名。
const CredentialIDField = "credential_id"

// EmailModeSMTP 是邮件推送的 SMTP 发送方式（mode 字段；空 = API 接口）。
const EmailModeSMTP = "smtp"

// SpecOf 按代码查渠道。
func SpecOf(code string) (Spec, bool) {
	for _, s := range Specs {
		if s.Code == code {
			return s, true
		}
	}
	return Spec{}, false
}

// SpecByKey 按系统设置键查渠道。
func SpecByKey(key string) (Spec, bool) {
	for _, s := range Specs {
		if s.SettingsKey == key {
			return s, true
		}
	}
	return Spec{}, false
}

// IsSettingsKey 报告该系统设置键是不是渠道配置（通用设置列表里只读）。
func IsSettingsKey(key string) bool {
	_, ok := SpecByKey(key)
	return ok
}

// aad 是密文绑定的附加数据：渠道 + 字段（挪到别的字段解不开）。
func aad(code, field string) string { return "channel_secret:" + code + ":" + field }

func clean(s string) string { return strings.TrimSpace(s) }
