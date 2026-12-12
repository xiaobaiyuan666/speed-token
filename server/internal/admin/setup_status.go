package admin

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/chancfg"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
)

// 上线准备：GET /api/admin/setup-status（超管）。
//
// 12 项在后端统一判定，管理端「上线准备」页、工作台进度条、侧栏菜单都读这一份；web/src/utils/setup-check.ts 是同口径的前端版本，
// 只在本接口不可用（旧版服务器）时兜底。三项系统设置（运营主体、对公收款账户、平台开票信息）的判定 SQL 与
// testdata/setup_sql.json 逐字相同（setup_status_test.go 核对），改口径时两边一起改。
//
// 判定口径：
//   - 运营主体：全称、统一社会信用代码、住所都已填写，且联系电话、电子邮箱至少填一项（投诉渠道公示）。
//   - 对公收款账户：户名、开户行、账号齐全（户名为空时回落到运营主体全称，也算已填）。
//   - 平台开票信息：名称、纳税人识别号、地址电话、开户行及账号齐全。
//   - 备案与许可：站点信息里 ICP 备案号、增值电信业务经营许可证号已填写。
//   - 短信：渠道可用（与 GET /api/admin/channels 同一状态：后台已打开且无错误，或沿用服务器环境变量）。必做。
//   - 告警机器人：渠道可用即完成。多人管理时必做；单管理员模式（approval.SingleAdmin）下短信、邮件都已可用时为可选，
//     可以以后再接（待办超期、核对不平、风控告警仍在后台铃铛与待办中提醒）。preflight 的提示与机器人的配置、发送能力不变。
//   - 在线支付（微信支付或支付宝任一可用）、邮件、AI 安全护栏：可选。
//   - 模型目录与服务费：至少 1 个启用的模型，且平台默认服务费规则已生效。
//   - 在售挂牌：至少 1 个在售挂牌。已完成时「查看」进上架审核 › 在售，未完成时进待审核。
//   - 后台账号安全：所有启用的后台账号都已绑定两步验证、且不再使用初始密码（至少有 1 个启用账号）。
//
// 某类数据读不到（本进程没接渠道配置）时，相应项按未完成并注明「数据未能读取」。

// 三项系统设置的判定（返回 t / f），preflight.py 的 SETUP_SQL 与此逐字相同。
const (
	setupSQLOperator = `SELECT COALESCE((SELECT btrim(COALESCE(value->>'name', '')) <> '' AND btrim(COALESCE(value->>'uscc', '')) <> '' AND btrim(COALESCE(value->>'address', '')) <> '' AND (btrim(COALESCE(value->>'phone', '')) <> '' OR btrim(COALESCE(value->>'email', '')) <> '') FROM system_settings WHERE key = 'operator_entity'), false)`
	setupSQLPayee    = `SELECT COALESCE((SELECT (btrim(COALESCE(p.value->>'name', '')) <> '' OR btrim(COALESCE((SELECT o.value->>'name' FROM system_settings o WHERE o.key = 'operator_entity'), '')) <> '') AND btrim(COALESCE(p.value->>'bank', '')) <> '' AND btrim(COALESCE(p.value->>'account', '')) <> '' FROM system_settings p WHERE p.key = 'offline_payee'), false)`
	setupSQLInvoice  = `SELECT COALESCE((SELECT btrim(COALESCE(value->>'name', '')) <> '' AND btrim(COALESCE(value->>'tax_no', '')) <> '' AND btrim(COALESCE(value->>'address_phone', '')) <> '' AND btrim(COALESCE(value->>'bank_account', '')) <> '' FROM system_settings WHERE key = 'platform_invoice_info'), false)`
)

// 其余数据项：启用模型数、平台默认费率是否生效（$1 = 当前时刻，与服务费规则列表的 in_effect 同口径）、在售挂牌数、后台账号。
const (
	setupSQLEnabledModels = `SELECT count(*) FROM models_catalog WHERE status = $1`
	setupSQLPlatformFee   = `SELECT EXISTS (SELECT 1 FROM service_fee_rules WHERE scope = $1 AND status = $2 AND effective_from <= $3 AND (effective_to IS NULL OR effective_to > $3))`
	setupSQLListed        = `SELECT count(*) FROM listings WHERE status = $1`
	setupSQLStaff         = `SELECT count(*) FILTER (WHERE status <> $1),
		count(*) FILTER (WHERE status <> $1 AND (totp_secret_enc IS NULL OR length(totp_secret_enc) = 0 OR must_change_password))
		FROM staff`
)

