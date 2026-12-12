package tsgen

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
)

type inner struct {
	A string `json:"a"`
}

type base struct {
	ID string `json:"id"`
}

type flat struct {
	X int `json:"x"`
}

type sample struct {
	base
	flat
	Name     string            `json:"name"`
	Opt      *string           `json:"opt"`
	OptOmit  *int64            `json:"opt_omit,omitempty"`
	Omit     string            `json:"omit,omitempty"`
	Big      int64             `json:"big,string"`
	At       time.Time         `json:"at"`
	AtPtr    *time.Time        `json:"at_ptr"`
	Amount   money.Micros      `json:"amount"`
	Status   enum.KYCStatus    `json:"status"`
	StatusP  *enum.KYCStatus   `json:"status_p"`
	Flags    enum.HoldFlags    `json:"flags"`
	Tags     []string          `json:"tags"`
	Inners   []inner           `json:"inners"`
	Anon     []struct{ B int } `json:"anon"`
	AnonPtrs []*struct {
		C bool `json:"c"`
	} `json:"anon_ptrs"`
	M       map[string]int64 `json:"m"`
	Raw     json.RawMessage  `json:"raw"`
	RawT    json.RawMessage  `json:"raw_t" ts:"Inner | null"`
	Any     any              `json:"any"`
	Skip    string           `json:"-"`
	private string
	NoTag   bool
}

func TestGenerate(t *testing.T) {
	out, err := Generate([]File{
		{Name: "a", Doc: "说明", Types: []Type{Of[sample]("Sample"), Of[base]("Base")}},
		{Name: "b", Types: []Type{Of[inner]("Inner")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	a := out["a.ts"]
	for _, want := range []string{
		Header + "\n// 说明\n",
		"import type { ISOTime, Micro } from '../types'\n",
		"import type { Inner } from './b'\n",
		"import type { HoldFlag, KYCStatus } from './enums'\n",
		"export interface Sample extends Base {\n  x: number\n  name: string\n",
		"  opt: string | null\n",
		"  opt_omit?: number\n",
		"  omit?: string\n",
		"  big: string\n",
		"  at: ISOTime\n  at_ptr: ISOTime | null\n  amount: Micro\n",
		"  status: KYCStatus\n  status_p: KYCStatus | null\n  flags: HoldFlag[]\n",
		"  tags: string[]\n  inners: Inner[]\n  anon: { B: number }[]\n  anon_ptrs: { c: boolean }[]\n",
		"  m: Record<string, number>\n  raw: unknown\n  raw_t: Inner | null\n  any: unknown\n  NoTag: boolean\n}\n",
	} {
		if !strings.Contains(a, want) {
			t.Errorf("a.ts 缺少 %q\n---\n%s", want, a)
		}
	}
	if strings.Contains(a, "Skip") || strings.Contains(a, "private") {
		t.Error("json:\"-\" 与未导出字段不应生成")
	}
	e := out["enums.ts"]
	if !strings.Contains(e, "export type KYCStatus = 'pending' | 'need_more' | 'approved' | 'rejected' | 'expired'\n") {
		t.Errorf("enums.ts:\n%s", e)
	}
	if !strings.Contains(e, "export type HoldFlag = 'dispute' | ") {
		t.Errorf("enums.ts:\n%s", e)
	}
}

type pointerElem struct {
	P []*inner `json:"p"`
}

func TestSliceOfPointerUsesParens(t *testing.T) {
	out, err := Generate([]File{{Name: "a", Types: []Type{Of[pointerElem]("PE"), Of[inner]("Inner")}}})
	if err != nil {
		t.Fatal(err)
	}
	// 切片元素是指针：json 里元素本身不为 null 的情况由业务保证，这里按元素类型生成
	if !strings.Contains(out["a.ts"], "  p: Inner[]\n") {
		t.Errorf("%s", out["a.ts"])
	}
	if !topLevelUnion("A | null") || topLevelUnion("{ a: A | null }") || topLevelUnion("Record<string, A | B>") {
		t.Error("topLevelUnion")
	}
}

type custom struct{}

func (custom) MarshalJSON() ([]byte, error) { return []byte(`1`), nil }

type withCustom struct {
	C custom `json:"c"`
}

func TestErrors(t *testing.T) {
	if _, err := Generate([]File{{Name: "a", Types: []Type{Of[withCustom]("W")}}}); err == nil || !strings.Contains(err.Error(), "自定义了 JSON 编码") {
		t.Errorf("自定义编码应报错：%v", err)
	}
	if _, err := Generate([]File{{Name: "a", Types: []Type{Of[inner]("X"), Of[inner]("Y")}}}); err == nil {
		t.Error("同一类型重复登记应报错")
	}
	if _, err := Generate([]File{{Name: "a", Types: []Type{Of[inner]("X"), Of[base]("X")}}}); err == nil {
		t.Error("名字重复应报错")
	}
	if _, err := Generate([]File{{Name: EnumsFile, Types: []Type{Of[inner]("X")}}}); err == nil {
		t.Error("enums 文件名保留")
	}
}

func TestDeterministic(t *testing.T) {
	f := []File{{Name: "a", Types: []Type{Of[sample]("Sample"), Of[base]("Base")}}, {Name: "b", Types: []Type{Of[inner]("Inner")}}}
	x, _ := Generate(f)
	for i := 0; i < 5; i++ {
		y, _ := Generate(f)
		for k := range x {
			if x[k] != y[k] {
				t.Fatalf("%s 两次生成不同", k)
			}
		}
	}
}
