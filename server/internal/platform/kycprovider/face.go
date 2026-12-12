package kycprovider

// 刷脸核验：个人实名改为「姓名 + 身份证号 + 支付宝刷脸」，由支付宝判定是否本人。与 Verifier（一次调用出结果）不同，
// 刷脸分两步：StartFace 发起、拿到跳转地址（电脑端做成二维码）；用户在支付宝里做完后 QueryFace 查结果。
// 支付宝在「没做完」和「没通过」时都返回未通过，分不出来：业务侧轮询到通过为止，超过时限按未完成处理（不默认放行）。
//
// 实现：生产是 cmd/speedtoken 里按后台「支付宝身份验证」渠道构造的 dynFace（复用支付宝支付的应用）；开发环境 FakeFace。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"
)

// FaceRequest 是一次刷脸核验请求。明文证件号只在内存里传给渠道，不落盘、不写日志。
type FaceRequest struct {
	RealName  string
	IDNo      string
	ReturnURL string // 用户在支付宝里做完后跳回的页面
	Ref       string // 业务侧对外 ID（kyc_…）
	Now       time.Time
}

// FaceStart 是发起结果。
type FaceStart struct {
	CertifyID string // 渠道流水号，后续查结果、重新生成跳转地址都用它
	URL       string // 跳转地址：电脑端做成二维码，手机端直接打开
}

// FaceVerifier 是刷脸核验渠道。所有方法返回 error 一律按「服务不可用」处理。
type FaceVerifier interface {
	Name() string
	// Live 报告此刻能不能发起刷脸（后台打开了且配置可用）。不能时个人实名按原规则走（没接核验渠道 → 转人工）。
	Live(ctx context.Context) bool
	StartFace(ctx context.Context, req FaceRequest) (FaceStart, error)
	// FaceURL 用同一个 certify_id 重新生成跳转地址（本地签名，不发请求）。
	FaceURL(ctx context.Context, certifyID string) (string, error)
	// QueryFace 查结果：true = 已通过；false = 还没做完或没通过（分不出来）。
	QueryFace(ctx context.Context, certifyID string) (bool, error)
}

// ErrFaceUnavailable 表示刷脸核验不可用（未打开、未签约、渠道出错）。
var ErrFaceUnavailable = errors.New("kycprovider: 刷脸核验暂不可用")

// FakeFace 是开发环境的假刷脸：不发任何请求。StartFace 生成 fakeface-… 流水号，跳转地址指向开发页 /api/dev/kycface/{id}，
// 在那里点「通过」后 QueryFace 返回 true（只在同一进程内有效：开发环境 api 同时处理开发页与轮询）。
// 姓名里含「刷脸失败」的永远不通过（模拟没做完或没通过，等时限过期）；含「刷脸不可用」的发起时返回服务不可用。
type FakeFace struct {
	PublicBase string // 开发页地址前缀（ST_PUBLIC_WEB_BASE），空时用相对路径
}

var fakePassed sync.Map // certify_id → true

// FakeFacePass 由开发页调用：标记这个流水号已通过。只认 fakeface- 开头的。
func FakeFacePass(certifyID string) bool {
	if !strings.HasPrefix(certifyID, "fakeface-") {
		return false
	}
	fakePassed.Store(certifyID, true)
	return true
}

// Name 实现 FaceVerifier。
func (FakeFace) Name() string { return "fake_face" }

// Live 实现 FaceVerifier。
func (FakeFace) Live(context.Context) bool { return true }

// StartFace 实现 FaceVerifier。
func (f FakeFace) StartFace(ctx context.Context, req FaceRequest) (FaceStart, error) {
	if err := ctx.Err(); err != nil {
		return FaceStart{}, err
	}
	if strings.TrimSpace(req.RealName) == "" || strings.TrimSpace(req.IDNo) == "" {
		return FaceStart{}, errors.New("kycprovider: 姓名和身份证号不能为空")
	}
	if strings.Contains(req.RealName, "刷脸不可用") {
		return FaceStart{}, ErrFaceUnavailable
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	id := "fakeface-" + hex.EncodeToString(b[:])
	if strings.Contains(req.RealName, "刷脸失败") {
		id = "fakeface-fail-" + hex.EncodeToString(b[:])
	}
	u, _ := f.FaceURL(ctx, id)
	return FaceStart{CertifyID: id, URL: u}, nil
}

// FaceURL 实现 FaceVerifier。
func (f FakeFace) FaceURL(_ context.Context, certifyID string) (string, error) {
	if !strings.HasPrefix(certifyID, "fakeface-") {
		return "", errors.New("kycprovider: 不是开发假刷脸的流水号")
	}
	return strings.TrimRight(f.PublicBase, "/") + "/api/dev/kycface/" + certifyID, nil
}

// QueryFace 实现 FaceVerifier。
func (FakeFace) QueryFace(ctx context.Context, certifyID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if strings.HasPrefix(certifyID, "fakeface-fail-") {
		return false, nil
	}
	_, ok := fakePassed.Load(certifyID)
	return ok, nil
}
