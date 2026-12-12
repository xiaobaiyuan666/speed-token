// Package tokenizer 是真实分词器：按官方词表把文本切成 token 并计数，供计量交叉校验判罚、验真测附加量使用。
//
// 已接入（词表文件随代码打包在 data/，运行时不联网；加载时核对原文件 SHA256，不一致就当作不可用）：
//
//	o200k_base   OpenAI GPT-4o / GPT-4.1 / o 系列（tiktoken 官方词表）
//	cl100k_base  OpenAI GPT-4 / GPT-3.5（tiktoken 官方词表）
//	deepseek_v3  DeepSeek V3 / V3.1 / R1（HF tokenizer.json，字节级 BPE；V3、V3-0324、V3.1 的词表与合并表相同）
//
// 实现：预切分用 github.com/dlclark/regexp2（与 tiktoken、HF 的正则逐字相同，cl100k 的占有量词改写成等价的原子组），
// 切出的每段做字节级 BPE（tiktoken 按「合并结果的 rank」、HF 按「合并表里这一对的序号」，两种都是每轮合并优先级最小、
// 并列取最左的一对）。合并用链表 + 小根堆，单段再长也是 O(n log n)，不会被超长无空格输入拖成平方复杂度。
// 正确性由 golden 测试保证：testdata/golden.json 是官方实现（tiktoken 0.14.0、tokenizers 0.23.3）对几百段文本的计数，逐条相等。
//
// 只数文本 token，不含聊天模板（每条消息、每个请求的固定开销由基线拟合，见 tokencount.FitTokenizer）。
// 用户文本里出现的特殊 token 字面量：OpenAI 按普通文本切（与 API 一致，encode_ordinary）；DeepSeek 按 HF 的 added_tokens 识别为 1 个 token。
package tokenizer

