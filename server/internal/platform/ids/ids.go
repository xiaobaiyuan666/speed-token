// Package ids 生成时间有序的主键和对外编号。
//
// 数据库主键使用 BIGINT；数值是 64 位时间有序 ID：
//
//	0 | 41 位毫秒时间戳（自 2026-01-01 UTC 起，可用约 69 年）| 10 位节点号 | 12 位序号
//
// 节点号取 ST_NODE_ID，未设置时进程启动随机取一个，所以同一毫秒内不同进程碰撞的概率约为 1/1024 ×
// 序号重合的概率，主键唯一约束会兜住。
//
// 对外（JSON、LiteLLM 的 user_id / model_info.id、日志）一律用带前缀的字符串形式，如
// usr_0j3k9m2a1b2c3、lst_0j3k9m2a1b2c3：前缀表明对象类型，13 位 Crockford base32 定长、字典序与时间序一致；
// 也避免了雪花 ID 超过 2^53 后在浏览器 JS 里丢精度。
package ids

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"
)

// Kind 是对外 ID 的前缀。新增对象类型时在这里加常量并在 README 记录。
type Kind string

const (
	User              Kind = "usr"
	Staff             Kind = "stf"
	IdentityVerify    Kind = "kyc"
	PayoutAccount     Kind = "pay"
	Agreement         Kind = "agr"
	Asset             Kind = "ast"
	AssetVersion      Kind = "asv"
	Listing           Kind = "lst"
	ListingPrice      Kind = "prc"
	ListingReview     Kind = "rev"
	VerifyReport      Kind = "vrp"
	Baseline          Kind = "bsl"
	Question          Kind = "vq"
	Endpoint          Kind = "ofe"
	Blocklist         Kind = "blk"
	APIKey            Kind = "key"
	WalletTx          Kind = "wtx"
	IncomeTransfer    Kind = "itr"
	RechargeOrder     Kind = "rco"
	RechargeRefund    Kind = "rcr"
	Adjustment        Kind = "adj"
	UsageEvent        Kind = "uev"
	UsageRecord       Kind = "use"
	SettlementEntry   Kind = "ent"
	Statement         Kind = "stm"
	SettlementRequest Kind = "srq"
	SellerInvoice     Kind = "inv"
	SellerLedger      Kind = "sld"
	PlatformLedger    Kind = "pld"
	FeeRule           Kind = "fee"
	FeeRebate         Kind = "rbt"
	Dispute           Kind = "dsp"
	DisputeItem       Kind = "dsi"
	RiskEvent         Kind = "rsk"
	RelatedParty      Kind = "rpl"
	ConcWhitelist     Kind = "cwl"
	SyncTask          Kind = "syn"
	ReconcileRun      Kind = "rcn"
	Audit             Kind = "aud"
	Message           Kind = "msg"
	File              Kind = "fil"
	Announcement      Kind = "ann"
	Disclosure        Kind = "dis"
	Request           Kind = "req" // 网关请求 ID，同时是 litellm_call_id
	Session           Kind = "ses"

	// 以下前缀由各模块在自己包里定义（集成时登记在这里，防止重名；模块可改用这里的常量）
	ProbeTask           Kind = "apt" // asset 快速上架的发现任务（asset.ProbeTaskKind）
	SelfTest            Kind = "vst" // verification 卖家自测
	ReconcileDiff       Kind = "rcd" // billing 对账差异（billing.DiffKind）
	SettingChange       Kind = "stc" // admin 系统设置待复核单
	SellerProfileChange Kind = "spc" // admin 卖家档案待复核单
	PurchaseOrder       Kind = "po"  // procurement 采购单
	POItem              Kind = "poi" // procurement 采购行
	POPayment           Kind = "pop" // procurement 付款批次
	POLedger            Kind = "pol" // procurement 预付台账
	POSalePrice         Kind = "pos" // procurement 自营售价调整单
	PODeduction         Kind = "pod" // procurement 质量扣款单
	POStatement         Kind = "pst" // procurement 采购对账单
	Rebuild             Kind = "rbd" // admin 引擎全量重建编号
	EntryAction         Kind = "ena" // settlement 明细复核单
	ConcentrationReview Kind = "ccr" // settlement 集中度复核单
	EgressDenied        Kind = "egd" // risk 出站拒绝记录
	InitImport          Kind = "imp" // admin 初始化导入批次
	TrustAppeal         Kind = "tap" // market 可信报告 / 卖家等级申诉
	GradeOverride       Kind = "sgo" // market 卖家等级人工调整
	AccountGroup        Kind = "agp" // risk 关联账户组
	AccountSuspect      Kind = "asp" // risk 疑似关联（弱信号得分达到阈值，待人工确认）
	SupplierApp         Kind = "sap" // procurement 平台供应商入驻 / 资料变更申请
	POSupplierInvoice   Kind = "psi" // procurement 供应商上传的采购对账单专票
	PORecoveryLedger    Kind = "prl" // procurement 追偿台账（上线前暂挂抵扣人工核对用）
	AcctVoucher         Kind = "avc" // accounting 会计凭证
	InvoiceCheck        Kind = "ivc" // procurement 发票查验记录
	AutoAction          Kind = "aua" // automation 系统自动动作记录
	AutoReview          Kind = "arv" // automation 对系统自动结论的人工复核申请
	RechargeReturn      Kind = "rrt" // payment 原路退回单（异常订单退回、重复支付）
	StaffNotice         Kind = "snt" // report 员工通知
	LateDispute         Kind = "sle" // settlement 视为确认后的对账单异议
	ConcClearance       Kind = "ccl" // settlement 集中度人工放行结论
	BankExport          Kind = "bex" // bankfile 网银代发文件批次
	BankImport          Kind = "bim" // bankfile 导入的回单 / 流水文件
	BankRow             Kind = "bir" // bankfile 导入文件里的一行
	ContactRequest      Kind = "ctq" // report 用户「联系平台」留言
	SellerCase          Kind = "cas" // settlement 卖家质量违约认定程序
	CouponBatch         Kind = "cpb" // promo 兑换码批次
	CouponCode          Kind = "cpc" // promo 兑换码（只存 SHA-256 与尾号）
	ReferralReward      Kind = "rfr" // promo 邀请奖励记录
	Project             Kind = "prj" // project 买家项目（轻量团队管控）
	Consent             Kind = "spi" // account 敏感个人信息单独同意记录
	ContentHit          Kind = "csh" // contentsafety 内容安全命中记录
	ContentHitView      Kind = "csv" // contentsafety 查看命中正文的两人审批申请
	SupplierPlatform    Kind = "spl" // asset 上游平台
	UpstreamCostChange  Kind = "ucc" // asset / upstream 上游成本变动记录
	AccessCredential    Kind = "akc" // chancfg 云服务访问凭证库（阿里云 AccessKey，2026-11-23）
)

