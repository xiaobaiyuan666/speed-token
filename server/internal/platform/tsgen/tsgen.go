// Package tsgen 按 Go 结构体的 json tag 生成 TypeScript 类型。只用 reflect，不加依赖；命令行在 server/cmd/tsgen。
//
// 映射约定（与 web/src/api/types.ts 一致）：
//   - time.Time → ISOTime（ISO 8601 字符串）；money.Micros → Micro；money.UnitPrice → MicroPerMTok；money.PPM → Ppm
//   - 数字（含 int64 微元）→ number；带 `json:",string"` 的 → string；bool → boolean；string → string
//   - 指针 → T | null；omitempty → 可选字段（指针 + omitempty 时不会出现 null，只写可选）
//   - enum 包的具名码（有 Code() string 与 Valid() bool 的整数类型）→ 英文码联合类型，写进 enums.ts
//   - 切片 → T[]（[]byte → string）；map[K]V → Record<string, V>；json.RawMessage、interface{} → unknown
//   - 已登记的具名结构体按名字引用（跨文件自动 import type）；未登记的内联成对象字面量
//   - 嵌入结构体：已登记的写 extends，未登记的字段平铺
//   - 字段可用 `ts:"..."` 覆盖类型（如 json.RawMessage 实际是某个已登记的结构体），其中的已登记名字会自动 import
package tsgen

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/money"
)

// Type 是一个要生成的类型：TS 名字与 Go 类型。
type Type struct {
	Name string
	T    reflect.Type
}

// Of 登记 Go 类型 V，生成为 TS 的 name。V 可以是包内未导出的结构体（由该包自己登记）。
func Of[V any](name string) Type { return Type{Name: name, T: reflect.TypeOf((*V)(nil)).Elem()} }

// File 是一个生成文件（web/src/api/generated/<Name>.ts）。
type File struct {
	Name  string // 不带扩展名，如 kyc
	Doc   string // 文件头说明（对应的后端位置）
	Types []Type
}

// EnumsFile 是枚举联合类型所在文件名。
const EnumsFile = "enums"

// Header 是每个生成文件的第一行。
const Header = "// 由 server/cmd/tsgen 生成。修改后端 DTO 后，在 server/ 下执行 make tsgen。"

var builtin = map[reflect.Type]string{
	reflect.TypeOf(time.Time{}):          "ISOTime",
	reflect.TypeOf(money.Micros(0)):      "Micro",
	reflect.TypeOf(money.UnitPrice(0)):   "MicroPerMTok",
	reflect.TypeOf(money.PPM(0)):         "Ppm",
	reflect.TypeOf([]byte(nil)):          "string",
	reflect.TypeOf(json.RawMessage(nil)): "unknown",
	reflect.TypeOf(struct{}{}):           "Record<string, never>",
	reflect.TypeOf((*any)(nil)).Elem():   "unknown",
	reflect.TypeOf((*error)(nil)).Elem(): "unknown",
}

// commonTypes 是从 ../types 引入的别名。
var commonTypes = map[string]bool{"ISOTime": true, "Micro": true, "MicroPerMTok": true, "Ppm": true}

var (
	marshaler = reflect.TypeOf((*interface{ MarshalJSON() ([]byte, error) })(nil)).Elem()
	enumIface = reflect.TypeOf((*interface {
		Code() string
		Valid() bool
	})(nil)).Elem()
	identRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
)

type gen struct {
	names map[reflect.Type]string // 已登记类型 → TS 名
	owner map[string]string       // TS 名 → 所在文件
	enums map[string][]string     // 枚举名 → 英文码（按取值升序）
	enumT map[string]reflect.Type
	// 当前文件
	file    string
	imports map[string]map[string]bool // 文件 → 名字
}

// Generate 生成全部文件，返回 文件名（带 .ts） → 内容。
func Generate(files []File) (map[string]string, error) {
	g := &gen{names: map[reflect.Type]string{}, owner: map[string]string{}, enums: map[string][]string{}, enumT: map[string]reflect.Type{}}
	for _, f := range files {
		if f.Name == EnumsFile {
			return nil, fmt.Errorf("tsgen: 文件名 %s 保留给枚举", EnumsFile)
		}
		for _, t := range f.Types {
			if t.T.Kind() != reflect.Struct {
				return nil, fmt.Errorf("tsgen: %s 不是结构体", t.Name)
			}
			if prev, ok := g.names[t.T]; ok {
				return nil, fmt.Errorf("tsgen: %s 重复登记（已登记为 %s）", t.T, prev)
			}
			if prev, ok := g.owner[t.Name]; ok {
				return nil, fmt.Errorf("tsgen: 名字 %s 重复（已在 %s）", t.Name, prev)
			}
			g.names[t.T] = t.Name
			g.owner[t.Name] = f.Name
		}
	}
	out := map[string]string{}
	for _, f := range files {
		g.file = f.Name
		g.imports = map[string]map[string]bool{}
		var body strings.Builder
		for _, t := range f.Types {
			s, err := g.decl(t)
			if err != nil {
				return nil, err
			}
			body.WriteString(s)
		}
		var b strings.Builder
		b.WriteString(Header + "\n")
		if f.Doc != "" {
			b.WriteString("// " + f.Doc + "\n")
		}
		b.WriteString(g.importLines())
		b.WriteString(body.String())
		out[f.Name+".ts"] = b.String()
	}
	if len(g.enums) > 0 {
		var b strings.Builder
		b.WriteString(Header + "\n")
		b.WriteString("// 后端 internal/platform/enum 的英文码（按库里取值升序）。\n")
		names := make([]string, 0, len(g.enums))
		for n := range g.enums {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			quoted := make([]string, len(g.enums[n]))
			for i, c := range g.enums[n] {
				quoted[i] = "'" + c + "'"
			}
			if len(quoted) == 0 {
				quoted = []string{"string"}
			}
			fmt.Fprintf(&b, "\nexport type %s = %s\n", n, strings.Join(quoted, " | "))
		}
		out[EnumsFile+".ts"] = b.String()
	}
	return out, nil
}

