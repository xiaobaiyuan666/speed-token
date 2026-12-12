// Package datapolicy 是挂牌「数据政策」的结构化字段。
//
// 键与采购单 data_terms（procurement，管理端约定）相同，两边共用这一个解析：
//
//	retention       留存方式：none 不留存 / temporary 临时留存 / stored 长期留存
//	retention_days  留存天数（1～3650；retention = none 时不填）
//	training        是否用于训练：true / false
//	region          存储地域：domestic 境内 / overseas 境外
//	policy_url      政策链接（https；官方直连挂牌通常填厂商的数据政策页）
//	note            补充说明（≤ 200 字）
//
// 每一项缺省或 null = 「未声明」；全部未声明时整个政策为 nil（买家端显示「未声明」）。
// 这是卖家的自我声明，平台无法核实，前台文案不能写成平台保证。
package datapolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"unicode/utf8"
)

// 取值。
const (
	RetentionNone      = "none"
	RetentionTemporary = "temporary"
	RetentionStored    = "stored"
	RegionDomestic     = "domestic"
	RegionOverseas     = "overseas"
)

// 长度上限。
const (
	MaxRetentionDays = 3650
	MaxNoteRunes     = 200
	MaxURLLen        = 500
)

// Policy 是一份数据政策。nil 指针 = 该项未声明。
type Policy struct {
	Retention     *string `json:"retention"`
	RetentionDays *int    `json:"retention_days"`
	Training      *bool   `json:"training"`
	Region        *string `json:"region"`
	PolicyURL     *string `json:"policy_url"`
	Note          *string `json:"note"`
}

// Empty 报告是否一项都没有声明。
func (p *Policy) Empty() bool {
	return p == nil || (p.Retention == nil && p.RetentionDays == nil && p.Training == nil && p.Region == nil && p.PolicyURL == nil && p.Note == nil)
}

// Normalize 返回规范形式：全部未声明为 nil；retention = none 时去掉 retention_days；字符串去首尾空白，空串视为未声明。
func Normalize(p *Policy) *Policy {
	if p == nil {
		return nil
	}
	c := *p
	trim := func(s *string) *string {
		if s == nil {
			return nil
		}
		v := strings.TrimSpace(*s)
		if v == "" {
			return nil
		}
		return &v
	}
	c.Retention, c.Region, c.PolicyURL, c.Note = trim(c.Retention), trim(c.Region), trim(c.PolicyURL), trim(c.Note)
	if c.Retention != nil && *c.Retention == RetentionNone {
		c.RetentionDays = nil
	}
	if c.Empty() {
		return nil
	}
	return &c
}

// Validate 校验卖家提交的政策（已 Normalize）。返回的错误文案可直接给卖家看。
func Validate(p *Policy) error {
	if p == nil {
		return nil
	}
	if p.Retention != nil {
		switch *p.Retention {
		case RetentionNone, RetentionTemporary, RetentionStored:
		default:
			return errors.New("data_policy.retention 只能是 none（不留存）、temporary（临时留存）或 stored（长期留存）")
		}
	}
	if p.RetentionDays != nil {
		if *p.RetentionDays < 1 || *p.RetentionDays > MaxRetentionDays {
			return errors.New("data_policy.retention_days 须是 1～3650 的整数")
		}
		if p.Retention == nil {
			return errors.New("填了留存天数时须同时选择留存方式")
		}
	}
	if p.Region != nil && *p.Region != RegionDomestic && *p.Region != RegionOverseas {
		return errors.New("data_policy.region 只能是 domestic（境内）或 overseas（境外）")
	}
	if p.PolicyURL != nil {
		s := *p.PolicyURL
		u, err := url.Parse(s)
		if len(s) > MaxURLLen || err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			return errors.New("data_policy.policy_url 须是 https 开头、不超过 500 字符的网址")
		}
	}
	if p.Note != nil && utf8.RuneCountInString(*p.Note) > MaxNoteRunes {
		return errors.New("data_policy.note 不超过 200 字")
	}
	return nil
}

// Parse 解析并校验卖家提交的 JSON（null、{} 与全部未声明都返回 nil）。不认识的键拒绝（防止前端拼错键名被静默丢掉）。
func Parse(raw json.RawMessage) (*Policy, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	if len(raw) > 4096 {
		return nil, errors.New("data_policy 不超过 4KB")
	}
	var p Policy
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, errors.New("data_policy 须是对象，键只能是 retention、retention_days、training、region、policy_url、note")
	}
	n := Normalize(&p)
	if err := Validate(n); err != nil {
		return nil, err
	}
	return n, nil
}

