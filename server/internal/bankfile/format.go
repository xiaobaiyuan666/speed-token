package bankfile

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/csvx"
	"speedtoken/server/internal/platform/money"
	"speedtoken/server/internal/platform/settings"
)

// 银行文件格式。银行还没定，代发、回单 / 代发结果、流水三种文件都做成可配置的 CSV 列映射（系统设置 bank_format_*），
// 内置一份样例格式与样例文件（samples/）。导入按表头名找列（每个字段可写多个别名），导出按列表顺序写列。只认 UTF-8（带不带 BOM 都行）；
// 银行给的是 GBK 的，在 Excel 里另存为「CSV UTF-8」再导入（接入具体银行时再加转码）。

// Names 是一个字段可接受的表头名（JSON 里可写字符串或字符串数组）。
type Names []string

// UnmarshalJSON 接受 "名" 或 ["名", "别名"]。
func (n *Names) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*n = Names{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*n = many
	return nil
}

// ImportFormat 是回单 / 代发结果、流水文件的列映射。
type ImportFormat struct {
	Name          string           `json:"name"`
	HeaderRow     int              `json:"header_row"`  // 表头在第几行（从 1 起，默认 1）；之前的行跳过
	AmountUnit    string           `json:"amount_unit"` // yuan（默认）/ fen
	DateLayout    string           `json:"date_layout"` // Go 时间格式，默认 2006-01-02（另外自动认 20060102、2006/01/02）
	SummaryTitle  string           `json:"summary_title"`
	Columns       map[string]Names `json:"columns"`        // serial date amount debit account name memo status fail_reason
	SuccessValues []string         `json:"success_values"` // 处理结果列里算「成功」的值；没有处理结果列 = 全部成功
}

// ExportColumn 是代发文件的一列。
type ExportColumn struct {
	Field string `json:"field"` // seq name account bank kind amount memo
	Title string `json:"title"`
}

// ExportFormat 是网银批量代发文件的格式。
type ExportFormat struct {
	Name         string         `json:"name"`
	BOM          bool           `json:"bom"`
	AmountUnit   string         `json:"amount_unit"`
	Columns      []ExportColumn `json:"columns"`
	Summary      string         `json:"summary"` // footer（默认，末尾一行「合计, 笔数, 金额」）/ none
	SummaryTitle string         `json:"summary_title"`
}

// 文件种类。
const (
	KindReceipt   int16 = 1 // 回单 / 代发结果（付款）
	KindStatement int16 = 2 // 网银流水（收款）
)

var kindCodes = map[int16]string{KindReceipt: "receipt", KindStatement: "statement"}

// 设置键。
const (
	keyFormatPayout    = "bank_format_payout"
	keyFormatReceipt   = "bank_format_receipt"
	keyFormatStatement = "bank_format_statement"
)

// 内置样例格式（与迁移里的默认值相同；设置缺失或写坏时用它）。
var (
	defaultPayout = ExportFormat{Name: "样例格式（通用 CSV，UTF-8）", BOM: true, AmountUnit: "yuan", Summary: "footer", SummaryTitle: "合计",
		Columns: []ExportColumn{{"seq", "序号"}, {"name", "收款户名"}, {"account", "收款账号"}, {"bank", "开户行"}, {"kind", "账户类型"}, {"amount", "金额"}, {"memo", "用途"}}}
	defaultReceipt = ImportFormat{Name: "样例格式（通用 CSV，UTF-8）", HeaderRow: 1, AmountUnit: "yuan", DateLayout: "2006-01-02", SummaryTitle: "合计",
		Columns: map[string]Names{"serial": {"交易流水号", "流水号"}, "date": {"交易日期", "日期"}, "amount": {"金额", "交易金额"}, "account": {"收款账号"},
			"name": {"收款户名"}, "memo": {"用途", "附言"}, "status": {"处理结果", "状态"}, "fail_reason": {"失败原因"}},
		SuccessValues: []string{"成功", "交易成功", "已成功"}}
	defaultStatement = ImportFormat{Name: "样例格式（通用 CSV，UTF-8）", HeaderRow: 1, AmountUnit: "yuan", DateLayout: "2006-01-02", SummaryTitle: "合计",
		Columns: map[string]Names{"serial": {"交易流水号", "流水号"}, "date": {"交易日期", "日期"}, "amount": {"贷方金额", "收入金额", "金额"},
			"debit": {"借方金额", "支出金额"}, "account": {"对方账号"}, "name": {"对方户名"}, "memo": {"附言", "摘要", "用途"}}}
)

