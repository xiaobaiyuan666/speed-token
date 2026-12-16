package procurement

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/automation"
	"speedtoken/server/internal/file"
	"speedtoken/server/internal/notify"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/pricing"
)

// 供应商入驻（supplier_applications）依次经过申报、平台审核和签约。
//
//	卖家中心「平台供应商」：只对已开通卖出能力的企业实名卖家开放。申请写可供应资产（引用自己的开放挂牌，已上架或验真中 / 待审核）、
//	承诺容量（RPM / TPM / 日量）、报价（固定价或参考价折扣）、接受的付款方式、开票税率、资质材料、联系人；草稿 → 提交。
//	管理端「供应商入驻」：运营初审 → 财务复核（不能是同一人；与申请人同一关联组的回避），可退回补充、驳回（理由必填）、通过；
//	通过后写 supplier_profiles，运营可一键生成采购单草稿（source = onboarded），之后走现有采购单审批流。
//	资料变更：已入驻的供应商发起 kind = 2 的变更申请，同样初审 → 复核，通过前档案不变。
//	《平台采购协议》正文不改，页面注明以签署时的版本为准（AgreementNote）。

// AgreementNote 是申请页、签署页上《平台采购协议》的标注。
const AgreementNote = "《平台采购协议》以双方签署时的版本为准"

// 申请的各项上限。
const (
	appMaxLines    = 20
	appMaxFiles    = 10
	appMaxContacts = 5
	appReviewDays  = 3 // 处理目标：3 个工作日（照词元所平台审核 1～3 个工作日）
)

// AppLine 是一行可供应资产：一个自己的开放挂牌（资产 × 模型）+ 承诺容量 + 报价。
type AppLine struct {
	ListingID      string `json:"listing_id"`
	RPM            int    `json:"rpm"`
	TPM            int    `json:"tpm"`
	DailyMTokens   int64  `json:"daily_m_tokens"` // 日量承诺（百万 token / 天），0 = 不承诺
	PriceMode      string `json:"price_mode"`     // fixed | ref_discount
	CostIn         int64  `json:"cost_in_micros_per_m"`
	CostOut        int64  `json:"cost_out_micros_per_m"`
	CostCacheRead  *int64 `json:"cost_cache_read_micros_per_m"`
	CostCacheWrite *int64 `json:"cost_cache_write_micros_per_m"`
	DiscountPPM    *int64 `json:"discount_ppm"`
	Note           string `json:"note"`
}

// AppFile 是一份资质材料（文件由 POST /api/console/files purpose = supplier_qual 上传）。
type AppFile struct {
	Key  string `json:"key"`
	Kind string `json:"kind"` // business_license 营业执照（必传）| legal_id 法人证件 | other 其他
	Name string `json:"name"`
}

// AppContact 是一位联系人。
type AppContact struct {
	Name    string `json:"name"`
	Role    string `json:"role"`
	Phone   string `json:"phone"`
	Email   string `json:"email"`
	Primary bool   `json:"primary"`
}

// AppForm 是申请可编辑的内容（草稿保存、提交都用它）。
type AppForm struct {
	SupplierType *enum.SupplierType `json:"supplier_type"`
	Intro        string             `json:"intro"`
	Lines        []AppLine          `json:"lines"`
	PaymentTerms []string           `json:"payment_terms"`
	TaxRatePPM   *int64             `json:"tax_rate_ppm"`
	QualFiles    []AppFile          `json:"qual_files"`
	Contacts     []AppContact       `json:"contacts"`
}

