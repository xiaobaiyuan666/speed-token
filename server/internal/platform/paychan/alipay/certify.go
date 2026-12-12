package alipay

// 支付宝「身份验证」（实名核验）：姓名 + 身份证号 + 支付宝 App 刷脸，由支付宝判定是否本人。
// 复用支付宝支付的应用（同一 APPID 在开放平台签约「身份验证」产品），所以直接挂在 Channel 上、共用 SDK 客户端与证书。
//
//	CertifyStart  alipay.user.certify.open.initialize（biz_code=FACE），得到 certify_id
//	CertifyURL    alipay.user.certify.open.certify：本地签名生成跳转地址（不发请求）；电脑端做成二维码让用户用支付宝扫，手机端直接跳
//	CertifyQuery  alipay.user.certify.open.query：passed=T 为通过。支付宝在用户没做完和没通过时都返回 F，分不出来，由调用方按时限处理
//
// 姓名、证件号只在这次请求里传给支付宝，不写日志；material_info（含人脸照片）不读、不存。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	sdk "github.com/smartwalle/alipay/v3"
)

// CertifyBizCode 是身份验证的认证场景码：多因子人脸认证（需商户签约该场景）。
const CertifyBizCode = "FACE"

// CertifyOuterNo 生成 outer_order_no：32 位字母数字（支付宝要求商户侧唯一）。前缀 ST + 北京时间到秒 + 16 位随机十六进制。
func CertifyOuterNo(now time.Time) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "ST" + now.In(cst).Format("20060102150405") + hex.EncodeToString(b[:])
}

// CertifyStart 发起一次身份验证，返回 certify_id。returnURL 是用户在支付宝里做完后跳回的页面（手机端有用）。
func (c *Channel) CertifyStart(ctx context.Context, outerNo, name, idNo, returnURL string) (string, error) {
	name, idNo = strings.TrimSpace(name), strings.ToUpper(strings.TrimSpace(idNo))
	if name == "" || idNo == "" {
		return "", &Error{Op: "certify_init", Category: CategoryRejected, Cause: errors.New("姓名和身份证号不能为空")}
	}
	if len(outerNo) != 32 {
		return "", &Error{Op: "certify_init", Category: CategoryRejected, Cause: errors.New("outer_order_no 必须是 32 位")}
	}
	var id string
	// 初始化不是幂等操作（每次生成新的 certify_id），不走 do 的自动重试：失败由调用方按「服务不可用」转人工
	err := func() (err error) {
		defer func() { requestsTotal.WithLabelValues("certify_init", resultLabel(err)).Inc() }()
		actx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
		defer cancel()
		r, err := c.client.UserCertifyOpenInitialize(actx, sdk.UserCertifyOpenInitialize{
			OuterOrderNo:   outerNo,
			BizCode:        CertifyBizCode,
			IdentityParam:  sdk.IdentityParam{IdentityType: "CERT_INFO", CertType: "IDENTITY_CARD", CertName: name, CertNo: idNo},
			MerchantConfig: sdk.MerchantConfig{ReturnURL: returnURL},
		})
		if err != nil {
			return wrapCallError("certify_init", err)
		}
		if r == nil {
			return wrapCallError("certify_init", sdk.ErrBadResponse)
		}
		if ae := apiError("certify_init", r.Error); ae != nil {
			return ae
		}
		if strings.TrimSpace(r.CertifyId) == "" {
			return &Error{Op: "certify_init", Category: CategoryUnavailable, Cause: errors.New("应答缺少 certify_id")}
		}
		id = r.CertifyId
		return nil
	}()
	return id, err
}

// CertifyURL 生成开始认证的跳转地址（本地签名，不发请求）。同一个 certify_id 可以重新生成（用户关了页面、二维码过期时）。
func (c *Channel) CertifyURL(certifyID string) (string, error) {
	if strings.TrimSpace(certifyID) == "" {
		return "", errors.New("alipay: certify_id 为空")
	}
	u, err := c.client.UserCertifyOpenCertify(sdk.UserCertifyOpenCertify{CertifyId: certifyID})
	if err != nil {
		return "", wrapCallError("certify_url", err)
	}
	return u.String(), nil
}

// CertifyQuery 查身份验证结果：passed=T 返回 true。查询是幂等的，网络错误按 do 的规则重试。
func (c *Channel) CertifyQuery(ctx context.Context, certifyID string) (bool, error) {
	if strings.TrimSpace(certifyID) == "" {
		return false, &Error{Op: "certify_query", Category: CategoryRejected, Cause: errors.New("certify_id 为空")}
	}
	passed := false
	err := c.do(ctx, "certify_query", func(ctx context.Context) error {
		r, err := c.client.UserCertifyOpenQuery(ctx, sdk.UserCertifyOpenQuery{CertifyId: certifyID})
		if err != nil {
			return err
		}
		if r == nil {
			return sdk.ErrBadResponse
		}
		if ae := apiError("certify_query", r.Error); ae != nil {
			return ae
		}
		passed = strings.EqualFold(strings.TrimSpace(r.Passed), "T")
		return nil
	})
	return passed, err
}
