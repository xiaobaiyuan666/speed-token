package kyc

import (
	"errors"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ValidResidentID 校验 18 位居民身份证号（GB 11643-1999：出生日期合法、末位校验码正确）。输入应已转大写。
func ValidResidentID(id string, today time.Time) error {
	if len(id) != 18 {
		return errors.New("身份证号应为 18 位")
	}
	for i := 0; i < 17; i++ {
		if id[i] < '0' || id[i] > '9' {
			return errors.New("身份证号格式不对")
		}
	}
	birth, err := time.ParseInLocation("20060102", id[6:14], time.UTC)
	if err != nil || birth.Year() < 1900 || birth.After(today) {
		return errors.New("身份证号中的出生日期不对")
	}
	weights := [17]int{7, 9, 10, 5, 8, 4, 2, 1, 6, 3, 7, 9, 10, 5, 8, 4, 2}
	sum := 0
	for i := 0; i < 17; i++ {
		sum += int(id[i]-'0') * weights[i]
	}
	if "10X98765432"[sum%11] != id[17] {
		return errors.New("身份证号校验位不对")
	}
	return nil
}

// ResidentIDCheck 返回前 17 位对应的校验码（测试与示例数据用）。
func ResidentIDCheck(first17 string) byte {
	weights := [17]int{7, 9, 10, 5, 8, 4, 2, 1, 6, 3, 7, 9, 10, 5, 8, 4, 2}
	sum := 0
	for i := 0; i < 17; i++ {
		sum += int(first17[i]-'0') * weights[i]
	}
	return "10X98765432"[sum%11]
}

const usccCharset = "0123456789ABCDEFGHJKLMNPQRTUWXY"

var usccWeights = [17]int{1, 3, 9, 27, 19, 26, 16, 17, 20, 29, 25, 13, 8, 24, 10, 30, 28}

// USCCCheck 返回统一社会信用代码前 17 位对应的校验码；含非法字符返回 0。
func USCCCheck(first17 string) byte {
	sum := 0
	for i := 0; i < 17; i++ {
		v := strings.IndexByte(usccCharset, first17[i])
		if v < 0 {
			return 0
		}
		sum += v * usccWeights[i]
	}
	c := 31 - sum%31
	if c == 31 {
		c = 0
	}
	return usccCharset[c]
}

// ValidUSCC 校验 18 位统一社会信用代码（GB 32100-2015：字符集不含 I、O、Z、S、V，末位校验码正确）。输入应已转大写。
func ValidUSCC(code string) error {
	if len(code) != 18 {
		return errors.New("统一社会信用代码应为 18 位")
	}
	for i := 0; i < 18; i++ {
		if strings.IndexByte(usccCharset, code[i]) < 0 {
			return errors.New("统一社会信用代码含非法字符")
		}
	}
	if USCCCheck(code[:17]) != code[17] {
		return errors.New("统一社会信用代码校验位不对")
	}
	return nil
}

// NormalizeIDNo 去空白并转大写。
func NormalizeIDNo(s string) string {
	return strings.ToUpper(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s))
}

// ValidPersonName 校验个人姓名：2–30 字，只含汉字、字母、间隔号「·」和空格。
func ValidPersonName(s string) error {
	n := utf8.RuneCountInString(s)
	if n < 2 || n > 30 {
		return errors.New("姓名 2–30 字")
	}
	for _, r := range s {
		if !(unicode.Is(unicode.Han, r) || unicode.IsLetter(r) || r == '·' || r == '•' || r == ' ') {
			return errors.New("姓名只能包含汉字、字母和间隔号")
		}
	}
	return nil
}

// ValidOrgName 校验企业名称：2–100 字，不含控制字符。
func ValidOrgName(s string) error {
	n := utf8.RuneCountInString(s)
	if n < 2 || n > 100 {
		return errors.New("企业名称 2–100 字")
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return errors.New("企业名称含非法字符")
		}
	}
	return nil
}