// App 是 supplier_applications 的一行。
type App struct {
	ID             int64
	No             string
	UserID         int64
	Kind           int16
	Status         int16
	Form           AppForm
	CompanyName    *string
	USCCTail       *string
	SubmittedAt    *time.Time
	InitialBy      *int64
	InitialAt      *time.Time
	InitialNote    *string
	ReviewBy       *int64
	ReviewAt       *time.Time
	ReviewNote     *string
	ReturnReason   *string
	RejectReason   *string
	ReturnCount    int
	ProfileVersion *int
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

const appCols = `id, app_no, user_id, kind, status, supplier_type, intro, lines, payment_terms, tax_rate_ppm, qual_files, contacts, company_name, uscc_tail,
	submitted_at, initial_by, initial_at, initial_note, review_by, review_at, review_note, return_reason, reject_reason, return_count, profile_version,
	created_at, updated_at`

func scanApp(row scanner) (*App, error) {
	var a App
	var typ int16
	var tax *int32
	var lines, terms, files, contacts []byte
	err := row.Scan(&a.ID, &a.No, &a.UserID, &a.Kind, &a.Status, &typ, &a.Form.Intro, &lines, &terms, &tax, &files, &contacts, &a.CompanyName, &a.USCCTail,
		&a.SubmittedAt, &a.InitialBy, &a.InitialAt, &a.InitialNote, &a.ReviewBy, &a.ReviewAt, &a.ReviewNote, &a.ReturnReason, &a.RejectReason,
		&a.ReturnCount, &a.ProfileVersion, &a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		return nil, err
	}
	t := enum.SupplierType(typ)
	a.Form.SupplierType = &t
	if tax != nil {
		v := int64(*tax)
		a.Form.TaxRatePPM = &v
	}
	_ = json.Unmarshal(lines, &a.Form.Lines)
	_ = json.Unmarshal(terms, &a.Form.PaymentTerms)
	_ = json.Unmarshal(files, &a.Form.QualFiles)
	_ = json.Unmarshal(contacts, &a.Form.Contacts)
	return &a, nil
}

// GetApp 读申请。
func GetApp(ctx context.Context, q db.Querier, id int64, forUpdate bool) (*App, error) {
	sql := `SELECT ` + appCols + ` FROM supplier_applications WHERE id = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	a, err := scanApp(q.QueryRow(ctx, sql, id))
	if db.IsNoRows(err) {
		return nil, httpx.NotFound("供应商申请不存在")
	}
	return a, err
}

// ---- 表单校验 ----

var (
	reMobile = regexp.MustCompile(`^1[3-9]\d{9}$`)
	reEmail  = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)
)

// TaxRates 是采购发票的常规税率（增值税法第 10 条：模型调用属于「信息技术服务」6%；
// 小规模纳税人征收率 3%（减按 1%）；0 = 免税）。
var TaxRates = map[int64]bool{0: true, 10_000: true, 30_000: true, 60_000: true}

// TaxRatesReview 是要转人工复核的税率：9%、13% 只适用于运输、基础电信、货物等，模型调用一般不适用。
// 供应商资料里可以选（入驻本来就经运营初审 + 财务复核），但审核页给提示；按这两档开的发票不自动确认、留给财务核对。
var TaxRatesReview = map[int64]bool{90_000: true, 130_000: true}

// TaxRateAllowed：常规税率或转人工复核的税率。
func TaxRateAllowed(ppm int64) bool { return TaxRates[ppm] || TaxRatesReview[ppm] }

// TaxRateReviewNote 是 9%、13% 的复核提示；常规税率返回空串。
func TaxRateReviewNote(ppm int64) string {
	if !TaxRatesReview[ppm] {
		return ""
	}
	return pctText(ppm) + " 一般只适用于运输、基础电信、货物等，模型调用属于「信息技术服务」（6%），请人工核实供应商实际开票项目与税率"
}

// termsOrder 是生成采购单草稿时付款方式的优先顺序（词元所默认后付月结）。
var termsOrder = []struct {
	code string
	v    int16
}{{"postpay_monthly", enum.POPostpay}, {"prepay_tranche", enum.POPrepayTranche}, {"prepay_full", enum.POPrepayFull}}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

// shape 是草稿保存时的形状校验（不要求完整，只防超长、超量、格式错乱）。
func (f *AppForm) shape() error {
	f.Intro = strings.TrimSpace(f.Intro)
	if runeLen(f.Intro) > 1000 {
		return httpx.BadRequest("简介最多 1000 字")
	}
	if len(f.Lines) > appMaxLines {
		return httpx.BadRequest(fmt.Sprintf("可供应资产最多 %d 行", appMaxLines))
	}
	if len(f.QualFiles) > appMaxFiles {
		return httpx.BadRequest(fmt.Sprintf("资质材料最多 %d 份", appMaxFiles))
	}
	if len(f.Contacts) > appMaxContacts {
		return httpx.BadRequest(fmt.Sprintf("联系人最多 %d 位", appMaxContacts))
	}
	if f.SupplierType != nil && !enum.SupplierType(*f.SupplierType).Valid() {
		return httpx.BadRequest("supplier_type 取 vendor、cloud、service_provider")
	}
	for i := range f.Lines {
		l := &f.Lines[i]
		l.ListingID, l.Note = strings.TrimSpace(l.ListingID), strings.TrimSpace(l.Note)
		if runeLen(l.Note) > 500 {
			return httpx.BadRequest("资产说明最多 500 字")
		}
		if l.PriceMode == "" {
			l.PriceMode = "fixed"
		}
		if l.PriceMode != "fixed" && l.PriceMode != "ref_discount" {
			return httpx.BadRequest("price_mode 取 fixed、ref_discount")
		}
		if l.RPM < 0 || l.TPM < 0 || l.DailyMTokens < 0 || l.CostIn < 0 || l.CostOut < 0 {
			return httpx.BadRequest("容量、价格不能为负")
		}
	}
	for i := range f.QualFiles {
		x := &f.QualFiles[i]
		x.Key, x.Name = strings.TrimSpace(x.Key), strings.TrimSpace(x.Name)
		if x.Kind != "business_license" && x.Kind != "legal_id" && x.Kind != "other" {
			return httpx.BadRequest("资质材料类别取 business_license、legal_id、other")
		}
		if len(x.Key) > 256 || runeLen(x.Name) > 200 {
			return httpx.BadRequest("资质材料信息过长")
		}
	}
	for i := range f.Contacts {
		c := &f.Contacts[i]
		c.Name, c.Role, c.Phone, c.Email = strings.TrimSpace(c.Name), strings.TrimSpace(c.Role), strings.TrimSpace(c.Phone), strings.TrimSpace(c.Email)
		if runeLen(c.Name) > 50 || runeLen(c.Role) > 50 || len(c.Phone) > 20 || len(c.Email) > 100 {
			return httpx.BadRequest("联系人信息过长")
		}
	}
	seen := map[string]bool{}
	for _, t := range f.PaymentTerms {
		if !validTerms(t) {
			return httpx.BadRequest("付款方式取 postpay_monthly、prepay_tranche、prepay_full")
		}
		if seen[t] {
			return httpx.BadRequest("付款方式重复")
		}
		seen[t] = true
	}
	if f.TaxRatePPM != nil && (*f.TaxRatePPM < 0 || *f.TaxRatePPM > 1_000_000) {
		return httpx.BadRequest("tax_rate_ppm 取 0～1,000,000")
	}
	if f.Lines == nil {
		f.Lines = []AppLine{}
	}
	if f.PaymentTerms == nil {
		f.PaymentTerms = []string{}
	}
	if f.QualFiles == nil {
		f.QualFiles = []AppFile{}
	}
	if f.Contacts == nil {
		f.Contacts = []AppContact{}
	}
	return nil
}

func validTerms(t string) bool {
	for _, x := range termsOrder {
		if x.code == t {
			return true
		}
	}
	return false
}

// lineListing 是申请行引用的挂牌的实时信息。
type lineListing struct {
	ID         int64
	AssetID    int64
	AssetName  string
	Model      string
	ShortCode  string
	Status     int16
	Verify     int16
	RPMLimit   int
	TPMLimit   int
	Seller     int64
	IsPO       bool
	AssetAlive bool
}

func loadLineListing(ctx context.Context, q db.Querier, ext string) (*lineListing, error) {
	id, err := ids.Parse(ids.Listing, ext)
	if err != nil {
		return nil, nil
	}
	var l lineListing
	err = q.QueryRow(ctx, `SELECT l.id, l.asset_id, a.name, l.model_code, l.short_code, l.status, l.verify_status, l.rpm_limit, l.tpm_limit, l.seller_id,
		l.po_item_id IS NOT NULL, a.deleted_at IS NULL FROM listings l JOIN assets a ON a.id = l.asset_id WHERE l.id = $1`, id).
		Scan(&l.ID, &l.AssetID, &l.AssetName, &l.Model, &l.ShortCode, &l.Status, &l.Verify, &l.RPMLimit, &l.TPMLimit, &l.Seller, &l.IsPO, &l.AssetAlive)
	if db.IsNoRows(err) {
		return nil, nil
	}
	return &l, err
}

// appListingOK 是申请可以引用的挂牌状态：已上架（在售、暂停）或验真中 / 待审核。
func appListingOK(st int16) bool {
	switch st {
	case enum.ListingVerifying, enum.ListingPendingReview, enum.ListingListed, enum.ListingPaused:
		return true
	}
	return false
}

// checkFull 是提交与通过前的完整校验（按实时数据）。返回企业名称与信用代码尾号。
func checkFull(ctx context.Context, q db.Querier, uid int64, f *AppForm) (company, uscc string, err error) {
	var kyc int16
	if err := q.QueryRow(ctx, `SELECT kyc_type FROM users WHERE id = $1`, uid).Scan(&kyc); err != nil {
		return "", "", err
	}
	if kyc != enum.KYCEnterprise {
		return "", "", httpx.E(httpx.CodeForbidden, "平台供应商只对企业实名的卖家开放，请先完成企业实名")
	}
	err = q.QueryRow(ctx, `SELECT real_name, id_no_tail FROM identity_verifications WHERE user_id = $1 AND kind = $2 AND status = $3
		ORDER BY decided_at DESC NULLS LAST, id DESC LIMIT 1`, uid, enum.IdentityEnterprise, enum.KYCApproved).Scan(&company, &uscc)
	if db.IsNoRows(err) {
		// 测试库与老数据可能只有 users.kyc_type：名称留空，界面显示「以企业实名为准」
		company, uscc, err = "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	ok, err := asset.SellerMayList(ctx, q, uid)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "", httpx.E(httpx.CodeForbidden, "当前不能卖出（卖出能力未开通、已冻结或账号禁用），不能申请平台供应商")
	}
	if f.SupplierType == nil {
		return "", "", httpx.BadRequest("请选择供应商类型")
	}
	if len(f.Lines) == 0 {
		return "", "", httpx.BadRequest("至少填一行可供应资产")
	}
	seen := map[int64]bool{}
	for i := range f.Lines {
		l := &f.Lines[i]
		ll, err := loadLineListing(ctx, q, l.ListingID)
		if err != nil {
			return "", "", err
		}
		if ll == nil || ll.Seller != uid || ll.IsPO || !ll.AssetAlive {
			return "", "", httpx.BadRequest(fmt.Sprintf("第 %d 行：不是你的开放挂牌（或资产已删除）", i+1))
		}
		if !appListingOK(ll.Status) {
			return "", "", httpx.BadRequest(fmt.Sprintf("第 %d 行 %s：挂牌须已上架或在验真、待审核中", i+1, ll.Model))
		}
		if seen[ll.ID] {
			return "", "", httpx.BadRequest(fmt.Sprintf("第 %d 行：同一个挂牌重复", i+1))
		}
		seen[ll.ID] = true
		if l.RPM <= 0 || l.TPM <= 0 {
			return "", "", httpx.BadRequest(fmt.Sprintf("第 %d 行 %s：请填承诺的 RPM、TPM", i+1, ll.Model))
		}
		if l.RPM > ll.RPMLimit || l.TPM > ll.TPMLimit {
			return "", "", httpx.BadRequest(fmt.Sprintf("第 %d 行 %s：承诺容量不能超过该挂牌声明的限速（RPM %d、TPM %d），要承诺更多先去挂牌改限速",
				i+1, ll.Model, ll.RPMLimit, ll.TPMLimit))
		}
		if l.DailyMTokens > 1_000_000 {
			return "", "", httpx.BadRequest(fmt.Sprintf("第 %d 行：日量过大", i+1))
		}
		if l.PriceMode == "ref_discount" {
			if l.DiscountPPM == nil || *l.DiscountPPM < 1 || *l.DiscountPPM > 1_000_000 {
				return "", "", httpx.BadRequest(fmt.Sprintf("第 %d 行 %s：参考价折扣取 0.0001～1（85 折 = 850000）", i+1, ll.Model))
			}
			m, err := pricing.LoadModel(ctx, q, ll.Model)
			if err != nil {
				return "", "", err
			}
			if m.Ref.In <= 0 || m.Ref.Out <= 0 {
				return "", "", httpx.BadRequest(fmt.Sprintf("第 %d 行 %s：模型没有官方参考价，请改填固定价", i+1, ll.Model))
			}
			l.CostIn, l.CostOut, l.CostCacheRead, l.CostCacheWrite = 0, 0, nil, nil
		} else {
			l.DiscountPPM = nil
			if l.CostIn <= 0 || l.CostOut <= 0 {
				return "", "", httpx.BadRequest(fmt.Sprintf("第 %d 行 %s：请填采购输入价、输出价", i+1, ll.Model))
			}
			for _, c := range []struct {
				n string
				v int64
			}{{"输入价", l.CostIn}, {"输出价", l.CostOut}, {"缓存读取价", or(l.CostCacheRead, l.CostIn)}, {"缓存写入价", or(l.CostCacheWrite, l.CostIn)}} {
				if err := checkUnit(fmt.Sprintf("第 %d 行%s", i+1, c.n), c.v); err != nil {
					return "", "", err
				}
			}
		}
	}
	if len(f.PaymentTerms) == 0 {
		return "", "", httpx.BadRequest("至少选一种接受的付款方式")
	}
	if f.TaxRatePPM == nil || !TaxRateAllowed(*f.TaxRatePPM) {
		return "", "", httpx.BadRequest("请选择开票税率（6%、3%、1%、免税；9%、13% 转人工复核）")
	}
	lic := false
	keys := make([]string, 0, len(f.QualFiles))
	for _, x := range f.QualFiles {
		if x.Key == "" {
			return "", "", httpx.BadRequest("资质材料缺少文件")
		}
		keys = append(keys, x.Key)
		lic = lic || x.Kind == "business_license"
	}
	if !lic {
		return "", "", httpx.BadRequest("请上传营业执照")
	}
	if _, err := file.RequireOwned(ctx, q, uid, enum.FileSupplierQual, keys); err != nil {
		return "", "", err
	}
	if len(f.Contacts) == 0 {
		return "", "", httpx.BadRequest("至少填一位联系人")
	}
	primary := 0
	for i, c := range f.Contacts {
		if c.Name == "" || c.Role == "" {
			return "", "", httpx.BadRequest(fmt.Sprintf("第 %d 位联系人：姓名、角色必填", i+1))
		}
		if !reMobile.MatchString(c.Phone) {
			return "", "", httpx.BadRequest(fmt.Sprintf("第 %d 位联系人：手机号格式不对", i+1))
		}
		if c.Email != "" && !reEmail.MatchString(c.Email) {
			return "", "", httpx.BadRequest(fmt.Sprintf("第 %d 位联系人：邮箱格式不对", i+1))
		}
		if c.Primary {
			primary++
		}
	}
	if primary != 1 {
		return "", "", httpx.BadRequest("联系人里要恰好有一位主联系人")
	}
	return company, uscc, nil
}

// ---- 对外形式 ----

// AppLineView 是申请行加上引用挂牌的实时信息。
type AppLineView struct {
	AppLine
	Model         string             `json:"model_code"`
	ShortCode     string             `json:"short_code"`
	AssetName     string             `json:"asset_name"`
	ListingStatus enum.ListingStatus `json:"listing_status"`
	Verified      bool               `json:"verified"`
	RPMLimit      int                `json:"rpm_limit"`
	TPMLimit      int                `json:"tpm_limit"`
	Problem       string             `json:"problem,omitempty"` // 引用的挂牌已不可用时的说明
	// 参考价折扣按当前参考价试算的采购价
	CostPreview *Prices4 `json:"cost_preview,omitempty"`
}

// AppEventDTO 是申请时间线的一条。
type AppEventDTO struct {
	Action    string    `json:"action"`
	From      *string   `json:"from_status"`
	To        *string   `json:"to_status"`
	ActorType string    `json:"actor_type"`
	Actor     *string   `json:"actor"`
	Note      *string   `json:"note"`
	CreatedAt time.Time `json:"created_at"`
}

// AppFileView 是资质材料加预览地址。
type AppFileView struct {
	AppFile
	PreviewURL string `json:"preview_url"`
	Restricted bool   `json:"restricted,omitempty"` // 管理端：当前角色不能查看（法人证件对财务）
}

// AppDTO 是申请详情。
type AppDTO struct {
	ID             string                 `json:"id"`
	AppNo          string                 `json:"app_no"`
	Supplier       SupplierBrief          `json:"supplier"`
	Kind           enum.SupplierAppKind   `json:"kind"`
	Status         enum.SupplierAppStatus `json:"status"`
	SupplierType   *enum.SupplierType     `json:"supplier_type"`
	Intro          string                 `json:"intro"`
	Lines          []AppLineView          `json:"lines"`
	PaymentTerms   []string               `json:"payment_terms"`
	TaxRatePPM     *int64                 `json:"tax_rate_ppm"`
	TaxRateReview  string                 `json:"tax_rate_review,omitempty"` // 选了 9%、13% 时的人工复核提示
	QualFiles      []AppFileView          `json:"qual_files"`
	Contacts       []AppContact           `json:"contacts"`
	CompanyName    *string                `json:"company_name"`
	USCCTail       *string                `json:"uscc_tail"`
	SubmittedAt    *time.Time             `json:"submitted_at"`
	InitialBy      *string                `json:"initial_by"`
	InitialAt      *time.Time             `json:"initial_at"`
	InitialNote    *string                `json:"initial_note"`
	ReviewBy       *string                `json:"review_by"`
	ReviewAt       *time.Time             `json:"review_at"`
	ReviewNote     *string                `json:"review_note"`
	ReturnReason   *string                `json:"return_reason"`
	RejectReason   *string                `json:"reject_reason"`
	ReturnCount    int                    `json:"return_count"`
	ProfileVersion *int                   `json:"profile_version"`
	Overdue        bool                   `json:"overdue"` // 待初审 / 待复核超过 3 个工作日
	DueAt          *time.Time             `json:"due_at"`
	Current        bool                   `json:"current"` // 是当前档案对应的申请（能生成采购单草稿）
	PurchaseOrders []AppPORef             `json:"purchase_orders"`
	Events         []AppEventDTO          `json:"events"`
	AgreementNote  string                 `json:"agreement_note"`
	AutoRule       *string                `json:"auto_rule"` // 只改联系人由系统直接生效（管理端显示「系统自动」）
	CreatedAt      time.Time              `json:"created_at"`
	UpdatedAt      time.Time              `json:"updated_at"`
}

// AppPORef 是由这张申请生成的采购单。
type AppPORef struct {
	ID     string        `json:"id"`
	PONo   string        `json:"po_no"`
	Status enum.POStatus `json:"status"`
}

// addWorkdays 返回 t 之后第 n 个工作日的同一时刻（北京时间周六、周日不算；不含法定节假日）。
func addWorkdays(t time.Time, n int) time.Time {
	loc := time.FixedZone("CST", 8*3600)
	x := t.In(loc)
	for n > 0 {
		x = x.AddDate(0, 0, 1)
		if wd := x.Weekday(); wd != time.Saturday && wd != time.Sunday {
			n--
		}
	}
	return x.UTC()
}

func (s *Service) appDTO(ctx context.Context, q db.Querier, a *App, admin bool) AppDTO {
	o := AppDTO{ID: ids.Format(ids.SupplierApp, a.ID), AppNo: a.No, Supplier: supplierBrief(ctx, q, a.UserID), Kind: enum.SupplierAppKind(a.Kind),
		Status: enum.SupplierAppStatus(a.Status), SupplierType: a.Form.SupplierType, Intro: a.Form.Intro, PaymentTerms: a.Form.PaymentTerms,
		TaxRatePPM: a.Form.TaxRatePPM, Contacts: a.Form.Contacts, CompanyName: a.CompanyName, USCCTail: a.USCCTail, SubmittedAt: a.SubmittedAt,
		InitialAt: a.InitialAt, InitialNote: a.InitialNote, ReviewAt: a.ReviewAt, ReviewNote: a.ReviewNote, ReturnReason: a.ReturnReason,
		RejectReason: a.RejectReason, ReturnCount: a.ReturnCount, ProfileVersion: a.ProfileVersion, AgreementNote: AgreementNote,
		CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt, Lines: []AppLineView{}, QualFiles: []AppFileView{}, PurchaseOrders: []AppPORef{}, Events: []AppEventDTO{}}
	if admin {
		o.InitialBy, o.ReviewBy = staffRef(a.InitialBy), staffRef(a.ReviewBy)
	}
	if a.Form.TaxRatePPM != nil {
		o.TaxRateReview = TaxRateReviewNote(*a.Form.TaxRatePPM)
	}
	_ = q.QueryRow(ctx, `SELECT auto_rule FROM supplier_applications WHERE id = $1`, a.ID).Scan(&o.AutoRule)
	for _, l := range a.Form.Lines {
		v := AppLineView{AppLine: l}
		ll, err := loadLineListing(ctx, q, l.ListingID)
		switch {
		case err != nil || ll == nil || ll.Seller != a.UserID || ll.IsPO:
			v.Problem = "挂牌不存在或不是你的"
		default:
			v.Model, v.ShortCode, v.AssetName, v.ListingStatus = ll.Model, ll.ShortCode, ll.AssetName, enum.ListingStatus(ll.Status)
			v.Verified, v.RPMLimit, v.TPMLimit = ll.Verify == enum.VerifyVerified, ll.RPMLimit, ll.TPMLimit
			if !ll.AssetAlive {
				v.Problem = "资产已删除"
			} else if !appListingOK(ll.Status) {
				v.Problem = "挂牌已不在售（已下架、被驳回或还是草稿）"
			}
			if l.PriceMode == "ref_discount" && l.DiscountPPM != nil {
				if m, err := pricing.LoadModel(ctx, q, ll.Model); err == nil && m.Ref.In > 0 && m.Ref.Out > 0 {
					p := p4(RefDiscountPrices(m.Ref, *l.DiscountPPM))
					v.CostPreview = &p
				}
			}
		}
		o.Lines = append(o.Lines, v)
	}
	for _, f := range a.Form.QualFiles {
		v := AppFileView{AppFile: f}
		if fr, err := file.ByKey(ctx, q, f.Key); err == nil {
			if admin {
				// 法人证件财务不能看，不给预览地址，界面显示「仅运营、超管可看」
				if ss := auth.StaffSession(ctx); f.Kind == "legal_id" && (ss == nil || ss.Role == enum.RoleFinance) {
					v.Restricted = true
				} else {
					v.PreviewURL = file.AdminURL(fr.ID)
				}
			} else {
				v.PreviewURL = file.ConsoleURL(fr.ID)
			}
		}
		o.QualFiles = append(o.QualFiles, v)
	}
	if a.SubmittedAt != nil && (a.Status == enum.SupplierAppPendingInitial || a.Status == enum.SupplierAppPendingReview) {
		due := addWorkdays(*a.SubmittedAt, appReviewDays)
		o.DueAt, o.Overdue = &due, s.now().After(due)
	}
	var cur int64
	if err := q.QueryRow(ctx, `SELECT app_id FROM supplier_profiles WHERE user_id = $1`, a.UserID).Scan(&cur); err == nil {
		o.Current = cur == a.ID && a.Status == enum.SupplierAppApproved
	}
	if rows, err := q.Query(ctx, `SELECT id, po_no, status FROM purchase_orders WHERE supplier_app_id = $1 ORDER BY id DESC LIMIT 50`, a.ID); err == nil {
		for rows.Next() {
			var id int64
			var r AppPORef
			var st int16
			if rows.Scan(&id, &r.PONo, &st) == nil {
				r.ID, r.Status = ids.Format(ids.PurchaseOrder, id), enum.POStatus(st)
				if admin || st >= enum.POSupplierConfirming {
					o.PurchaseOrders = append(o.PurchaseOrders, r)
				}
			}
		}
		rows.Close()
	}
	if rows, err := q.Query(ctx, `SELECT action, from_status, to_status, actor_type, actor_id, note, created_at FROM supplier_app_events
		WHERE app_id = $1 ORDER BY created_at, id`, a.ID); err == nil {
		for rows.Next() {
			var e AppEventDTO
			var from, to *int16
			var at int16
			var actor *int64
			if rows.Scan(&e.Action, &from, &to, &at, &actor, &e.Note, &e.CreatedAt) != nil {
				continue
			}
			if from != nil {
				c := enum.SupplierAppStatus(*from).Code()
				e.From = &c
			}
			if to != nil {
				c := enum.SupplierAppStatus(*to).Code()
				e.To = &c
			}
			e.ActorType = enum.ActorType(at).Code()
			if admin && at == enum.ActorStaff {
				e.Actor = staffRef(actor)
			}
			o.Events = append(o.Events, e)
		}
		rows.Close()
	}
	return o
}

func appEvent(ctx context.Context, q db.Querier, appID int64, action string, from, to int16, actorType int16, actorID int64, note string) error {
	var f, t, a, n any
	if from != 0 {
		f = from
	}
	if to != 0 {
		t = to
	}
	if actorID != 0 {
		a = actorID
	}
	if note != "" {
		n = note
	}
	_, err := q.Exec(ctx, `INSERT INTO supplier_app_events (id, app_id, action, from_status, to_status, actor_type, actor_id, note, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now())`, ids.New(), appID, action, f, t, actorType, a, n)
	return err
}

func jsonb(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func (f *AppForm) typ() int16 {
	if f.SupplierType == nil {
		return enum.SupplierServiceProvider
	}
	return int16(*f.SupplierType)
}

func (f *AppForm) taxArg() any {
	if f.TaxRatePPM == nil {
		return nil
	}
	return *f.TaxRatePPM
}

// ---- 卖家中心 ----

// SupplierHome 是卖家中心「平台供应商」首页。
type SupplierHome struct {
	Eligible      bool        `json:"eligible"`
	Reason        string      `json:"reason,omitempty"` // 不能申请的原因
	CompanyName   string      `json:"company_name"`
	Profile       *ProfileDTO `json:"profile"`
	Current       *AppDTO     `json:"current"` // 进行中的申请（草稿、待审、退回）
	History       []AppBrief  `json:"history"`
	AgreementNote string      `json:"agreement_note"`
}

// AppBrief 是申请列表的一行。
type AppBrief struct {
	ID           string                 `json:"id"`
	AppNo        string                 `json:"app_no"`
	Supplier     SupplierBrief          `json:"supplier"`
	CompanyName  *string                `json:"company_name"`
	Kind         enum.SupplierAppKind   `json:"kind"`
	Status       enum.SupplierAppStatus `json:"status"`
	Models       []string               `json:"models"`
	PaymentTerms []string               `json:"payment_terms"`
	SubmittedAt  *time.Time             `json:"submitted_at"`
	ReturnCount  int                    `json:"return_count"`
	Overdue      bool                   `json:"overdue"`
	DueAt        *time.Time             `json:"due_at"`
	InitialBy    *string                `json:"initial_by,omitempty"`
	ReturnReason *string                `json:"return_reason"` // 退回补充的原因（供应商可见）
	RejectReason *string                `json:"reject_reason"` // 驳回理由（供应商可见）
	UpdatedAt    time.Time              `json:"updated_at"`
}

// ProfileDTO 是供应商档案。
type ProfileDTO struct {
	UserID       string            `json:"user_id"`
	Supplier     SupplierBrief     `json:"supplier"`
	AppID        string            `json:"app_id"`
	Version      int               `json:"version"`
	CompanyName  string            `json:"company_name"`
	SupplierType enum.SupplierType `json:"supplier_type"`
	Intro        string            `json:"intro"`
	Lines        []AppLine         `json:"lines"`
	PaymentTerms []string          `json:"payment_terms"`
	TaxRatePPM   int64             `json:"tax_rate_ppm"`
	Contacts     []AppContact      `json:"contacts"`
	ApprovedAt   time.Time         `json:"approved_at"`
	Models       []string          `json:"models"`
	OpenPOs      int64             `json:"open_purchase_orders"`
	form         AppForm
}

func loadProfile(ctx context.Context, q db.Querier, uid int64) (*ProfileDTO, error) {
	var p ProfileDTO
	var appID int64
	var typ int16
	var tax int32
	var lines, terms, files, contacts []byte
	err := q.QueryRow(ctx, `SELECT app_id, version, company_name, supplier_type, intro, lines, payment_terms, tax_rate_ppm, qual_files, contacts, approved_at
		FROM supplier_profiles WHERE user_id = $1`, uid).Scan(&appID, &p.Version, &p.CompanyName, &typ, &p.Intro, &lines, &terms, &tax, &files, &contacts, &p.ApprovedAt)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p.UserID, p.Supplier, p.AppID, p.SupplierType, p.TaxRatePPM = ids.Format(ids.User, uid), supplierBrief(ctx, q, uid), ids.Format(ids.SupplierApp, appID),
		enum.SupplierType(typ), int64(tax)
	_ = json.Unmarshal(lines, &p.Lines)
	_ = json.Unmarshal(terms, &p.PaymentTerms)
	_ = json.Unmarshal(contacts, &p.Contacts)
	st := p.SupplierType
	tx := p.TaxRatePPM
	p.form = AppForm{SupplierType: &st, Intro: p.Intro, Lines: p.Lines, PaymentTerms: p.PaymentTerms, TaxRatePPM: &tx, Contacts: p.Contacts}
	_ = json.Unmarshal(files, &p.form.QualFiles)
	p.Models = lineModels(ctx, q, p.Lines)
	_ = q.QueryRow(ctx, `SELECT count(*) FROM purchase_orders WHERE supplier_id = $1 AND status BETWEEN $2 AND $3`, uid, enum.PODraft, enum.POSettling).Scan(&p.OpenPOs)
	return &p, nil
}

func lineModels(ctx context.Context, q db.Querier, lines []AppLine) []string {
	out := []string{}
	for _, l := range lines {
		if ll, err := loadLineListing(ctx, q, l.ListingID); err == nil && ll != nil {
			out = append(out, ll.Model)
		}
	}
	return out
}

func (s *Service) appBrief(ctx context.Context, q db.Querier, a *App, admin bool) AppBrief {
	b := AppBrief{ID: ids.Format(ids.SupplierApp, a.ID), AppNo: a.No, Supplier: supplierBrief(ctx, q, a.UserID), CompanyName: a.CompanyName,
		Kind: enum.SupplierAppKind(a.Kind), Status: enum.SupplierAppStatus(a.Status), Models: lineModels(ctx, q, a.Form.Lines),
		PaymentTerms: a.Form.PaymentTerms, SubmittedAt: a.SubmittedAt, ReturnCount: a.ReturnCount, UpdatedAt: a.UpdatedAt}
	if admin {
		b.InitialBy = staffRef(a.InitialBy)
	}
	switch a.Status {
	case enum.SupplierAppRejected:
		b.RejectReason = a.RejectReason
	case enum.SupplierAppReturned:
		b.ReturnReason = a.ReturnReason
	}
	if a.SubmittedAt != nil && (a.Status == enum.SupplierAppPendingInitial || a.Status == enum.SupplierAppPendingReview) {
		due := addWorkdays(*a.SubmittedAt, appReviewDays)
		b.DueAt, b.Overdue = &due, s.now().After(due)
	}
	return b
}

// eligibility 返回能否申请与原因（只看企业实名与卖出能力；具体字段在提交时校验）。
func eligibility(ctx context.Context, q db.Querier, uid int64) (bool, string, string, error) {
	var kyc int16
	if err := q.QueryRow(ctx, `SELECT kyc_type FROM users WHERE id = $1`, uid).Scan(&kyc); err != nil {
		return false, "", "", err
	}
	var company string
	_ = q.QueryRow(ctx, `SELECT real_name FROM identity_verifications WHERE user_id = $1 AND kind = $2 AND status = $3 ORDER BY decided_at DESC NULLS LAST, id DESC LIMIT 1`,
		uid, enum.IdentityEnterprise, enum.KYCApproved).Scan(&company)
	if kyc != enum.KYCEnterprise {
		return false, "平台供应商只对企业实名的卖家开放，请先在「账号」完成企业实名", company, nil
	}
	ok, err := asset.SellerMayList(ctx, q, uid)
	if err != nil {
		return false, "", "", err
	}
	if !ok {
		return false, "请先开通卖出能力（卖出能力被冻结时也不能申请）", company, nil
	}
	return true, "", company, nil
}

// GET /api/console/sell/supplier
func (s *Service) handleSupplierHome(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	ok, reason, company, err := eligibility(ctx, s.d.DB, uid)
	if err != nil {
		return err
	}
	h := SupplierHome{Eligible: ok, Reason: reason, CompanyName: company, History: []AppBrief{}, AgreementNote: AgreementNote}
	if h.Profile, err = loadProfile(ctx, s.d.DB, uid); err != nil {
		return err
	}
	rows, err := s.d.DB.Query(ctx, `SELECT `+appCols+` FROM supplier_applications WHERE user_id = $1 ORDER BY created_at DESC, id DESC LIMIT 30`, uid)
	if err != nil {
		return err
	}
	var list []*App
	for rows.Next() {
		a, err := scanApp(rows)
		if err != nil {
			rows.Close()
			return err
		}
		list = append(list, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, a := range list {
		if a.Status <= enum.SupplierAppReturned && h.Current == nil {
			d := s.appDTO(ctx, s.d.DB, a, false)
			h.Current = &d
		}
		h.History = append(h.History, s.appBrief(ctx, s.d.DB, a, false))
	}
	httpx.OK(w, h)
	return nil
}

// SupplierListing 是可以写进申请的自己的挂牌。
type SupplierListing struct {
	ListingID string             `json:"listing_id"`
	ShortCode string             `json:"short_code"`
	Model     string             `json:"model_code"`
	AssetName string             `json:"asset_name"`
	Status    enum.ListingStatus `json:"status"`
	Verified  bool               `json:"verified"`
	RPMLimit  int                `json:"rpm_limit"`
	TPMLimit  int                `json:"tpm_limit"`
	Price     *Prices4           `json:"price"`     // 当前开放挂牌价
	RefPrice  *Prices4           `json:"ref_price"` // 官方参考价（参考价折扣用）
	LivePO    bool               `json:"live_po"`   // 已有生效中的平台采购单
}

// GET /api/console/sell/supplier/listings：自己的开放挂牌（已上架或验真中 / 待审核）
func (s *Service) handleSupplierListings(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	rows, err := s.d.DB.Query(ctx, `SELECT l.id, l.short_code, l.model_code, a.name, l.status, l.verify_status, l.rpm_limit, l.tpm_limit,
		EXISTS (SELECT 1 FROM purchase_order_items i WHERE i.asset_id = l.asset_id AND i.model_code = l.model_code AND i.live)
		FROM listings l JOIN assets a ON a.id = l.asset_id
		WHERE l.seller_id = $1 AND l.po_item_id IS NULL AND a.deleted_at IS NULL AND l.status = ANY($2) ORDER BY l.model_code, l.id`,
		uid, []int16{enum.ListingVerifying, enum.ListingPendingReview, enum.ListingListed, enum.ListingPaused})
	if err != nil {
		return err
	}
	type row struct {
		x  SupplierListing
		id int64
	}
	var list []row
	for rows.Next() {
		var x row
		var st, vs int16
		if err := rows.Scan(&x.id, &x.x.ShortCode, &x.x.Model, &x.x.AssetName, &st, &vs, &x.x.RPMLimit, &x.x.TPMLimit, &x.x.LivePO); err != nil {
			rows.Close()
			return err
		}
		x.x.ListingID, x.x.Status, x.x.Verified = ids.Format(ids.Listing, x.id), enum.ListingStatus(st), vs == enum.VerifyVerified
		list = append(list, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	out := make([]SupplierListing, 0, len(list))
	for _, x := range list {
		if v, err := pricing.PriceAt(ctx, s.d.DB, x.id, s.now()); err == nil {
			p := p4(v.Prices)
			x.x.Price = &p
		}
		if m, err := pricing.LoadModel(ctx, s.d.DB, x.x.Model); err == nil && m.Ref.In > 0 && m.Ref.Out > 0 {
			p := p4(m.Ref)
			x.x.RefPrice = &p
		}
		out = append(out, x.x)
	}
	httpx.OK(w, map[string]any{"items": out})
	return nil
}

type appCreateReq struct {
	AppForm
	Prefill bool `json:"prefill"` // 资料变更：按当前档案预填
}

// POST /api/console/sell/supplier-applications（新建草稿；已有档案时是资料变更申请）
func (s *Service) handleSupplierAppCreate(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	var req appCreateReq
	if err := httpx.ReadJSON(w, r, &req, 128<<10); err != nil {
		return err
	}
	ctx := r.Context()
	var id int64
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		ok, reason, _, err := eligibility(ctx, tx, uid)
		if err != nil {
			return err
		}
		if !ok {
			return httpx.E(httpx.CodeForbidden, reason)
		}
		var live int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM supplier_applications WHERE user_id = $1 AND status <= $2`, uid, enum.SupplierAppReturned).Scan(&live); err != nil {
			return err
		}
		if live > 0 {
			return httpx.Conflict("你已有一张进行中的申请，请继续编辑或撤回、放弃后再新建")
		}
		prof, err := loadProfile(ctx, tx, uid)
		if err != nil {
			return err
		}
		kind := enum.SupplierAppOnboard
		f := req.AppForm
		if prof != nil {
			kind = enum.SupplierAppChange
			if req.Prefill {
				f = prof.form
			}
		} else if formEmpty(f) {
			f = s.onboardPrefill(ctx, tx, uid, s.now()) // 首次入驻按企业实名与在售挂牌预填
		}
		if err := f.shape(); err != nil {
			return err
		}
		id = ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO supplier_applications (id, app_no, user_id, kind, status, supplier_type, intro, lines, payment_terms,
			tax_rate_ppm, qual_files, contacts) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, id, ids.NewNo("SA"), uid, kind, enum.SupplierAppDraft,
			f.typ(), f.Intro, jsonb(f.Lines), jsonb(f.PaymentTerms), f.taxArg(), jsonb(f.QualFiles), jsonb(f.Contacts)); err != nil {
			if db.IsUniqueViolation(err, "") {
				return httpx.Conflict("你已有一张进行中的申请")
			}
			return err
		}
		if err := appEvent(ctx, tx, id, "created", 0, enum.SupplierAppDraft, enum.ActorUser, uid, ""); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "supplier_application.create", ObjectType: "supplier_application",
			ObjectID: ids.Format(ids.SupplierApp, id), After: map[string]any{"kind": enum.SupplierAppKind(kind).Code()}})
	})
	if err != nil {
		return err
	}
	return s.writeApp(w, r, id, false)
}

