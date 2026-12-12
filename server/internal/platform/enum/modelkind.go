package enum

// 向量与重排接口：目录模型的类型与两个新的调用类型。
// 码表不改 codes.go 的现有行：ModelKind 在本文件 init 里登记进 tables，CallType 的两个取值在 init 里追加进 tCallType。

// ModelKind 是 models_catalog.kind（迁移 20261121000101）。
const (
	ModelChat      int16 = 1 // chat 对话（/v1/chat/completions、/v1/messages、/v1/responses）
	ModelEmbedding int16 = 2 // embedding 向量（/v1/embeddings）
	ModelRerank    int16 = 3 // rerank 重排（/v1/rerank）
)

// CallType 的两个新取值（usage_records.call_type）；3、4 由 /v1/responses 那一组预留给这里。
const (
	CallEmbeddings int16 = 3 // /v1/embeddings
	CallRerank     int16 = 4 // /v1/rerank
)

// ModelKind 的具名类型：String/Code 返回英文码，JSON 与 Text 编解码用英文码。
type ModelKind int16

var tModelKind = newTable("ModelKind", []pair{{ModelChat, "chat"}, {ModelEmbedding, "embedding"}, {ModelRerank, "rerank"}})

func (v ModelKind) String() string                { return tModelKind.str(int16(v)) }
func (v ModelKind) Code() string                  { return tModelKind.code(int16(v)) }
func (v ModelKind) Valid() bool                   { return tModelKind.valid(int16(v)) }
func (v ModelKind) MarshalJSON() ([]byte, error)  { return tModelKind.marshalJSON(int16(v)) }
func (v *ModelKind) UnmarshalJSON(b []byte) error { return tModelKind.unmarshalJSON(b, (*int16)(v)) }
func (v ModelKind) MarshalText() ([]byte, error)  { return tModelKind.marshalText(int16(v)) }
func (v *ModelKind) UnmarshalText(b []byte) error { return tModelKind.unmarshalText(b, (*int16)(v)) }

// ParseModelKind 把英文码解析为库里的 int16；ModelKindCodes 返回全部英文码（按取值升序）。
func ParseModelKind(code string) (int16, error) { return tModelKind.parse(code) }
func ModelKindCodes() []string                  { return tModelKind.codes() }

// CallTypeOfKind 返回该类型模型对应的唯一调用类型；对话模型返回 0（chat / messages / responses 都可以）。
func CallTypeOfKind(kind int16) int16 {
	switch kind {
	case ModelEmbedding:
		return CallEmbeddings
	case ModelRerank:
		return CallRerank
	}
	return 0
}

// IsEmbedLike 表示调用类型是向量或重排：只计输入 token、没有输出、不流式。
func IsEmbedLike(callType int16) bool { return callType == CallEmbeddings || callType == CallRerank }

// extend 给已建好的码表追加取值（取值或英文码重复时 panic，与 newTable 同规则）。
func (t *table) extend(pairs ...pair) {
	for _, p := range pairs {
		if _, dup := t.byVal[p.v]; dup {
			panic("enum: " + t.name + " 取值重复")
		}
		if _, dup := t.byCode[p.code]; dup {
			panic("enum: " + t.name + " 英文码重复 " + p.code)
		}
		t.byVal[p.v] = p.code
		t.byCode[p.code] = p.v
		t.order = append(t.order, p.v)
	}
	sortOrder(t)
}

func sortOrder(t *table) {
	for i := 1; i < len(t.order); i++ {
		for j := i; j > 0 && t.order[j] < t.order[j-1]; j-- {
			t.order[j], t.order[j-1] = t.order[j-1], t.order[j]
		}
	}
}

func init() {
	tCallType.extend(pair{CallEmbeddings, "embeddings"}, pair{CallRerank, "rerank"})
	tables = append(tables, tModelKind)
}