// requiredCols 是每种文件必须有的列。
var requiredCols = map[int16][]string{KindReceipt: {"serial", "amount", "account", "name", "memo"}, KindStatement: {"serial", "amount", "name", "memo"}}

var fieldLabels = map[string]string{"serial": "流水号", "date": "日期", "amount": "金额", "debit": "借方金额", "account": "账号", "name": "户名",
	"memo": "用途 / 附言", "status": "处理结果", "fail_reason": "失败原因"}

// LoadExportFormat 读代发格式（设置缺失或写坏用内置样例）。
func LoadExportFormat(ctx context.Context, st *settings.Store) ExportFormat {
	f := defaultPayout
	if st != nil {
		var x ExportFormat
		if err := st.Get(ctx, keyFormatPayout, &x); err == nil && len(x.Columns) > 0 {
			f = x
		}
	}
	return f
}

// LoadImportFormat 读导入格式。
func LoadImportFormat(ctx context.Context, st *settings.Store, kind int16) ImportFormat {
	f, key := defaultReceipt, keyFormatReceipt
	if kind == KindStatement {
		f, key = defaultStatement, keyFormatStatement
	}
	if st != nil {
		var x ImportFormat
		if err := st.Get(ctx, key, &x); err == nil && len(x.Columns) > 0 {
			f = x
		}
	}
	if f.HeaderRow < 1 {
		f.HeaderRow = 1
	}
	if f.DateLayout == "" {
		f.DateLayout = "2006-01-02"
	}
	return f
}

// Row 是导入文件里解析出来的一行。
type Row struct {
	Line       int
	Serial     string
	Date       *time.Time // 北京日期零点
	Amount     int64      // 微元（流水：贷方 / 收入金额）
	Debit      int64      // 流水：借方 / 支出金额
	Account    string     // 账号全号（只在内存里，落库只存尾号与哈希）
	Name       string
	Memo       string
	OK         bool // 代发结果：成功
	FailReason string
}

// Parsed 是一份文件的解析结果。
type Parsed struct {
	Rows          []Row
	DeclaredCount *int   // 文件里「合计」行写的笔数
	DeclaredTotal *int64 // 「合计」行写的金额
}

// ErrNotUTF8 是文件编码不对。
var ErrNotUTF8 = errors.New("文件不是 UTF-8 编码：请在 Excel 里另存为「CSV UTF-8（逗号分隔）」再导入")

func normHeader(s string) string { return strings.Join(strings.Fields(strings.TrimSpace(s)), "") }

// parseAmount 解析金额（元或分）；允许千分位逗号、¥、空格。
func parseAmount(s, unit string) (int64, error) {
	s = strings.NewReplacer(",", "", "，", "", "¥", "", "￥", "", " ", "", " ", "").Replace(strings.TrimSpace(s))
	if s == "" || s == "-" {
		return 0, nil
	}
	if unit == "fen" {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("金额 %q 看不懂", s)
		}
		return n * int64(money.MicrosPerFen), nil
	}
	m, err := money.ParseFenYuan(s)
	if err != nil {
		return 0, fmt.Errorf("金额 %q 看不懂（最多两位小数）", s)
	}
	return int64(m), nil
}