func (s *Service) writeApp(w http.ResponseWriter, r *http.Request, id int64, admin bool) error {
	a, err := GetApp(r.Context(), s.d.DB, id, false)
	if err != nil {
		return err
	}
	httpx.OK(w, s.appDTO(r.Context(), s.d.DB, a, admin))
	return nil
}

// GET /api/console/sell/supplier-applications/{id}
func (s *Service) handleSupplierAppGet(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.SupplierApp)
	if err != nil {
		return err
	}
	a, err := GetApp(r.Context(), s.d.DB, id, false)
	if err != nil {
		return err
	}
	if a.UserID != uid {
		return httpx.NotFound("供应商申请不存在")
	}
	httpx.OK(w, s.appDTO(r.Context(), s.d.DB, a, false))
	return nil
}

// mutateApp：锁申请 → 归属检查 → fn → 审计 → 返回申请。
func (s *Service) mutateApp(w http.ResponseWriter, r *http.Request, admin bool, action string,
	fn func(ctx context.Context, tx pgx.Tx, a *App, actor int64, role int16, now time.Time) error) error {
	var actor int64
	var role int16
	if admin {
		st, err := staffOf(r)
		if err != nil {
			return err
		}
		actor, role = st.ID, st.Role
	} else {
		uid, err := userOf(r)
		if err != nil {
			return err
		}
		actor = uid
	}
	id, err := httpx.PathID(r, "id", ids.SupplierApp)
	if err != nil {
		return err
	}
	ctx := r.Context()
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		a, err := GetApp(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if !admin && a.UserID != actor {
			return httpx.NotFound("供应商申请不存在")
		}
		before := enum.SupplierAppStatus(a.Status)
		if err := fn(ctx, tx, a, actor, role, s.now()); err != nil {
			return err
		}
		var after int16
		if err := tx.QueryRow(ctx, `SELECT status FROM supplier_applications WHERE id = $1`, id).Scan(&after); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: action, ObjectType: "supplier_application", ObjectID: ids.Format(ids.SupplierApp, id),
			Before: map[string]any{"status": before}, After: map[string]any{"status": enum.SupplierAppStatus(after)}})
	})
	if err != nil {
		return mapErr(err)
	}
	return s.writeApp(w, r, id, admin)
}

