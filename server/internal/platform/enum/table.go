package enum

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ParseError 表示英文码不在该枚举的取值内。处理函数可直接包成 400 invalid_request。
type ParseError struct {
	Enum string
	Code string
}

func (e *ParseError) Error() string {
	return fmt.Sprintf("enum: %s 没有取值 %q", e.Enum, e.Code)
}

type pair struct {
	v    int16
	code string
}

// table 是一个枚举的数值 ↔ 英文码映射。
type table struct {
	name   string
	byVal  map[int16]string
	byCode map[string]int16
	order  []int16
}

func newTable(name string, pairs []pair) *table {
	t := &table{name: name, byVal: map[int16]string{}, byCode: map[string]int16{}}
	for _, p := range pairs {
		if _, dup := t.byVal[p.v]; dup {
			panic("enum: " + name + " 取值重复 " + strconv.Itoa(int(p.v)))
		}
		if _, dup := t.byCode[p.code]; dup {
			panic("enum: " + name + " 英文码重复 " + p.code)
		}
		t.byVal[p.v] = p.code
		t.byCode[p.code] = p.v
		t.order = append(t.order, p.v)
	}
	sort.Slice(t.order, func(i, j int) bool { return t.order[i] < t.order[j] })
	return t
}

func (t *table) code(v int16) string { return t.byVal[v] }

func (t *table) valid(v int16) bool { _, ok := t.byVal[v]; return ok }

func (t *table) str(v int16) string {
	if c, ok := t.byVal[v]; ok {
		return c
	}
	return t.name + "(" + strconv.Itoa(int(v)) + ")"
}

func (t *table) parse(code string) (int16, error) {
	if v, ok := t.byCode[strings.TrimSpace(code)]; ok {
		return v, nil
	}
	return 0, &ParseError{Enum: t.name, Code: code}
}

func (t *table) codes() []string {
	out := make([]string, len(t.order))
	for i, v := range t.order {
		out[i] = t.byVal[v]
	}
	return out
}

func (t *table) marshalJSON(v int16) ([]byte, error) {
	if c, ok := t.byVal[v]; ok {
		return json.Marshal(c)
	}
	if v == 0 {
		return []byte("null"), nil
	}
	return nil, fmt.Errorf("enum: %s 未定义的取值 %d 不能编码", t.name, v)
}

func (t *table) unmarshalJSON(b []byte, dst *int16) error {
	b = bytes.TrimSpace(b)
	if bytes.Equal(b, []byte("null")) {
		*dst = 0
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("enum: %s 应为字符串英文码", t.name)
	}
	v, err := t.parse(s)
	if err != nil {
		return err
	}
	*dst = v
	return nil
}

func (t *table) marshalText(v int16) ([]byte, error) {
	if c, ok := t.byVal[v]; ok {
		return []byte(c), nil
	}
	return nil, fmt.Errorf("enum: %s 未定义的取值 %d 不能编码", t.name, v)
}

func (t *table) unmarshalText(b []byte, dst *int16) error {
	v, err := t.parse(string(b))
	if err != nil {
		return err
	}
	*dst = v
	return nil
}

// Catalog 返回全部枚举的英文码清单（键是类型名，如 "ListingStatus"），可供前端或接口文档使用。
func Catalog() map[string][]string {
	out := make(map[string][]string, len(tables))
	for _, t := range tables {
		out[t.name] = t.codes()
	}
	return out
}

// ---- hold_flags 位图----

// HoldFlags 是 settlement_entries.hold_flags 的具名类型，JSON 编码为英文名数组（如 ["dispute","mismatch"]），0 编码为 []。
type HoldFlags int16

var holdOrder = []string{"dispute", "related_party", "concentration", "overdraft", "investigation", "mismatch", "orphan", "chargeback", "po_recovery"}

// Names 返回置位的英文名（按位序）。
func (f HoldFlags) Names() []string {
	out := []string{}
	for _, n := range holdOrder {
		if int16(f)&HoldFlagByName[n] != 0 {
			out = append(out, n)
		}
	}
	return out
}

// String 返回以逗号连接的英文名。
func (f HoldFlags) String() string { return strings.Join(f.Names(), ",") }

// MarshalJSON 编码为英文名数组；含未定义的位时报错。
func (f HoldFlags) MarshalJSON() ([]byte, error) {
	var known int16
	for _, b := range HoldFlagByName {
		known |= b
	}
	if int16(f)&^known != 0 {
		return nil, fmt.Errorf("enum: HoldFlags 含未定义的位 %#x", int16(f)&^known)
	}
	return json.Marshal(f.Names())
}

// UnmarshalJSON 接受英文名数组或 null。
func (f *HoldFlags) UnmarshalJSON(b []byte) error {
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		*f = 0
		return nil
	}
	var names []string
	if err := json.Unmarshal(b, &names); err != nil {
		return fmt.Errorf("enum: HoldFlags 应为字符串数组")
	}
	v, err := ParseHoldFlags(names...)
	if err != nil {
		return err
	}
	*f = HoldFlags(v)
	return nil
}

// ParseHoldFlags 把英文名解析为位图。
func ParseHoldFlags(names ...string) (int16, error) {
	var v int16
	for _, n := range names {
		bit, ok := HoldFlagByName[strings.TrimSpace(n)]
		if !ok {
			return 0, &ParseError{Enum: "HoldFlags", Code: n}
		}
		v |= bit
	}
	return v, nil
}
