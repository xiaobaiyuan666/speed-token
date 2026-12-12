package enum

// 卖家质量违约的认定程序。码表登记在 codes.go 末尾的 tables。

// CaseStatus 是 seller_cases.status。
const (
	CaseDraft     int16 = 1 // draft 草稿（运营立案、整理证据包；卖家不可见）
	CaseDisclosed int16 = 2 // disclosed 已披露（申诉期，截止 = 披露后 5 个工作日）
	CaseAppealed  int16 = 3 // appealed 卖家已申诉
	CaseConcluded int16 = 4 // concluded 运营已出结论，待超管复核
	CaseClosed    int16 = 5 // closed 已结案（复核通过）
	CaseCancelled int16 = 6 // cancelled 草稿阶段撤销
)

// CaseKind 是 seller_cases.kind（12.1 表里的违约类别）。
const (
	CaseAdulteration int16 = 1 // adulteration 掺假（便宜模型冒充所声明的模型）
	CaseMetering     int16 = 2 // metering 计量虚报
	CaseDuplicateID  int16 = 3 // duplicate_id 响应 ID 重复
	CaseTampering    int16 = 4 // tampering 响应被改写或夹带内容
	CaseAddress      int16 = 5 // address 接口地址异常
	CaseSourceBreach int16 = 6 // source_breach 货源保证违约
	CaseOther        int16 = 9 // other 其他
)

// CaseResult 是 seller_cases.result（运营结论）。
const (
	CaseUpheld    int16 = 1 // upheld 认定成立
	CaseDismissed int16 = 2 // dismissed 认定不成立
)

// CaseStatus 是 seller_cases.status 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type CaseStatus int16

var tCaseStatus = newTable("CaseStatus", []pair{{CaseDraft, "draft"}, {CaseDisclosed, "disclosed"}, {CaseAppealed, "appealed"},
	{CaseConcluded, "concluded"}, {CaseClosed, "closed"}, {CaseCancelled, "cancelled"}})

func (v CaseStatus) String() string                { return tCaseStatus.str(int16(v)) }
func (v CaseStatus) Code() string                  { return tCaseStatus.code(int16(v)) }
func (v CaseStatus) Valid() bool                   { return tCaseStatus.valid(int16(v)) }
func (v CaseStatus) MarshalJSON() ([]byte, error)  { return tCaseStatus.marshalJSON(int16(v)) }
func (v *CaseStatus) UnmarshalJSON(b []byte) error { return tCaseStatus.unmarshalJSON(b, (*int16)(v)) }
func (v CaseStatus) MarshalText() ([]byte, error)  { return tCaseStatus.marshalText(int16(v)) }
func (v *CaseStatus) UnmarshalText(b []byte) error { return tCaseStatus.unmarshalText(b, (*int16)(v)) }

// ParseCaseStatus 把英文码解析为库里的 int16。
func ParseCaseStatus(code string) (int16, error) { return tCaseStatus.parse(code) }

// CaseKind 是 seller_cases.kind 的具名类型。
type CaseKind int16

var tCaseKind = newTable("CaseKind", []pair{{CaseAdulteration, "adulteration"}, {CaseMetering, "metering"}, {CaseDuplicateID, "duplicate_id"},
	{CaseTampering, "tampering"}, {CaseAddress, "address"}, {CaseSourceBreach, "source_breach"}, {CaseOther, "other"}})

func (v CaseKind) String() string                { return tCaseKind.str(int16(v)) }
func (v CaseKind) Code() string                  { return tCaseKind.code(int16(v)) }
func (v CaseKind) Valid() bool                   { return tCaseKind.valid(int16(v)) }
func (v CaseKind) MarshalJSON() ([]byte, error)  { return tCaseKind.marshalJSON(int16(v)) }
func (v *CaseKind) UnmarshalJSON(b []byte) error { return tCaseKind.unmarshalJSON(b, (*int16)(v)) }
func (v CaseKind) MarshalText() ([]byte, error)  { return tCaseKind.marshalText(int16(v)) }
func (v *CaseKind) UnmarshalText(b []byte) error { return tCaseKind.unmarshalText(b, (*int16)(v)) }

// ParseCaseKind 把英文码解析为库里的 int16。
func ParseCaseKind(code string) (int16, error) { return tCaseKind.parse(code) }

// CaseResult 是 seller_cases.result 的具名类型。
type CaseResult int16

var tCaseResult = newTable("CaseResult", []pair{{CaseUpheld, "upheld"}, {CaseDismissed, "dismissed"}})

func (v CaseResult) String() string                { return tCaseResult.str(int16(v)) }
func (v CaseResult) Code() string                  { return tCaseResult.code(int16(v)) }
func (v CaseResult) Valid() bool                   { return tCaseResult.valid(int16(v)) }
func (v CaseResult) MarshalJSON() ([]byte, error)  { return tCaseResult.marshalJSON(int16(v)) }
func (v *CaseResult) UnmarshalJSON(b []byte) error { return tCaseResult.unmarshalJSON(b, (*int16)(v)) }
func (v CaseResult) MarshalText() ([]byte, error)  { return tCaseResult.marshalText(int16(v)) }
func (v *CaseResult) UnmarshalText(b []byte) error { return tCaseResult.unmarshalText(b, (*int16)(v)) }

// ParseCaseResult 把英文码解析为库里的 int16。
func ParseCaseResult(code string) (int16, error) { return tCaseResult.parse(code) }