// 2026-01-01T00:00:00Z
var epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()

const (
	nodeBits = 10
	seqBits  = 12
	maxNode  = 1<<nodeBits - 1
	maxSeq   = 1<<seqBits - 1
)

// Generator 生成时间有序的 64 位 ID，并发安全。
type Generator struct {
	mu     sync.Mutex
	node   int64
	lastMs int64
	seq    int64
	now    func() time.Time
}

// NewGenerator 创建生成器；node < 0 时随机选节点号。
func NewGenerator(node int) *Generator {
	n := int64(node)
	if n < 0 || n > maxNode {
		r, err := rand.Int(rand.Reader, big.NewInt(maxNode+1))
		if err != nil {
			panic(err)
		}
		n = r.Int64()
	}
	return &Generator{node: n, now: time.Now}
}

// Next 返回下一个 ID。
func (g *Generator) Next() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	ms := g.now().UnixMilli() - epoch
	if ms < g.lastMs { // 时钟回拨：沿用上一个毫秒，靠序号推进
		ms = g.lastMs
	}
	if ms == g.lastMs {
		g.seq++
		if g.seq > maxSeq {
			// 本毫秒用完，借用下一毫秒（不睡眠，保证单调）
			ms++
			g.seq = 0
		}
	} else {
		g.seq = 0
	}
	g.lastMs = ms
	return ms<<(nodeBits+seqBits) | g.node<<seqBits | g.seq
}

var (
	defMu  sync.Mutex
	defGen = NewGenerator(-1)
)

