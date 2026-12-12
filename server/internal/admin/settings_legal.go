package admin

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"

	"speedtoken/server/internal/kyc"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/settings"
)

// 运营主体（operator_entity）与协议补充条款（agreement_clauses）的校验。
//
// 运营主体只能是境内主体（示例公司是境内站唯一的签约、收款、开票主体；香港公司不进系统配置）：
// 全称必填、不能是境外主体的写法；统一社会信用代码可以暂空（待填），填了必须过校验位且不是港澳台行政区划。

var clauseKeyRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)

func validOperatorEntity(val []byte) ([]byte, error) {
	var v settings.OperatorEntity
	dec := json.NewDecoder(bytes.NewReader(val))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return nil, httpx.BadRequest("运营主体的格式不正确：须包含全称、统一社会信用代码、住所、联系电话、电子邮箱，均为文本")
	}
	v.Name, v.USCC, v.Address = strings.TrimSpace(v.Name), kyc.NormalizeIDNo(v.USCC), strings.TrimSpace(v.Address)
	v.Phone, v.Email = strings.TrimSpace(v.Phone), strings.ToLower(strings.TrimSpace(v.Email))
	if err := kyc.ValidOrgName(v.Name); err != nil {
		return nil, httpx.BadRequest("运营主体全称：" + err.Error())
	}
	if err := kyc.DomesticEntity(v.Name, v.USCC); err != nil {
		return nil, httpx.BadRequest("运营主体：" + err.Error() + "（运营主体须为境内主体）")
	}
	if v.USCC != "" {
		if err := kyc.ValidUSCC(v.USCC); err != nil {
			return nil, httpx.BadRequest("运营主体统一社会信用代码：" + err.Error())
		}
	}
	if utf8.RuneCountInString(v.Address) > 200 || utf8.RuneCountInString(v.Phone) > 40 {
		return nil, httpx.BadRequest("运营主体住所最多 200 字、电话最多 40 字")
	}
	if v.Email != "" {
		if err := kyc.ValidEmail(v.Email); err != nil {
			return nil, httpx.BadRequest("运营主体邮箱：" + err.Error())
		}
	}
	return json.Marshal(v)
}

func validAgreementClauses(val []byte) ([]byte, error) {
	var m map[string]string
	if err := json.Unmarshal(val, &m); err != nil {
		return nil, httpx.BadRequest("协议补充条款须为 {条款键: 文案} 的对象，文案是字符串")
	}
	for k, v := range m {
		if !clauseKeyRe.MatchString(k) {
			return nil, httpx.BadRequest("协议补充条款的键只能是小写字母、数字、下划线：" + k)
		}
		if utf8.RuneCountInString(v) > 4000 {
			return nil, httpx.BadRequest("协议补充条款「" + k + "」最多 4000 字")
		}
		m[k] = strings.TrimSpace(v)
	}
	return json.Marshal(m)
}

// 收款方（offline_payee 户名）、卖家开票的购买方（platform_invoice_info 名称、税号）、
// 采购发票查验的购买方（invoice_buyer_name / invoice_buyer_tax_id）与运营主体是同一个法律事实，只能是运营主体本身：
// 填了就必须是境内主体、全称与 operator_entity.name 一致、税号与 operator_entity.uscc 一致（运营主体代码待填时不比税号）。
// 留空的不比（各自的读取处回落到运营主体）。其中任一项或运营主体改动时，把已填的几项都核一遍。
var entityKeys = []string{settings.OperatorEntityKey, "platform_invoice_info", "invoice_buyer_name", "invoice_buyer_tax_id", "offline_payee"}

func checkOperatorConsistency(cand map[string][]byte, changed map[string]bool) error {
	touched := false
	for _, k := range entityKeys {
		touched = touched || changed[k]
	}
	if !touched {
		return nil
	}
	var op settings.OperatorEntity
	_ = json.Unmarshal(cand[settings.OperatorEntityKey], &op)
	op.Name, op.USCC = strings.TrimSpace(op.Name), kyc.NormalizeIDNo(op.USCC)
	if op.Name == "" {
		op.Name = settings.DefaultOperatorName
	}
	same := func(what, name, taxNo string) error {
		name, taxNo = strings.TrimSpace(name), kyc.NormalizeIDNo(taxNo)
		if name != "" {
			if err := kyc.DomesticEntity(name, taxNo); err != nil {
				return httpx.BadRequest(what + "：" + err.Error() + "（须为运营主体）")
			}
			if name != op.Name {
				return httpx.BadRequest(what + "「" + name + "」与运营主体全称「" + op.Name + "」不一致（收款方、开票购买方均为运营主体，如需变更请先修改运营主体）")
			}
		}
		if taxNo != "" && op.USCC != "" && taxNo != op.USCC {
			return httpx.BadRequest(what + "的纳税人识别号与运营主体统一社会信用代码不一致")
		}
		return nil
	}
	var inv struct {
		Name  string `json:"name"`
		TaxNo string `json:"tax_no"`
	}
	_ = json.Unmarshal(cand["platform_invoice_info"], &inv)
	if err := same("平台开票信息", inv.Name, inv.TaxNo); err != nil {
		return err
	}
	var buyerName, buyerTax string
	_ = json.Unmarshal(cand["invoice_buyer_name"], &buyerName)
	_ = json.Unmarshal(cand["invoice_buyer_tax_id"], &buyerTax)
	if err := same("采购发票购买方", buyerName, buyerTax); err != nil {
		return err
	}
	var payee struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(cand["offline_payee"], &payee)
	return same("对公收款账户户名", payee.Name, "")
}