import (
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

//go:embed data/*.gz
var dataFS embed.FS

// 分词器名（存进 meter_coef.tokenizer.name）。
const (
	O200kBase  = "o200k_base"
	CL100kBase = "cl100k_base"
	DeepSeekV3 = "deepseek_v3"
)

// Info 是一个分词器的来源信息（管理端与文档展示用）。
type Info struct {
	Name    string `json:"name"`
	Family  string `json:"family"`              // 适用的模型家族（说明用，选择不靠它：靠基线样本拟合）
	Source  string `json:"source"`              // 官方下载地址
	License string `json:"license"`             // 许可
	SHA256  string `json:"sha256"`              // 原文件（未压缩）的 SHA256
	File    string `json:"file"`                // data/ 下的压缩文件
	Format  string `json:"format"`              // tiktoken | hf
	Default int64  `json:"default_per_message"` // 样本分不出每条消息开销时用的默认值（官方聊天模板每条消息的固定 token）
	// RoleMax 是官方聊天模板里各角色每条消息格式开销的上界（token），只用于分词样本没覆盖的角色（样本都是 user，或 system + user）：
	// 网关按 max(拟合的每条消息开销, RoleMax[角色]) 计。取上界是为了不把诚实卖家判成虚报（多算只会让少量虚报漏判）。
	// 例：DeepSeek 历史 assistant 消息是 <｜Assistant｜>（V3.1 另有 </think>）+ 内容 + <｜end▁of▁sentence｜>，每条 2～3 个，user 只有 <｜User｜> 1 个。
	RoleMax map[string]int64 `json:"role_max,omitempty"`
	// NameTokens 是消息带 name 字段时官方另加的格式开销（OpenAI 每个 name 1 个；name 文本本身照常数）。
	NameTokens int64 `json:"name_tokens,omitempty"`
}

// infos 按「并列时优先」的顺序排列。
var infos = []Info{
	{Name: O200kBase, Family: "OpenAI GPT-4o / GPT-4.1 / o1 / o3 / GPT-5 等", Source: "https://openaipublic.blob.core.windows.net/encodings/o200k_base.tiktoken",
		License: "MIT（openai/tiktoken）", SHA256: "446a9538cb6c348e3516120d7c08b09f57c36495e2acfffe59a5bf8b0cfb1a2d", File: "data/o200k_base.tiktoken.gz", Format: "tiktoken", Default: 4, NameTokens: 1},
	{Name: CL100kBase, Family: "OpenAI GPT-4 / GPT-3.5-turbo / text-embedding-3", Source: "https://openaipublic.blob.core.windows.net/encodings/cl100k_base.tiktoken",
		License: "MIT（openai/tiktoken）", SHA256: "223921b76ee99bde995b7ff738513eef100fb51d18c93597a113bcffe865b2a7", File: "data/cl100k_base.tiktoken.gz", Format: "tiktoken", Default: 4, NameTokens: 1},
	{Name: DeepSeekV3, Family: "DeepSeek V3 / V3-0324 / V3.1 / R1（deepseek-chat、deepseek-reasoner）", Source: "https://huggingface.co/deepseek-ai/DeepSeek-V3-0324/resolve/main/tokenizer.json",
		License: "MIT（deepseek-ai/DeepSeek-V3-0324 仓库 LICENSE）", SHA256: "621ac2e32d0dba658404412318818aaa8ce8cda492e59830109d8da6b517fb41", File: "data/deepseek_v3.tokenizer.json.gz", Format: "hf", Default: 1,
		RoleMax: map[string]int64{"assistant": 3}},
}

// Infos 返回全部分词器的来源信息（候选顺序）。
func Infos() []Info { return append([]Info(nil), infos...) }

// Names 返回全部分词器名（候选顺序）。
func Names() []string {
	out := make([]string, len(infos))
	for i, x := range infos {
		out[i] = x.Name
	}
	return out
}

// Lookup 返回分词器的来源信息。
func Lookup(name string) (Info, bool) {
	for _, x := range infos {
		if x.Name == name {
			return x, true
		}
	}
	return Info{}, false
}

// Tokenizer 是一个已加载的分词器（并发安全）。
type Tokenizer struct {
	info       Info
	split      splitter
	bpe        bpe
	added      []string // 文本里按 1 个 token 识别的字面量（HF added_tokens），按长度降序
	addedFirst string   // 这些字面量的首字符集合
	trie       *trieNode
}

// trieNode 是 added token 字面量的字节前缀树：在一个位置上判断「从这里起是不是某个字面量 / 某个字面量的真前缀」只需走一遍，
// 与字面量个数无关（逐个 HasPrefix 时 DeepSeek 的 818 个字面量让「<」密集的输入每 MB 多花 1 秒以上）。
type trieNode struct {
	next map[byte]*trieNode
	end  bool // 到这里正好是一个完整字面量
}

func newTrie(words []string) *trieNode {
	root := &trieNode{}
	for _, w := range words {
		n := root
		for i := 0; i < len(w); i++ {
			c := n.next[w[i]]
			if c == nil {
				if n.next == nil {
					n.next = map[byte]*trieNode{}
				}
				c = &trieNode{}
				n.next[w[i]] = c
			}
			n = c
		}
		n.end = true
	}
	return root
}

// match 返回 s 开头最长的完整字面量长度（没有为 0），以及 s 整个是不是某个字面量的真前缀（走到 s 末尾时还在树里且还有后续）。
func (n *trieNode) match(s string) (longest int, partial bool) {
	for i := 0; i < len(s); i++ {
		n = n.next[s[i]]
		if n == nil {
			return longest, false
		}
		if n.end {
			longest = i + 1
		}
	}
	return longest, len(n.next) > 0
}

// Name 是分词器名。
func (t *Tokenizer) Name() string { return t.info.Name }

// Info 是来源信息。
func (t *Tokenizer) Info() Info { return t.info }

// matchTimeout 是单次正则匹配的上限（防御性：三套正则都没有灾难性回溯，正常文本远低于这个值）。
const matchTimeout = 5 * time.Second

// ErrTimeout 是预切分超时（只在异常输入上出现）：调用方按「数不了」处理。
var ErrTimeout = errors.New("tokenizer: match timeout")

// Count 数一段文本的 token。
func (t *Tokenizer) Count(s string) (int, error) {
	n, _, err := t.count(s, 0)
	return n, err
}

// CountStable 数一段可能还没结束的文本（流式输出逐片累加用）：只数「后面再接文本也不会变」的部分，
// 返回数了多少 token 和数到的字节位置 cut（s[cut:] 留到下次与后续文本一起数）。做法是留下最后 holdback 段预切分结果不数：
// 预切分从左到右贪心，只有末尾一两段可能因为后续文本而改变（例如空白段的 (?!\S) 前瞻、数字每 3 位一组、连续汉字段）。
func (t *Tokenizer) CountStable(s string) (n, cut int, err error) {
	return t.count(s, holdback)
}

// holdback 是 CountStable 留下不数的预切分段数。
const holdback = 3

func (t *Tokenizer) count(s string, keep int) (int, int, error) {
	if s == "" {
		return 0, 0, nil
	}
	if t.trie == nil {
		return t.countPlainCut(s, keep)
	}
	// added_tokens：先按字面量切开，字面量各算 1 个 token，其余部分照常切分
	total, pos := 0, 0
	for {
		i, l := t.nextAdded(s[pos:])
		if i < 0 {
			break
		}
		n, err := t.countPlain(s[pos:pos+i], 0)
		if err != nil {
			return 0, 0, err
		}
		total += n + 1
		pos += i + l
	}
	end := len(s)
	// 流式：末尾可能是还没收全的 added token 字面量（例如 "<｜Us"），从它的起点往后都留到下次。
	// 只在最后一个完整字面量之后、最后「最长字面量长度」个字节里找一次（不递归：更早的位置后面再接文本也不会变成字面量）。
	if keep > 0 {
		if i := t.partialAdded(s[pos:]); i >= 0 {
			end = pos + i
		}
	}
	n, c, err := t.countPlainCut(s[pos:end], keep)
	if err != nil {
		return 0, 0, err
	}
	return total + n, pos + c, nil
}

func (t *Tokenizer) countPlain(s string, keep int) (int, error) {
	n, _, err := t.countPlainCut(s, keep)
	return n, err
}

// partialAdded 返回 s 末尾「某个 added token 的真前缀」的最早起点；没有返回 -1。只看最后「最长字面量长度」个字节。
func (t *Tokenizer) partialAdded(s string) int {
	for i := max(0, len(s)-len(t.added[0])+1); i < len(s); i++ { // added 按长度降序，[0] 最长
		if t.trie.next[s[i]] == nil {
			continue
		}
		if _, partial := t.trie.match(s[i:]); partial {
			return i
		}
	}
	return -1
}

// nextAdded 找 s 里最早出现的 added token（同一位置取最长），返回位置与长度；没有返回 -1。
// 做法：按字面量的首字符（DeepSeek 只有「<」）找候选位置，在候选位置上走一遍前缀树。
func (t *Tokenizer) nextAdded(s string) (int, int) {
	off := 0
	for {
		i := strings.IndexAny(s[off:], t.addedFirst)
		if i < 0 {
			return -1, 0
		}
		p := off + i
		if l, _ := t.trie.match(s[p:]); l > 0 {
			return p, l
		}
		_, w := utf8.DecodeRuneInString(s[p:])
		off = p + w
	}
}

// countPlainCut 预切分并逐段 BPE；keep > 0 时最后 keep 段不数，返回其起点（字节）。
func (t *Tokenizer) countPlainCut(s string, keep int) (int, int, error) {
	if s == "" {
		return 0, 0, nil
	}
	rs := []rune(s)
	st := getScratch()
	defer putScratch(st)
	pieces := st.pieces[:0]
	err := t.split.split(rs, func(a, b int) { pieces = append(pieces, [2]int{a, b}) })
	st.pieces = pieces
	if err != nil {
		return 0, 0, err
	}
	end := len(pieces)
	cut := len(s)
	if keep > 0 {
		if end <= keep {
			return 0, 0, nil
		}
		end -= keep
		cut = 0
		for _, r := range rs[:pieces[end][0]] {
			cut += utf8.RuneLen(r)
		}
	}
	n := 0
	for _, p := range pieces[:end] {
		buf := st.buf[:0]
		for _, r := range rs[p[0]:p[1]] {
			buf = utf8.AppendRune(buf, r)
		}
		st.buf = buf
		n += t.bpe.countPiece(buf, st)
	}
	return n, cut, nil
}

// ---- 注册表 ----

type entry struct {
	once sync.Once
	tk   *Tokenizer
	err  error
}

var registry = func() map[string]*entry {
	m := map[string]*entry{}
	for _, x := range infos {
		m[x.Name] = &entry{}
	}
	return m
}()

// Get 返回分词器（第一次调用时从打包的词表加载，之后复用）。name 不认识或词表损坏时返回错误。
func Get(name string) (*Tokenizer, error) {
	e, ok := registry[name]
	if !ok {
		return nil, fmt.Errorf("tokenizer: 不认识的分词器 %q", name)
	}
	e.once.Do(func() {
		info, _ := Lookup(name)
		e.tk, e.err = load(info)
	})
	return e.tk, e.err
}

// Warm 在后台加载分词器（网关拿到要用的分词器名时提前加载，首个请求不用等）。
func Warm(names ...string) {
	for _, n := range names {
		if _, ok := registry[n]; ok {
			go func(n string) { _, _ = Get(n) }(n)
		}
	}
}

// Available 报告分词器能不能用（会触发加载）。
func Available(name string) bool {
	_, err := Get(name)
	return err == nil
}

func load(info Info) (*Tokenizer, error) {
	raw, err := readData(info)
	if err != nil {
		return nil, err
	}
	switch info.Format {
	case "tiktoken":
		ranks, err := parseTiktoken(raw)
		if err != nil {
			return nil, fmt.Errorf("tokenizer %s: %w", info.Name, err)
		}
		sp, err := newRegexSplitter(patterns[info.Name])
		if err != nil {
			return nil, err
		}
		return &Tokenizer{info: info, split: sp, bpe: &rankBPE{ranks: ranks}}, nil
	case "hf":
		h, err := parseHF(raw)
		if err != nil {
			return nil, fmt.Errorf("tokenizer %s: %w", info.Name, err)
		}
		sp, err := newSeqSplitter(h.patterns)
		if err != nil {
			return nil, err
		}
		added := append([]string(nil), h.added...)
		sort.Slice(added, func(i, j int) bool { return len(added[i]) > len(added[j]) })
		first := map[rune]bool{}
		var fs []rune
		for _, a := range added {
			r, _ := utf8.DecodeRuneInString(a)
			if !first[r] {
				first[r] = true
				fs = append(fs, r)
			}
		}
		tk := &Tokenizer{info: info, split: sp, bpe: h.bpe, added: added, addedFirst: string(fs)}
		if len(added) > 0 {
			tk.trie = newTrie(added)
		}
		return tk, nil
	}
	return nil, fmt.Errorf("tokenizer %s: 不支持的格式 %s", info.Name, info.Format)
}

// readData 解压并核对 SHA256。
func readData(info Info) ([]byte, error) {
	f, err := dataFS.Open(info.File)
	if err != nil {
		return nil, fmt.Errorf("tokenizer %s: %w", info.Name, err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("tokenizer %s: %w", info.Name, err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		return nil, fmt.Errorf("tokenizer %s: %w", info.Name, err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != info.SHA256 {
		return nil, fmt.Errorf("tokenizer %s: 词表 SHA256 不符（%s，应为 %s）", info.Name, got, info.SHA256)
	}
	return raw, nil
}

// ---- 每次计数用的临时缓冲（按 goroutine 复用，避免每段分配） ----

type scratch struct {
	pieces [][2]int
	buf    []byte
	syms   []sym
	heap   mergeHeap
}

var scratchPool = sync.Pool{New: func() any { return &scratch{} }}

func getScratch() *scratch { return scratchPool.Get().(*scratch) }
func putScratch(s *scratch) {
	if cap(s.pieces) > 1<<16 {
		s.pieces = nil
	}
	if cap(s.buf) > 1<<16 {
		s.buf = nil
	}
	if cap(s.syms) > 1<<16 {
		s.syms, s.heap = nil, nil
	}
	scratchPool.Put(s)
}