const setupNoData = "数据未能读取，请刷新后重试。"

// setupRobotOptional 与前端 robotOptional 同口径：单管理员模式，且短信、邮件都已可用时，告警机器人为可选。
func setupRobotOptional(singleAdmin, smsReady, emailReady bool) bool {
	return singleAdmin && smsReady && emailReady
}

type setupItem struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	Status string `json:"status"` // done / todo / optional
	Note   string `json:"note"`
	To     string `json:"to"`
}

type setupStatusDTO struct {
	Items    []setupItem `json:"items"`
	Ready    int         `json:"ready"` // 已完成或可选的项数
	Total    int         `json:"total"`
	Complete bool        `json:"complete"` // 必做项全部完成
}

// setupChannelReady 与前端 channelReady 同口径：不带开关的渠道恒可用；打开了须本进程用上后台配置且无错误；没打开则看是否沿用环境变量。
func setupChannelReady(ch *channelDTO) bool {
	if ch == nil {
		return false
	}
	if !ch.HasEnabled {
		return true
	}
	if ch.Enabled {
		return ch.Source == "db" && ch.Error == ""
	}
	return ch.Source == "env"
}

func (h *handler) setupStatus(ctx context.Context, q db.Querier) (setupStatusDTO, error) {
	var opOK, payeeOK, invOK bool
	for _, x := range []struct {
		sql string
		dst *bool
	}{{setupSQLOperator, &opOK}, {setupSQLPayee, &payeeOK}, {setupSQLInvoice, &invOK}} {
		if err := q.QueryRow(ctx, x.sql).Scan(x.dst); err != nil {
			return setupStatusDTO{}, err
		}
	}
	var models, listed, active, weak int
	var feeOK bool
	if err := q.QueryRow(ctx, setupSQLEnabledModels, enum.CatalogEnabled).Scan(&models); err != nil {
		return setupStatusDTO{}, err
	}
	if err := q.QueryRow(ctx, setupSQLPlatformFee, enum.FeeScopePlatform, enum.ApprovalApproved, h.now()).Scan(&feeOK); err != nil {
		return setupStatusDTO{}, err
	}
	if err := q.QueryRow(ctx, setupSQLListed, enum.ListingListed).Scan(&listed); err != nil {
		return setupStatusDTO{}, err
	}
	if err := q.QueryRow(ctx, setupSQLStaff, enum.StaffDisabled).Scan(&active, &weak); err != nil {
		return setupStatusDTO{}, err
	}

	// 渠道：与 GET /api/admin/channels 同一个 channelView（启用、来源、错误、环境变量回落）
	chans := map[string]*channelDTO{}
	channelsKnown := h.d.Channels != nil
	if channelsKnown {
		for _, sp := range chancfg.Specs {
			v, err := h.channelView(ctx, q, sp)
			if err != nil {
				channelsKnown = false
				break
			}
			chans[sp.Code] = &v
		}
	}
	ready := func(code string) bool { return setupChannelReady(chans[code]) }

	out := setupStatusDTO{Items: make([]setupItem, 0, 12)}
	push := func(key, title string, known, ok, optional bool, doneNote, todoNote, to string) {
		it := setupItem{Key: key, Title: title, Status: "todo", Note: todoNote, To: to}
		switch {
		case !known:
			it.Note = setupNoData
		case ok:
			it.Status, it.Note = "done", doneNote
		case optional:
			it.Status = "optional"
		}
		out.Items = append(out.Items, it)
	}

	push("operator", "运营主体", true, opOK, false,
		"协议正文、页脚与发票按已填的主体信息显示。",
		"协议正文、页脚与发票缺少统一社会信用代码、住所或联系方式，不满足经营者信息公示要求。",
		"/admin/settings?tab=basic&section=operator")
	push("payee", "对公收款账户", true, payeeOK, false,
		"买家对公转账充值时显示平台收款账户。",
		"买家无法对公转账充值，充值页与计费细则只能提示联系平台财务。",
		"/admin/settings?tab=basic&section=payee")
	push("invoice", "平台开票信息", true, invOK, false,
		"卖家结算开票与采购发票查验按已填的购买方信息核对。",
		"卖家结算时无法按完整抬头开具发票，采购发票查验缺少购买方信息。",
		"/admin/settings?tab=basic&section=invoice")
	var site map[string]string
	if s := chans[chancfg.SiteInfo]; s != nil {
		site = s.Values
	}
	filled := func(v string) bool { return strings.TrimSpace(v) != "" }
	push("filing", "备案与许可", channelsKnown, filled(site["icp_no"]) && filled(site["vats_no"]), false,
		"页脚公示 ICP 备案号与增值电信业务经营许可证号。",
		"页脚不显示 ICP 备案号或增值电信业务经营许可证号，不满足网站公示要求。",
		"/admin/settings?tab=basic&section=filing")
	push("robots", "告警机器人", channelsKnown, ready(chancfg.Robots), setupRobotOptional(approval.SingleAdmin(ctx, q), ready(chancfg.SMS), ready(chancfg.Email)),
		"系统异常、核对不平与待办超期会推送到值班群。",
		"未启用时，服务器运行告警（服务中断、磁盘、引擎异常）只进后台铃铛，并在邮件推送已开通时发送到告警接收邮箱，不推送到值班群；待办超期、核对不平、风控告警仍在后台铃铛与待办中提醒。",
		"/admin/settings?tab=channels&channel=robots")
	push("sms", "短信", channelsKnown, ready(chancfg.SMS), false,
		"注册、登录与找回密码可正常发送验证码。",
		"短信未开通时新用户无法注册，已有用户无法使用验证码登录或找回密码。",
		"/admin/settings?tab=channels&channel=sms")
	payTo := chancfg.Wechat
	if !ready(chancfg.Wechat) && ready(chancfg.Alipay) {
		payTo = chancfg.Alipay
	}
	push("payment", "在线支付", channelsKnown, ready(chancfg.Wechat) || ready(chancfg.Alipay), true,
		"买家可使用微信支付或支付宝在线充值。",
		"未开通时买家只能对公转账充值，到账需人工确认。",
		"/admin/settings?tab=channels&channel="+payTo)
	push("email", "邮件", channelsKnown, ready(chancfg.Email), true,
		"余额预警、对账单等通知同时发送邮件。",
		"未开通时通知只发送站内消息，不发送邮件。",
		"/admin/settings?tab=channels&channel=email")
	push("guard", "AI 安全护栏", channelsKnown, ready(chancfg.Guard), true,
		"内容安全第二层检查已接入，抽检或全量在「内容安全」中切换。",
		"未接入时内容安全仅使用本地词库检查。",
		"/admin/settings?tab=channels&channel=guard")
	catNote, catTo := "平台默认服务费率未生效，成交无法按规则计收服务费。", "/admin/models?tab=fees"
	if models == 0 {
		catNote, catTo = "模型目录中没有启用的模型，买家看不到可购模型，卖家无法挂牌。", "/admin/models"
	}
	push("catalog", "模型目录与服务费", true, models > 0 && feeOK, false,
		"模型目录已有启用的模型，平台默认服务费率已生效。", catNote, catTo)
	listingsTo := "/admin/reviews?tab=pending"
	if listed > 0 {
		listingsTo = "/admin/reviews?tab=listed"
	}
	push("listings", "在售挂牌", true, listed > 0, false,
		"当前有 "+strconv.Itoa(listed)+" 个在售挂牌。",
		"没有在售挂牌时，买家调用无可用供给，请求会失败。",
		listingsTo)
	push("staff", "后台账号安全", true, active > 0 && weak == 0, false,
		"所有启用的后台账号均已绑定两步验证并修改初始密码。",
		"有 "+strconv.Itoa(weak)+" 个后台账号未绑定两步验证或仍使用初始密码，存在被盗用的风险。",
		"/admin/staff")

	out.Total = len(out.Items)
	for _, it := range out.Items {
		if it.Status != "todo" {
			out.Ready++
		}
	}
	out.Complete = out.Ready == out.Total
	return out, nil
}

// GET /api/admin/setup-status
func (h *handler) getSetupStatus(w http.ResponseWriter, r *http.Request) error {
	v, err := h.setupStatus(r.Context(), h.d.DB)
	if err != nil {
		return err
	}
	httpx.OK(w, v)
	return nil
}