// Lenient 宽松解析库里的 JSON（listings.data_policy、采购单 data_terms）：解析不了或取值不合规的项按未声明处理，不报错。
func Lenient(raw []byte) *Policy {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	var p Policy
	str := func(k string) *string {
		var s string
		if v, ok := m[k]; ok && json.Unmarshal(v, &s) == nil {
			return &s
		}
		return nil
	}
	p.Retention, p.Region, p.PolicyURL, p.Note = str("retention"), str("region"), str("policy_url"), str("note")
	if v, ok := m["retention_days"]; ok {
		var n int
		if json.Unmarshal(v, &n) == nil {
			p.RetentionDays = &n
		}
	}
	if v, ok := m["training"]; ok {
		var b bool
		if json.Unmarshal(v, &b) == nil {
			p.Training = &b
		}
	}
	n := Normalize(&p)
	if n == nil {
		return nil
	}
	// 逐项丢掉不合规的值
	if n.Retention != nil && Validate(&Policy{Retention: n.Retention}) != nil {
		n.Retention = nil
	}
	if n.RetentionDays != nil && (n.Retention == nil || *n.RetentionDays < 1 || *n.RetentionDays > MaxRetentionDays) {
		n.RetentionDays = nil
	}
	if n.Region != nil && Validate(&Policy{Region: n.Region}) != nil {
		n.Region = nil
	}
	if n.PolicyURL != nil && Validate(&Policy{PolicyURL: n.PolicyURL}) != nil {
		n.PolicyURL = nil
	}
	if n.Note != nil && utf8.RuneCountInString(*n.Note) > MaxNoteRunes {
		s := string([]rune(*n.Note)[:MaxNoteRunes])
		n.Note = &s
	}
	return Normalize(n)
}

// Marshal 把政策编码成存库的 JSON（nil 返回 nil，即 SQL NULL）。
func Marshal(p *Policy) []byte {
	p = Normalize(p)
	if p == nil {
		return nil
	}
	b, _ := json.Marshal(p)
	return b
}

// Equal 比较两份政策（按规范形式）。
func Equal(a, b *Policy) bool {
	return bytes.Equal(Marshal(a), Marshal(b))
}

// Worse 报告从 old 改到 new 是否对买家更不利（这类变更在售挂牌要公示后生效）：
// 任一项从「已声明」变为「未声明」；留存方式变宽（none < temporary < stored）；同一留存方式下留存天数变长；
// 训练从 false 变 true；地域从境内变境外。政策链接与补充说明的改动不算。
func Worse(old, new *Policy) bool {
	old, new = Normalize(old), Normalize(new)
	if old == nil {
		return false // 原来什么都没声明，补充声明不会更差
	}
	if new == nil {
		return true
	}
	rank := map[string]int{RetentionNone: 0, RetentionTemporary: 1, RetentionStored: 2}
	if old.Retention != nil {
		if new.Retention == nil || rank[*new.Retention] > rank[*old.Retention] {
			return true
		}
		if *new.Retention == *old.Retention && old.RetentionDays != nil &&
			(new.RetentionDays == nil || *new.RetentionDays > *old.RetentionDays) {
			return true
		}
	}
	if old.Training != nil && (new.Training == nil || (*new.Training && !*old.Training)) {
		return true
	}
	if old.Region != nil && (new.Region == nil || (*new.Region == RegionOverseas && *old.Region == RegionDomestic)) {
		return true
	}
	return false
}

// Effective 返回读取时刻的生效政策与仍在公示中的政策（pending 到点即视为生效，不需要定时任务）。
// pendingRaw 为 {} 表示公示期满后撤回全部声明。
func Effective(curRaw, pendingRaw []byte, effectiveAtPassed bool) (cur, pending *Policy) {
	cur = Lenient(curRaw)
	if len(bytes.TrimSpace(pendingRaw)) == 0 {
		return cur, nil
	}
	p := Lenient(pendingRaw)
	if effectiveAtPassed {
		return p, nil
	}
	if p == nil {
		p = &Policy{} // 公示中的「撤回全部声明」：对外给空对象
	}
	return cur, p
}