func (g *gen) use(file, name string) {
	if file == g.file {
		return
	}
	if g.imports[file] == nil {
		g.imports[file] = map[string]bool{}
	}
	g.imports[file][name] = true
}

func (g *gen) importLines() string {
	files := make([]string, 0, len(g.imports))
	for f := range g.imports {
		files = append(files, f)
	}
	sort.Strings(files)
	var b strings.Builder
	for _, f := range files {
		names := make([]string, 0, len(g.imports[f]))
		for n := range g.imports[f] {
			names = append(names, n)
		}
		sort.Strings(names)
		path := "./" + f
		if f == "../types" {
			path = f
		}
		fmt.Fprintf(&b, "import type { %s } from '%s'\n", strings.Join(names, ", "), path)
	}
	return b.String()
}

type field struct {
	name     string
	ts       string
	optional bool
}

func (g *gen) decl(t Type) (string, error) {
	var ext []string
	fields, err := g.fields(t.T, &ext, t.Name)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n/** Go：%s */\nexport interface %s", t.T.String(), t.Name)
	if len(ext) > 0 {
		b.WriteString(" extends " + strings.Join(ext, ", "))
	}
	b.WriteString(" {\n")
	for _, f := range fields {
		opt := ""
		if f.optional {
			opt = "?"
		}
		fmt.Fprintf(&b, "  %s%s: %s\n", f.name, opt, f.ts)
	}
	b.WriteString("}\n")
	return b.String(), nil
}

// fields 收集结构体 st 的 JSON 字段；ext 非 nil 时，已登记的嵌入结构体写进 ext（extends），否则平铺。
func (g *gen) fields(st reflect.Type, ext *[]string, where string) ([]field, error) {
	var out []field
	seen := map[string]int{}
	add := func(f field) {
		if i, ok := seen[f.name]; ok { // 外层字段覆盖嵌入字段（与 encoding/json 一致）
			out[i] = f
			return
		}
		seen[f.name] = len(out)
		out = append(out, f)
	}
	for i := 0; i < st.NumField(); i++ {
		sf := st.Field(i)
		tag := sf.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if sf.Anonymous && name == "" {
			et := sf.Type
			if et.Kind() == reflect.Pointer {
				et = et.Elem()
			}
			if et.Kind() == reflect.Struct {
				if n, ok := g.names[et]; ok && ext != nil {
					g.use(g.owner[n], n)
					*ext = append(*ext, n)
					continue
				}
				sub, err := g.fields(et, nil, where+"."+sf.Name)
				if err != nil {
					return nil, err
				}
				for _, f := range sub {
					add(f)
				}
				continue
			}
		}
		if !sf.IsExported() {
			continue
		}
		if name == "" {
			name = sf.Name
		}
		f := field{name: name, optional: hasOpt(opts, "omitempty") || hasOpt(opts, "omitzero")}
		if o := sf.Tag.Get("ts"); o != "" {
			f.ts = g.override(o)
		} else {
			ts, err := g.typ(sf.Type, hasOpt(opts, "string"), where+"."+sf.Name)
			if err != nil {
				return nil, err
			}
			if sf.Type.Kind() == reflect.Pointer && !f.optional {
				ts += " | null"
			}
			f.ts = ts
		}
		add(f)
	}
	return out, nil
}

func hasOpt(opts, o string) bool {
	for _, x := range strings.Split(opts, ",") {
		if x == o {
			return true
		}
	}
	return false
}

func (g *gen) override(o string) string {
	for _, id := range identRe.FindAllString(o, -1) {
		if f, ok := g.owner[id]; ok {
			g.use(f, id)
		} else if commonTypes[id] {
			g.use("../types", id)
		}
	}
	return o
}