// SetNode 设置全局生成器的节点号，进程启动时调用一次。
func SetNode(node int) {
	defMu.Lock()
	defGen = NewGenerator(node)
	defMu.Unlock()
}

// New 用全局生成器返回一个新 ID。
func New() int64 {
	defMu.Lock()
	g := defGen
	defMu.Unlock()
	return g.Next()
}

// Time 返回 ID 里的时间戳。
func Time(id int64) time.Time {
	return time.UnixMilli(id>>(nodeBits+seqBits) + epoch).UTC()
}

const alphabet = "0123456789abcdefghjkmnpqrstvwxyz" // Crockford base32，小写

var decodeMap = func() [256]int8 {
	var m [256]int8
	for i := range m {
		m[i] = -1
	}
	for i := 0; i < len(alphabet); i++ {
		m[alphabet[i]] = int8(i)
		m[strings.ToUpper(alphabet[i : i+1])[0]] = int8(i)
	}
	return m
}()

// Encode 把 ID 编成 13 位定长 base32。
func Encode(id int64) string {
	u := uint64(id)
	var b [13]byte
	for i := 12; i >= 0; i-- {
		b[i] = alphabet[u&31]
		u >>= 5
	}
	return string(b[:])
}

// Decode 是 Encode 的逆运算。
func Decode(s string) (int64, error) {
	if len(s) != 13 {
		return 0, errors.New("ids: 长度不对")
	}
	var u uint64
	for i := 0; i < 13; i++ {
		v := decodeMap[s[i]]
		if v < 0 {
			return 0, errors.New("ids: 非法字符")
		}
		if i == 0 && v > 15 { // 13×5=65 位，首位只能用低 4 位
			return 0, errors.New("ids: 溢出")
		}
		u = u<<5 | uint64(v)
	}
	if u>>63 != 0 {
		return 0, errors.New("ids: 溢出")
	}
	return int64(u), nil
}

// Format 返回带前缀的对外 ID，如 lst_0j3k9m2a1b2c3。
func Format(k Kind, id int64) string { return string(k) + "_" + Encode(id) }

// Parse 解析带前缀的对外 ID，前缀必须与 k 一致。
func Parse(k Kind, s string) (int64, error) {
	p, rest, ok := strings.Cut(s, "_")
	if !ok || Kind(p) != k {
		return 0, fmt.Errorf("ids: 需要 %s_ 前缀", k)
	}
	return Decode(rest)
}

// NewString 生成新 ID 并直接返回带前缀的形式。
func NewString(k Kind) (int64, string) {
	id := New()
	return id, Format(k, id)
}

// NewRequestID 生成网关请求 ID（同时用作 litellm_call_id 与 X-ST-Request-Id）。
func NewRequestID() string { return Format(Request, New()) }

// NewNo 生成对外业务编号（xxx_no 列），如 RC20261111 + 13 位：前缀 + 北京时间日期 + 时间有序 ID。
// 只含大写字母和数字，长度 len(prefix)+21，适合传给支付渠道。
func NewNo(prefix string) string {
	id := New()
	loc := time.FixedZone("CST", 8*3600)
	return prefix + Time(id).In(loc).Format("20060102") + strings.ToUpper(Encode(id))
}

const shortAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// ShortCode 返回 6 位小写字母数字随机码（listing 短码）。
// 唯一性由 listings.short_code 唯一约束保证，冲突时调用方重试。
func ShortCode() string {
	var b [6]byte
	max := big.NewInt(int64(len(shortAlphabet)))
	for i := range b {
		r, err := rand.Int(rand.Reader, max)
		if err != nil {
			panic(err)
		}
		b[i] = shortAlphabet[r.Int64()]
	}
	return string(b[:])
}

// RandomToken 返回 n 字节随机数的 base32 文本（会话令牌、CSRF 令牌等）。
func RandomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	var sb strings.Builder
	var acc uint64
	bits := 0
	for _, c := range b {
		acc = acc<<8 | uint64(c)
		bits += 8
		for bits >= 5 {
			sb.WriteByte(alphabet[(acc>>(bits-5))&31])
			bits -= 5
		}
	}
	if bits > 0 {
		sb.WriteByte(alphabet[(acc<<(5-bits))&31])
	}
	return sb.String()
}