func setAppStatus(ctx context.Context, tx pgx.Tx, a *App, to int16, action string, actorType int16, actor int64, note string) error {
	if _, err := tx.Exec(ctx, `UPDATE supplier_applications SET status = $2, updated_at = now() WHERE id = $1`, a.ID, to); err != nil {
		return err
	}
	from := a.Status
	a.Status = to
	return appEvent(ctx, tx, a.ID, action, from, to, actorType, actor, note)
}

// PUT /api/console/sell/supplier-applications/{id}（保存草稿；草稿、退回补充时可改）
func (s *Service) handleSupplierAppUpdate(w http.ResponseWriter, r *http.Request) error {
	var f AppForm
	if err := httpx.ReadJSON(w, r, &f, 128<<10); err != nil {
		return err
	}
	return s.mutateApp(w, r, false, "supplier_application.update", func(ctx context.Context, tx pgx.Tx, a *App, actor int64, role int16, now time.Time) error {
		if a.Status != enum.SupplierAppDraft && a.Status != enum.SupplierAppReturned {
			return httpx.Conflict("只有草稿和退回补充的申请可以修改（审核中的先撤回）")
		}
		if err := f.shape(); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE supplier_applications SET supplier_type = $2, intro = $3, lines = $4, payment_terms = $5, tax_rate_ppm = $6,
			qual_files = $7, contacts = $8, updated_at = now() WHERE id = $1`, a.ID, f.typ(), f.Intro, jsonb(f.Lines), jsonb(f.PaymentTerms), f.taxArg(),
			jsonb(f.QualFiles), jsonb(f.Contacts))
		return err
	})
}

// POST /api/console/sell/supplier-applications/{id}/submit
func (s *Service) handleSupplierAppSubmit(w http.ResponseWriter, r *http.Request) error {
	return s.mutateApp(w, r, false, "supplier_application.submit", func(ctx context.Context, tx pgx.Tx, a *App, actor int64, role int16, now time.Time) error {
		if a.Status != enum.SupplierAppDraft && a.Status != enum.SupplierAppReturned {
			return httpx.Conflict("这张申请已提交或已结束")
		}
		f := a.Form
		if err := f.shape(); err != nil {
			return err
		}
		company, uscc, err := checkFull(ctx, tx, a.UserID, &f)
		if err != nil {
			return err
		}
		var c, u any
		if company != "" {
			c, u = company, uscc
		}
		if _, err := tx.Exec(ctx, `UPDATE supplier_applications SET lines = $2, company_name = $3, uscc_tail = $4, submitted_at = $5,
			initial_by = NULL, initial_at = NULL, initial_note = NULL, review_by = NULL, review_at = NULL, review_note = NULL WHERE id = $1`,
			a.ID, jsonb(f.Lines), c, u, now); err != nil {
			return err
		}
		note := ""
		if a.Status == enum.SupplierAppReturned {
			note = "补充材料后重新提交"
		}
		if err := setAppStatus(ctx, tx, a, enum.SupplierAppPendingInitial, "submitted", enum.ActorUser, actor, note); err != nil {
			return err
		}
		// 资料变更只改联系人的，系统直接生效（不经两人审核）
		_, err = s.autoContactChange(ctx, tx, a, f, now)
		return err
	})
}

// POST /api/console/sell/supplier-applications/{id}/withdraw（待初审、待复核时撤回到草稿）
func (s *Service) handleSupplierAppWithdraw(w http.ResponseWriter, r *http.Request) error {
	return s.mutateApp(w, r, false, "supplier_application.withdraw", func(ctx context.Context, tx pgx.Tx, a *App, actor int64, role int16, now time.Time) error {
		if a.Status != enum.SupplierAppPendingInitial && a.Status != enum.SupplierAppPendingReview {
			return httpx.Conflict("只有审核中的申请可以撤回")
		}
		return setAppStatus(ctx, tx, a, enum.SupplierAppDraft, "withdrawn", enum.ActorUser, actor, "供应商撤回，回到草稿")
	})
}

// POST /api/console/sell/supplier-applications/{id}/discard（草稿、退回补充时放弃）
func (s *Service) handleSupplierAppDiscard(w http.ResponseWriter, r *http.Request) error {
	return s.mutateApp(w, r, false, "supplier_application.discard", func(ctx context.Context, tx pgx.Tx, a *App, actor int64, role int16, now time.Time) error {
		if a.Status != enum.SupplierAppDraft && a.Status != enum.SupplierAppReturned {
			return httpx.Conflict("只有草稿和退回补充的申请可以放弃（审核中的先撤回）")
		}
		return setAppStatus(ctx, tx, a, enum.SupplierAppDiscarded, "discarded", enum.ActorUser, actor, "")
	})
}

// ---- 管理端 ----

// GET /api/admin/supplier-applications?todo=initial|review&status=&user_id=&q=&page=&page_size=
func (s *Service) handleAdminAppList(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	conds := []string{"true"}
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		conds = append(conds, strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(args))))
	}
	switch q.Get("todo") {
	case "":
	case "initial":
		add("a.status = ?", enum.SupplierAppPendingInitial)
	case "review":
		add("a.status = ?", enum.SupplierAppPendingReview)
		st, err := staffOf(r)
		if err != nil {
			return err
		}
		if st.Role != enum.RoleSuper && st.Role != enum.RoleFinance {
			conds = append(conds, "false")
		}
		add("a.initial_by IS DISTINCT FROM ?", st.ID)
	default:
		return httpx.BadRequest("todo 取 initial、review")
	}
	if v := q.Get("status"); v != "" {
		st, err := enum.ParseSupplierAppStatus(v)
		if err != nil {
			return httpx.BadRequest("status 取值不对")
		}
		add("a.status = ?", st)
	} else if q.Get("todo") == "" {
		conds = append(conds, "a.status <> 1")
	}
	// 从没提交过的草稿只有供应商自己看得到（与详情接口一致；按 status=draft 筛选也只返回撤回后回到草稿的）
	conds = append(conds, "NOT (a.status = 1 AND a.submitted_at IS NULL)")
	if v := q.Get("user_id"); v != "" {
		id, err := ids.Parse(ids.User, v)
		if err != nil {
			return httpx.BadRequest("user_id 格式不对")
		}
		add("a.user_id = ?", id)
	}
	if v := strings.TrimSpace(q.Get("q")); v != "" {
		args = append(args, "%"+v+"%")
		conds = append(conds, fmt.Sprintf("(a.app_no ILIKE $%d OR a.company_name ILIKE $%d)", len(args), len(args)))
	}
	where := strings.Join(conds, " AND ")
	ctx := r.Context()
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*) FROM supplier_applications a WHERE `+where, args...).Scan(&total); err != nil {
		return err
	}
	args = append(args, pg.PageSize, pg.Offset())
	rows, err := s.d.DB.Query(ctx, `SELECT `+prefixed(appCols, "a.")+` FROM supplier_applications a WHERE `+where+
		fmt.Sprintf(` ORDER BY COALESCE(a.submitted_at, a.created_at) DESC, a.id DESC LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return err
	}
	var list []*App
	for rows.Next() {
		a, err := scanApp(rows)
		if err != nil {
			rows.Close()
			return err
		}
		list = append(list, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	out := make([]AppBrief, 0, len(list))
	for _, a := range list {
		out = append(out, s.appBrief(ctx, s.d.DB, a, true))
	}
	httpx.OK(w, httpx.NewList(out, total, pg))
	return nil
}

// GET /api/admin/supplier-applications/{id}
func (s *Service) handleAdminAppGet(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.SupplierApp)
	if err != nil {
		return err
	}
	a, err := GetApp(r.Context(), s.d.DB, id, false)
	if err != nil {
		return err
	}
	if a.Status == enum.SupplierAppDraft && a.SubmittedAt == nil {
		return httpx.NotFound("供应商申请不存在（草稿只有供应商自己能看）")
	}
	httpx.OK(w, s.appDTO(r.Context(), s.d.DB, a, true))
	return nil
}

type appDecideReq struct {
	Action string `json:"action"` // initial：pass | return | reject；review：approve | return | reject
	Note   string `json:"note"`
}

func (q *appDecideReq) need() error {
	q.Note = strings.TrimSpace(q.Note)
	if n := runeLen(q.Note); n < 5 || n > 500 {
		return httpx.BadRequest("请写理由（5～500 字，供应商可见）")
	}
	return nil
}

// recuse：审核人与申请人在同一关联账户组时须回避。
func (s *Service) recuse(ctx context.Context, tx pgx.Tx, a *App, actor int64, now time.Time) error {
	hits, err := relatedStaff(ctx, tx, s.d.Hasher, a.UserID, []int64{actor}, now)
	if err != nil {
		return err
	}
	for _, h := range hits {
		if h.StaffID == actor {
			return approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "你与申请人在同一关联账户组，须回避，请换一位同事审核"),
				"supplier_application.related_recusal", "supplier_application", ids.Format(ids.SupplierApp, a.ID))
		}
	}
	return nil
}

func (s *Service) notifyApp(ctx context.Context, tx pgx.Tx, a *App, title, body string) error {
	_, err := notify.Send(ctx, tx, notify.Message{UserID: a.UserID, Kind: notify.KindSupplierApp, Title: title, Body: body, Target: "/sell/supplier"})
	return err
}

func (s *Service) returnApp(ctx context.Context, tx pgx.Tx, a *App, actor int64, note string) error {
	if _, err := tx.Exec(ctx, `UPDATE supplier_applications SET return_reason = $2, return_count = return_count + 1 WHERE id = $1`, a.ID, note); err != nil {
		return err
	}
	if err := setAppStatus(ctx, tx, a, enum.SupplierAppReturned, "returned", enum.ActorStaff, actor, note); err != nil {
		return err
	}
	return s.notifyApp(ctx, tx, a, "平台供应商申请需要补充材料", fmt.Sprintf("你的平台供应商申请 %s 被退回补充：%s。请修改后重新提交。", a.No, note))
}

func (s *Service) rejectApp(ctx context.Context, tx pgx.Tx, a *App, actor int64, note string) error {
	if _, err := tx.Exec(ctx, `UPDATE supplier_applications SET reject_reason = $2 WHERE id = $1`, a.ID, note); err != nil {
		return err
	}
	if err := setAppStatus(ctx, tx, a, enum.SupplierAppRejected, "rejected", enum.ActorStaff, actor, note); err != nil {
		return err
	}
	return s.notifyApp(ctx, tx, a, "平台供应商申请未通过", fmt.Sprintf("你的平台供应商申请 %s 未通过：%s。", a.No, note))
}

// POST /api/admin/supplier-applications/{id}/initial（运营初审）
//
// 单管理员模式（approval.OneStep）下初审通过即通过——同一事务里按实时数据复查（approveApp）、写供应商档案、
// 起草采购单草稿（autoDraft），审计另记 approval.one_step；不再进「待财务复核」。准入这一次人工审核保留。
func (s *Service) handleAdminAppInitial(w http.ResponseWriter, r *http.Request) error {
	var req appDecideReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	return s.mutateApp(w, r, true, "supplier_application.initial", func(ctx context.Context, tx pgx.Tx, a *App, actor int64, role int16, now time.Time) error {
		if a.Status != enum.SupplierAppPendingInitial {
			return httpx.Conflict("这张申请不在待初审")
		}
		if err := s.recuse(ctx, tx, a, actor, now); err != nil {
			return err
		}
		switch req.Action {
		case "pass":
			req.Note = strings.TrimSpace(req.Note)
			if runeLen(req.Note) > 500 {
				return httpx.BadRequest("意见最多 500 字")
			}
			if _, err := tx.Exec(ctx, `UPDATE supplier_applications SET initial_by = $2, initial_at = $3, initial_note = $4 WHERE id = $1`,
				a.ID, actor, now, req.Note); err != nil {
				return err
			}
			if err := setAppStatus(ctx, tx, a, enum.SupplierAppPendingReview, "initial_passed", enum.ActorStaff, actor, req.Note); err != nil {
				return err
			}
			_, err := approval.Submit(ctx, tx, "supplier_application.review", "supplier_application", ids.Format(ids.SupplierApp, a.ID), func() error {
				return s.approveApp(ctx, tx, a, actor, req.Note, now)
			})
			return err
		case "return":
			if err := req.need(); err != nil {
				return err
			}
			return s.returnApp(ctx, tx, a, actor, req.Note)
		case "reject":
			if err := req.need(); err != nil {
				return err
			}
			return s.rejectApp(ctx, tx, a, actor, req.Note)
		}
		return httpx.BadRequest("action 取 pass、return、reject")
	})
}

// POST /api/admin/supplier-applications/{id}/review（财务复核；不能是初审人）
func (s *Service) handleAdminAppReview(w http.ResponseWriter, r *http.Request) error {
	var req appDecideReq
	if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
		return err
	}
	return s.mutateApp(w, r, true, "supplier_application.review", func(ctx context.Context, tx pgx.Tx, a *App, actor int64, role int16, now time.Time) error {
		if a.Status != enum.SupplierAppPendingReview {
			return httpx.Conflict("这张申请不在待财务复核")
		}
		if a.InitialBy != nil && *a.InitialBy == actor {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "复核人不能是初审人"), "supplier_application.review", "supplier_application", ids.Format(ids.SupplierApp, a.ID)); err != nil {
				return err
			}
		}
		if err := s.recuse(ctx, tx, a, actor, now); err != nil {
			return err
		}
		switch req.Action {
		case "approve":
			req.Note = strings.TrimSpace(req.Note)
			if runeLen(req.Note) > 500 {
				return httpx.BadRequest("意见最多 500 字")
			}
			return s.approveApp(ctx, tx, a, actor, req.Note, now)
		case "return":
			if err := req.need(); err != nil {
				return err
			}
			return s.returnApp(ctx, tx, a, actor, req.Note)
		case "reject":
			if err := req.need(); err != nil {
				return err
			}
			return s.rejectApp(ctx, tx, a, actor, req.Note)
		}
		return httpx.BadRequest("action 取 approve、return、reject")
	})
}

// approveApp 按实时数据复查后通过，写供应商档案（版本号 +1）。
func (s *Service) approveApp(ctx context.Context, tx pgx.Tx, a *App, actor int64, note string, now time.Time) error {
	f := a.Form
	company, uscc, err := checkFull(ctx, tx, a.UserID, &f)
	if err != nil {
		if e, ok := err.(*httpx.Error); ok {
			return httpx.Conflict("按当前数据复查不通过：" + e.Message + "。请退回让供应商修改")
		}
		return err
	}
	if company == "" && a.CompanyName != nil {
		company = *a.CompanyName
	}
	var c, u any = company, nil
	if uscc != "" {
		u = uscc
	} else if a.USCCTail != nil {
		u = *a.USCCTail
	}
	var ver int
	if err := tx.QueryRow(ctx, `INSERT INTO supplier_profiles (user_id, app_id, version, supplier_type, intro, lines, payment_terms, tax_rate_ppm, qual_files,
		contacts, company_name, uscc_tail, approved_by, approved_at) VALUES ($1,$2,1,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
		ON CONFLICT (user_id) DO UPDATE SET app_id = EXCLUDED.app_id, version = supplier_profiles.version + 1, supplier_type = EXCLUDED.supplier_type,
		intro = EXCLUDED.intro, lines = EXCLUDED.lines, payment_terms = EXCLUDED.payment_terms, tax_rate_ppm = EXCLUDED.tax_rate_ppm,
		qual_files = EXCLUDED.qual_files, contacts = EXCLUDED.contacts, company_name = EXCLUDED.company_name, uscc_tail = EXCLUDED.uscc_tail,
		approved_by = EXCLUDED.approved_by, approved_at = EXCLUDED.approved_at, updated_at = now() RETURNING version`,
		a.UserID, a.ID, f.typ(), f.Intro, jsonb(f.Lines), jsonb(f.PaymentTerms), *f.TaxRatePPM, jsonb(f.QualFiles), jsonb(f.Contacts), c, u, actor, now).Scan(&ver); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE supplier_applications SET review_by = $2, review_at = $3, review_note = $4, profile_version = $5, company_name = $6
		WHERE id = $1`, a.ID, actor, now, note, ver, c); err != nil {
		return err
	}
	if err := setAppStatus(ctx, tx, a, enum.SupplierAppApproved, "approved", enum.ActorStaff, actor, note); err != nil {
		return err
	}
	title, body := "你已成为平台供应商", fmt.Sprintf("你的平台供应商申请 %s 已通过。平台运营会按你的报价发起采购单，到「平台采购单」签署后上线。", a.No)
	if a.Kind == enum.SupplierAppChange {
		title, body = "供应商资料变更已通过", fmt.Sprintf("你的供应商资料变更 %s 已通过（档案第 %d 版）。已签的采购单不受影响。", a.No, ver)
	}
	if err := s.notifyApp(ctx, tx, a, title, body); err != nil {
		return err
	}
	if a.Kind == enum.SupplierAppChange {
		return nil // 资料变更不起草新单（已签的采购单不受影响，续采走运营）
	}
	return s.autoDraft(ctx, tx, a, now)
}

// autoDraft：入驻通过的同一事务里由系统起草采购单（在保存点里做，起草失败不影响入驻通过，只记申请事件，运营照旧手点生成）。
func (s *Service) autoDraft(ctx context.Context, tx pgx.Tx, a *App, now time.Time) error {
	a.Status = enum.SupplierAppApproved
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	poID, skipped, err := s.draftFromApp(ctx, sp, a, staff{}, nil, now)
	var he *httpx.Error
	if errors.As(err, &he) {
		if rerr := sp.Rollback(ctx); rerr != nil {
			return rerr
		}
		return appEvent(ctx, tx, a.ID, "po_draft_manual", 0, 0, enum.ActorSystem, 0, "系统没有生成采购单草稿："+he.Message+"；请运营核对后手动生成")
	}
	if err != nil {
		_ = sp.Rollback(ctx)
		return err
	}
	if err := sp.Commit(ctx); err != nil {
		return err
	}
	if skipped == nil {
		skipped = []AppPOSkip{}
	}
	_, err = automation.Done(ctx, tx, automation.Action{Rule: rulePODraft, ObjectType: "supplier_application", ObjectID: ids.Format(ids.SupplierApp, a.ID),
		UserID: a.UserID, AuditAction: "supplier_application.purchase_order",
		After: map[string]any{"purchase_order_id": ids.Format(ids.PurchaseOrder, poID), "skipped": skipped},
		Basis: map[string]any{"app_kind": "onboard", "lines": len(a.Form.Lines), "skipped": len(skipped)}}, now)
	return err
}

// ---- 生成采购单草稿 ----

type appPOReq struct {
	Lines []int `json:"lines"` // 要带进采购单的申请行序号（从 0 起）；不填 = 全部
}

// AppPOResult 是生成结果：采购单详情 + 跳过的行。
type AppPOResult struct {
	PurchaseOrder *PODetail   `json:"purchase_order"`
	Skipped       []AppPOSkip `json:"skipped"`
}

// AppPOSkip 是没带进采购单的申请行。
type AppPOSkip struct {
	Line   int    `json:"line"`
	Model  string `json:"model_code"`
	Reason string `json:"reason"`
}

func maxP(a, b money.UnitPrice) money.UnitPrice {
	if a > b {
		return a
	}
	return b
}

// POST /api/admin/supplier-applications/{id}/purchase-order（运营：按当前供应商档案生成采购单草稿）
func (s *Service) handleAdminAppPO(w http.ResponseWriter, r *http.Request) error {
	st, err := staffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.SupplierApp)
	if err != nil {
		return err
	}
	var req appPOReq
	if r.ContentLength != 0 {
		if err := httpx.ReadJSON(w, r, &req, 8<<10); err != nil {
			return err
		}
	}
	ctx := r.Context()
	now := s.now()
	var poID int64
	var skipped []AppPOSkip
	err = db.InTx(ctx, s.d.DB, func(tx pgx.Tx) error {
		a, err := GetApp(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if a.Status != enum.SupplierAppApproved {
			return httpx.Conflict("只有已通过的申请可以生成采购单草稿")
		}
		var cur int64
		if err := tx.QueryRow(ctx, `SELECT app_id FROM supplier_profiles WHERE user_id = $1`, a.UserID).Scan(&cur); err != nil {
			return err
		}
		if cur != a.ID {
			return httpx.Conflict("这张申请已被之后通过的资料变更取代，请用最新的申请生成")
		}
		var sysDraft string
		if err := tx.QueryRow(ctx, `SELECT po_no FROM purchase_orders WHERE supplier_app_id = $1 AND created_by IS NULL AND status = $2 LIMIT 1`,
			a.ID, enum.PODraft).Scan(&sysDraft); err == nil {
			return httpx.Conflict("系统已按这张申请生成了采购单草稿 " + sysDraft + "，请到「采购单」里核对后提交（不用再生成）")
		} else if !db.IsNoRows(err) {
			return err
		}
		poID, skipped, err = s.draftFromApp(ctx, tx, a, st, req.Lines, now)
		return err
	})
	if err != nil {
		return mapErr(err)
	}
	p, err := GetPO(ctx, s.d.DB, poID, false)
	if err != nil {
		return err
	}
	d, err := buildDetail(ctx, s.d.DB, p, true, now)
	if err != nil {
		return err
	}
	if skipped == nil {
		skipped = []AppPOSkip{}
	}
	httpx.OK(w, AppPOResult{PurchaseOrder: d, Skipped: skipped})
	return nil
}

// draftFromApp 按已通过的入驻申请生成采购单草稿（运营「生成采购单草稿」与系统自动起草共用；st.ID = 0 表示系统）。
// 调用方已锁申请、确认它已通过且是当前档案对应的申请。
func (s *Service) draftFromApp(ctx context.Context, tx pgx.Tx, a *App, st staff, lines []int, now time.Time) (poID int64, skipped []AppPOSkip, err error) {
	pick := map[int]bool{}
	for _, i := range lines {
		if i < 0 || i >= len(a.Form.Lines) {
			return 0, nil, httpx.BadRequest("lines 里的行号超出范围")
		}
		pick[i] = true
	}
	in := POInput{SupplierID: ids.Format(ids.User, a.UserID), ValidFrom: now.Truncate(time.Minute), DataTerms: json.RawMessage(`{}`),
		Remark: "由供应商入驻申请 " + a.No + " 生成"}
	in.ValidTo = in.ValidFrom.AddDate(1, 0, 0) // 词元所合同一年期
	typ := enum.SupplierType(a.Form.typ())
	in.SupplierType = &typ
	terms := enum.POPaymentTerms(enum.POPostpay)
	for _, t := range termsOrder {
		if contains(a.Form.PaymentTerms, t.code) {
			terms = enum.POPaymentTerms(t.v)
			break
		}
	}
	in.PaymentTerms = &terms
	newCap := settingInt(ctx, s.d.Settings, "po_prepay_new_cap", 10_000_000_000)
	switch int16(terms) {
	case enum.POPrepayTranche:
		in.PrepayTotalMicros = newCap
		half := newCap / 2 / 10_000 * 10_000
		in.TrancheAmount = &half
	case enum.POPrepayFull:
		in.PrepayTotalMicros = newCap
	}
	for i, l := range a.Form.Lines {
		if len(pick) > 0 && !pick[i] {
			continue
		}
		ll, err := loadLineListing(ctx, tx, l.ListingID)
		if err != nil {
			return 0, nil, err
		}
		skip := func(model, reason string) {
			skipped = append(skipped, AppPOSkip{Line: i, Model: model, Reason: reason})
		}
		if ll == nil || ll.Seller != a.UserID || ll.IsPO || !ll.AssetAlive {
			skip("", "挂牌不存在或已不是供应商的")
			continue
		}
		if ll.Status != enum.ListingListed || ll.Verify != enum.VerifyVerified {
			skip(ll.Model, "挂牌当前不在售或还没验真通过（平台采购挂牌复用它的验真结果，上架后再生成）")
			continue
		}
		var live bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM purchase_order_items WHERE asset_id = $1 AND model_code = $2 AND live)`,
			ll.AssetID, ll.Model).Scan(&live); err != nil {
			return 0, nil, err
		}
		if live {
			skip(ll.Model, "这个资产 × 模型已挂在另一张生效中的采购单上")
			continue
		}
		rpm, tpm := min(l.RPM, ll.RPMLimit-1), min(l.TPM, ll.TPMLimit-1)
		if rpm < 1 || tpm < 1 {
			skip(ll.Model, "挂牌声明的限速太小，非独家时留不出预留量")
			continue
		}
		it := ItemInput{SourceListingID: l.ListingID, ReservedRPM: rpm, ReservedTPM: tpm}
		var cost money.Prices
		if l.PriceMode == "ref_discount" && l.DiscountPPM != nil {
			m, err := pricing.LoadModel(ctx, tx, ll.Model)
			if err != nil {
				return 0, nil, err
			}
			if m.Ref.In <= 0 || m.Ref.Out <= 0 {
				skip(ll.Model, "模型已没有官方参考价，不能按参考价折扣采购")
				continue
			}
			it.PriceMode, it.DiscountPPM = "ref_discount", l.DiscountPPM
			cost = RefDiscountPrices(m.Ref, *l.DiscountPPM)
		} else {
			it.PriceMode = "fixed"
			cr, cw := or(l.CostCacheRead, l.CostIn), or(l.CostCacheWrite, l.CostIn)
			it.CostIn, it.CostOut, it.CostCacheRead, it.CostCacheWrite = l.CostIn, l.CostOut, &cr, &cw
			cost = money.Prices{In: money.UnitPrice(l.CostIn), Out: money.UnitPrice(l.CostOut), CacheRead: money.UnitPrice(cr), CacheWrite: money.UnitPrice(cw)}
		}
		// 售价预填：逐项取 max(采购价, 该挂牌当前开放价)，满足售价下限；输入、输出不超过限价上限（运营可改）
		sale := cost
		if v, err := pricing.PriceAt(ctx, tx, ll.ID, now); err == nil {
			sale = money.Prices{In: maxP(cost.In, v.Prices.In), Out: maxP(cost.Out, v.Prices.Out), CacheRead: maxP(cost.CacheRead, v.Prices.CacheRead),
				CacheWrite: maxP(cost.CacheWrite, v.Prices.CacheWrite)}
		}
		if m, err := pricing.LoadModel(ctx, tx, ll.Model); err == nil {
			b := m.Bounds()
			if b.CapIn > 0 && sale.In > b.CapIn {
				sale.In = maxP(b.CapIn, cost.In)
			}
			if b.CapOut > 0 && sale.Out > b.CapOut {
				sale.Out = maxP(b.CapOut, cost.Out)
			}
		}
		scr, scw := int64(sale.CacheRead), int64(sale.CacheWrite)
		it.SaleIn, it.SaleOut, it.SaleCacheRead, it.SaleCacheWrite = int64(sale.In), int64(sale.Out), &scr, &scw
		in.Items = append(in.Items, it)
	}
	if len(in.Items) == 0 {
		msg := "没有能带进采购单的资产"
		if len(skipped) > 0 {
			msg += "：" + skipped[0].Reason
		}
		return 0, skipped, httpx.Conflict(msg)
	}
	poID, err = s.createDraft(ctx, tx, st, &in, enum.POSourceOnboarded, a.ID, "由供应商入驻申请 "+a.No+" 生成")
	if err != nil {
		return 0, nil, err
	}
	actorType, note := enum.ActorStaff, "生成采购单草稿"
	if st.ID == 0 {
		actorType, note = enum.ActorSystem, "入驻通过，系统生成采购单草稿，待运营核对后提交审批"
	}
	if err := appEvent(ctx, tx, a.ID, "po_drafted", 0, 0, actorType, st.ID, note); err != nil {
		return 0, nil, err
	}
	if st.ID == 0 {
		return poID, skipped, nil // 审计由 automation.Done 写（actor = 系统）
	}
	return poID, skipped, audit.Write(ctx, tx, audit.Entry{Action: "supplier_application.purchase_order", ObjectType: "supplier_application",
		ObjectID: ids.Format(ids.SupplierApp, a.ID), After: map[string]any{"purchase_order_id": ids.Format(ids.PurchaseOrder, poID), "skipped": skipped}})
}

func contains(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

// GET /api/admin/supplier-profiles?page=&page_size=：已入驻的供应商
func (s *Service) handleAdminProfiles(w http.ResponseWriter, r *http.Request) error {
	pg, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var total int64
	if err := s.d.DB.QueryRow(ctx, `SELECT count(*) FROM supplier_profiles`).Scan(&total); err != nil {
		return err
	}
	rows, err := s.d.DB.Query(ctx, `SELECT user_id FROM supplier_profiles ORDER BY approved_at DESC, user_id LIMIT $1 OFFSET $2`, pg.PageSize, pg.Offset())
	if err != nil {
		return err
	}
	var uids []int64
	for rows.Next() {
		var u int64
		if err := rows.Scan(&u); err != nil {
			rows.Close()
			return err
		}
		uids = append(uids, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	out := make([]ProfileDTO, 0, len(uids))
	for _, u := range uids {
		p, err := loadProfile(ctx, s.d.DB, u)
		if err != nil {
			return err
		}
		if p != nil {
			out = append(out, *p)
		}
	}
	httpx.OK(w, httpx.NewList(out, total, pg))
	return nil
}