func (g *gen) typ(t reflect.Type, asString bool, where string) (string, error) {
	if n, ok := g.names[t]; ok {
		g.use(g.owner[n], n)
		return n, nil
	}
	if s, ok := builtin[t]; ok {
		if commonTypes[s] {
			g.use("../types", s)
		}
		return s, nil
	}
	if t == reflect.TypeOf(enum.HoldFlags(0)) { // 位图，编码为英文名数组
		return g.holdFlags() + "[]", nil
	}
	if t.Implements(enumIface) && isInt(t.Kind()) {
		return g.enum(t), nil
	}
	if t.Kind() == reflect.Pointer {
		return g.typ(t.Elem(), asString, where)
	}
	if t.Implements(marshaler) || reflect.PointerTo(t).Implements(marshaler) {
		return "", fmt.Errorf("tsgen: %s 的类型 %s 自定义了 JSON 编码，请在 builtin 里登记映射或用 ts tag 覆盖", where, t)
	}
	switch {
	case asString && (isInt(t.Kind()) || isFloat(t.Kind()) || t.Kind() == reflect.Bool || t.Kind() == reflect.String):
		return "string", nil
	case isInt(t.Kind()) || isFloat(t.Kind()):
		return "number", nil
	}
	switch t.Kind() {
	case reflect.Bool:
		return "boolean", nil
	case reflect.String:
		return "string", nil
	case reflect.Interface:
		return "unknown", nil
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 && t.Kind() == reflect.Slice {
			return "string", nil
		}
		el, err := g.typ(t.Elem(), false, where+"[]")
		if err != nil {
			return "", err
		}
		if topLevelUnion(el) {
			el = "(" + el + ")"
		}
		return el + "[]", nil
	case reflect.Map:
		v, err := g.typ(t.Elem(), false, where+"{}")
		if err != nil {
			return "", err
		}
		return "Record<string, " + v + ">", nil
	case reflect.Struct:
		fs, err := g.fields(t, nil, where)
		if err != nil {
			return "", err
		}
		if len(fs) == 0 {
			return "Record<string, never>", nil
		}
		parts := make([]string, len(fs))
		for i, f := range fs {
			opt := ""
			if f.optional {
				opt = "?"
			}
			parts[i] = f.name + opt + ": " + f.ts
		}
		return "{ " + strings.Join(parts, "; ") + " }", nil
	}
	return "", fmt.Errorf("tsgen: %s 的类型 %s 不支持", where, t)
}

// topLevelUnion 判断类型表达式最外层有没有 | 或 &（有则做数组元素时要加括号）。
func topLevelUnion(s string) bool {
	depth := 0
	for _, r := range s {
		switch r {
		case '{', '(', '<', '[':
			depth++
		case '}', ')', '>', ']':
			depth--
		case '|', '&':
			if depth == 0 {
				return true
			}
		}
	}
	return false
}

func isInt(k reflect.Kind) bool {
	switch k {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	}
	return false
}

func isFloat(k reflect.Kind) bool { return k == reflect.Float32 || k == reflect.Float64 }

// enum 枚举 int16 全部取值，收集 Valid 的英文码。
func (g *gen) enum(t reflect.Type) string {
	name := t.Name()
	if prev, ok := g.enumT[name]; ok && prev != t {
		name = strings.ReplaceAll(t.PkgPath(), "/", "_") + "_" + name
	}
	if _, ok := g.enums[name]; !ok {
		var codes []string
		lo, hi := int64(-32768), int64(32767)
		if t.Kind() == reflect.Uint8 || t.Kind() == reflect.Int8 {
			lo, hi = -128, 255
		}
		for v := lo; v <= hi; v++ {
			rv := reflect.New(t).Elem()
			if isUint(t.Kind()) {
				if v < 0 {
					continue
				}
				rv.SetUint(uint64(v))
			} else {
				if rv.OverflowInt(v) {
					continue
				}
				rv.SetInt(v)
			}
			e := rv.Interface().(interface {
				Code() string
				Valid() bool
			})
			if e.Valid() {
				codes = append(codes, e.Code())
			}
		}
		g.enums[name] = codes
		g.enumT[name] = t
	}
	g.use(EnumsFile, name)
	return name
}

// holdFlags 登记暂挂标记（enum.HoldFlagByName，按位升序）。
func (g *gen) holdFlags() string {
	const name = "HoldFlag"
	if _, ok := g.enums[name]; !ok {
		codes := make([]string, 0, len(enum.HoldFlagByName))
		for c := range enum.HoldFlagByName {
			codes = append(codes, c)
		}
		sort.Slice(codes, func(i, j int) bool { return enum.HoldFlagByName[codes[i]] < enum.HoldFlagByName[codes[j]] })
		g.enums[name] = codes
		g.enumT[name] = reflect.TypeOf(enum.HoldFlags(0))
	}
	g.use(EnumsFile, name)
	return name
}

func isUint(k reflect.Kind) bool {
	switch k {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	}
	return false
}