func parseDate(s, layout string) (*time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	if len(s) > 10 && (strings.Contains(s, " ") || strings.Contains(s, "T")) {
		s = strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == 'T' })[0]
	}
	for _, l := range []string{layout, "2006-01-02", "20060102", "2006/01/02", "2006/1/2", "2006-1-2"} {
		if t, err := time.ParseInLocation(l, s, clock.Shanghai); err == nil {
			return &t, nil
		}
	}
	return nil, fmt.Errorf("日期 %q 看不懂", s)
}

// NormAccount 规范化账号：去掉空白（与收款账户入库时一致）。
func NormAccount(s string) string { return strings.Join(strings.Fields(s), "") }

// Parse 解析一份导入文件。任何一行看不懂都整份退回（写明第几行），不悄悄跳过。
func Parse(data []byte, f ImportFormat, kind int16) (*Parsed, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if !utf8.Valid(data) {
		return nil, ErrNotUTF8
	}
	r := csv.NewReader(bytes.NewReader(data))
	r.FieldsPerRecord, r.LazyQuotes, r.TrimLeadingSpace = -1, true, true
	recs, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("CSV 格式不对：%v", err)
	}
	if len(recs) < f.HeaderRow {
		return nil, errors.New("文件里没有表头行")
	}
	head := recs[f.HeaderRow-1]
	idx := map[string]int{}
	for field, names := range f.Columns {
		for _, n := range names {
			for i, h := range head {
				if normHeader(h) == normHeader(n) {
					if _, ok := idx[field]; !ok {
						idx[field] = i
					}
				}
			}
		}
	}
	var missing []string
	for _, c := range requiredCols[kind] {
		if _, ok := idx[c]; !ok {
			missing = append(missing, fieldLabels[c]+"（"+strings.Join(f.Columns[c], " / ")+"）")
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("表头里找不到这些列：%s。请核对文件格式或在系统设置里改列映射", strings.Join(missing, "、"))
	}
	get := func(rec []string, field string) string {
		i, ok := idx[field]
		if !ok || i >= len(rec) {
			return ""
		}
		return strings.TrimSpace(rec[i])
	}
	success := map[string]bool{}
	for _, v := range f.SuccessValues {
		success[normHeader(v)] = true
	}
	out := &Parsed{}
	var errs []string
	for li := f.HeaderRow; li < len(recs); li++ {
		rec := recs[li]
		line := li + 1
		empty := true
		for _, c := range rec {
			if strings.TrimSpace(c) != "" {
				empty = false
				break
			}
		}
		if empty {
			continue
		}
		if t := f.SummaryTitle; t != "" && strings.HasPrefix(normHeader(rec[0]), normHeader(t)) {
			nums := []string{}
			for _, c := range rec[1:] {
				if strings.TrimSpace(c) != "" {
					nums = append(nums, c)
				}
			}
			if len(nums) >= 1 {
				if n, err := strconv.Atoi(strings.TrimSpace(nums[0])); err == nil {
					out.DeclaredCount = &n
				}
			}
			if len(nums) >= 2 {
				if v, err := parseAmount(nums[1], f.AmountUnit); err == nil {
					out.DeclaredTotal = &v
				}
			}
			break
		}
		row := Row{Line: line, Serial: get(rec, "serial"), Account: NormAccount(get(rec, "account")), Name: strings.TrimSpace(get(rec, "name")),
			Memo: get(rec, "memo"), OK: true}
		var err error
		if row.Amount, err = parseAmount(get(rec, "amount"), f.AmountUnit); err != nil {
			errs = append(errs, fmt.Sprintf("第 %d 行%s", line, err.Error()))
			continue
		}
		if _, ok := idx["debit"]; ok {
			if row.Debit, err = parseAmount(get(rec, "debit"), f.AmountUnit); err != nil {
				errs = append(errs, fmt.Sprintf("第 %d 行借方%s", line, err.Error()))
				continue
			}
		}
		if row.Date, err = parseDate(get(rec, "date"), f.DateLayout); err != nil {
			errs = append(errs, fmt.Sprintf("第 %d 行%s", line, err.Error()))
			continue
		}
		if row.Serial == "" {
			errs = append(errs, fmt.Sprintf("第 %d 行没有流水号", line))
			continue
		}
		if len(row.Serial) > 64 || len([]rune(row.Memo)) > 500 || len([]rune(row.Name)) > 200 || len(row.Account) > 40 {
			errs = append(errs, fmt.Sprintf("第 %d 行内容过长", line))
			continue
		}
		if row.Amount < 0 || row.Debit < 0 {
			errs = append(errs, fmt.Sprintf("第 %d 行金额是负数（流水请分开借方、贷方两列）", line))
			continue
		}
		if kind == KindReceipt && row.Amount == 0 {
			errs = append(errs, fmt.Sprintf("第 %d 行金额为 0", line))
			continue
		}
		if _, ok := idx["status"]; ok && kind == KindReceipt {
			v := normHeader(get(rec, "status"))
			row.OK = success[v]
			if !row.OK {
				row.FailReason = get(rec, "fail_reason")
				if row.FailReason == "" {
					row.FailReason = "银行处理结果：" + get(rec, "status")
				}
			}
		}
		out.Rows = append(out.Rows, row)
		if len(errs) >= 10 {
			break
		}
	}
	if len(errs) > 0 {
		return nil, errors.New(strings.Join(errs, "；"))
	}
	if len(out.Rows) == 0 {
		return nil, errors.New("文件里没有明细行")
	}
	return out, nil
}