// ValidEmail 做最基本的邮箱格式校验。
func ValidEmail(s string) error {
	if len(s) > 254 {
		return errors.New("邮箱过长")
	}
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || !strings.Contains(s[strings.LastIndexByte(s, '@')+1:], ".") {
		return errors.New("邮箱格式不对")
	}
	return nil
}

// MaskName 把个人姓名脱敏为「张*」「欧阳**」：只留第一个字。
func MaskName(s string) string {
	r := []rune(s)
	if len(r) <= 1 {
		return "*"
	}
	return string(r[0]) + strings.Repeat("*", len(r)-1)
}

// MaskIDTail 用后四位拼脱敏证件号（库里只有后四位明文）。
func MaskIDTail(tail string) string { return strings.Repeat("*", 14) + tail }

// ParseDate 解析 "2006-01-02"。
func ParseDate(s string) (time.Time, error) { return time.ParseInLocation(time.DateOnly, s, time.UTC) }

// 增值税法第 15 条：卖家企业实名只接受境内主体。境外单位在境内发生应税交易的扣缴义务人是购买方，
// 平台无法代扣；关联的香港公司也不能作为境内站卖家或供应商。
// 判定只用能确定的信号，不猜：统一社会信用代码第 3～4 位（登记管理机关行政区划的省级代码）是 71 台湾、81 香港、82 澳门的，
// 以及名称是境外主体写法的（没有汉字、以 Limited / Ltd / Inc / LLC / GmbH 等结尾、标明「（香港）」）。
// 以港澳台地名开头的只算弱信号：境内「字号（行政区划）」式名称（如「澳门豆捞（深圳）餐饮管理有限公司」）
// 统一社会信用代码有效且登记机关在内地、名称里标明了内地行政区划的，不拒；否则照拒（如「香港示例有限公司」）。
// 名称里带 Hong Kong 的同理，代码有效且登记机关在内地的不拒。
var (
	foreignNameRe = regexp.MustCompile(`(?i)([（(]\s*(香港|澳门|澳門|台湾|台灣|HK|HONG\s*KONG)\s*[)）]|\b(limited|ltd\.?|inc\.?|incorporated|llc|l\.l\.c\.|gmbh|pte\.?|corp\.?|corporation|co\.,?\s*ltd\.?)\s*$)`)
	foreignPrefRe = regexp.MustCompile(`^\s*(香港|澳门|澳門|台湾|台灣)`)
	hongKongRe    = regexp.MustCompile(`(?i)hong\s*kong`)
	regionPartRe  = regexp.MustCompile(`[（(]\s*\p{Han}{2,}\s*[)）]`)
	hanRe         = regexp.MustCompile(`\p{Han}`)
)

// mainlandDivision：统一社会信用代码第 3～4 位是内地省级行政区划代码（10 = 国家级登记机关）。
func mainlandDivision(code string) bool {
	if len(code) != 18 {
		return false
	}
	switch p := code[2:4]; p {
	case "10", "11", "12", "13", "14", "15", "21", "22", "23", "31", "32", "33", "34", "35", "36", "37",
		"41", "42", "43", "44", "45", "46", "50", "51", "52", "53", "54", "61", "62", "63", "64", "65":
		return true
	}
	return false
}

// DomesticEntity 校验企业名称与统一社会信用代码不是境外主体（code 为空时只看名称）。
func DomesticEntity(name, code string) error {
	n := strings.TrimSpace(name)
	if len(hanRe.FindAllString(n, 2)) < 2 || foreignNameRe.MatchString(n) {
		return errors.New("不接受境外主体（含港澳台）实名，请使用在中国境内登记、有统一社会信用代码的主体")
	}
	if len(code) == 18 {
		switch code[2:4] {
		case "71", "81", "82":
			return errors.New("统一社会信用代码的登记机关在港澳台，不接受境外主体实名")
		}
	}
	mainland := ValidUSCC(code) == nil && mainlandDivision(code)
	if (foreignPrefRe.MatchString(n) && !(mainland && regionPartRe.MatchString(n))) || (hongKongRe.MatchString(n) && !mainland) {
		return errors.New("不接受境外主体（含港澳台）实名，请使用在中国境内登记、有统一社会信用代码的主体")
	}
	return nil
}