// ExportLine 是代发文件的一行。
type ExportLine struct {
	Seq     int
	Name    string
	Account string
	Bank    string
	Kind    string // 对公 / 对私
	Amount  int64
	Memo    string
}

// Render 按格式写代发文件（末尾「合计」行写笔数与金额，导入时核对）。
func Render(f ExportFormat, lines []ExportLine) ([]byte, error) {
	var buf bytes.Buffer
	if f.BOM {
		buf.WriteString("\xef\xbb\xbf")
	}
	w := csv.NewWriter(&buf)
	head := make([]string, len(f.Columns))
	for i, c := range f.Columns {
		head[i] = c.Title
	}
	if err := w.Write(head); err != nil {
		return nil, err
	}
	amt := func(v int64) string {
		if f.AmountUnit == "fen" {
			return strconv.FormatInt(v/int64(money.MicrosPerFen), 10)
		}
		return money.FormatYuan(money.Micros(v), 2)
	}
	var total int64
	for _, l := range lines {
		rec := make([]string, len(f.Columns))
		for i, c := range f.Columns {
			switch c.Field {
			case "seq":
				rec[i] = strconv.Itoa(l.Seq)
			// 户名、开户行是卖家 / 供应商自填，附言防万一，均过 csvx.Text 防公式注入
			// （正常值不以 = + - @ 制表符 回车开头，不受影响；录入时 settlement 已拒绝这类开户行）
			case "name":
				rec[i] = csvx.Text(l.Name)
			case "account":
				rec[i] = l.Account
			case "bank":
				rec[i] = csvx.Text(l.Bank)
			case "kind":
				rec[i] = l.Kind
			case "amount":
				rec[i] = amt(l.Amount)
			case "memo":
				rec[i] = csvx.Text(l.Memo)
			}
		}
		if err := w.Write(rec); err != nil {
			return nil, err
		}
		total += l.Amount
	}
	if f.Summary != "none" {
		t := f.SummaryTitle
		if t == "" {
			t = "合计"
		}
		if err := w.Write([]string{t, strconv.Itoa(len(lines)), amt(total)}); err != nil {
			return nil, err
		}
	}
	w.Flush()
	return buf.Bytes(), w.Error()
}

// sha256Hex 是文件内容的 SHA-256（十六进制）。
func sha256Hex(b []byte) string { return hex.EncodeToString(crypto.SHA256(b)) }
