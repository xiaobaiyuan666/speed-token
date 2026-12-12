package tokenizer

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// parseTiktoken 解析 .tiktoken 文件：每行「base64(token 字节) rank」。
func parseTiktoken(raw []byte) (*vocab, error) {
	ranks := newVocab(bytes.Count(raw, []byte{'\n'}) + 1)
	var tok []byte
	for len(raw) > 0 {
		line := raw
		if i := bytes.IndexByte(raw, '\n'); i >= 0 {
			line, raw = raw[:i], raw[i+1:]
		} else {
			raw = nil
		}
		if len(line) == 0 {
			continue
		}
		sp := bytes.IndexByte(line, ' ')
		if sp <= 0 {
			return nil, fmt.Errorf("bad line %q", line)
		}
		tok = tok[:0]
		tok, err := base64.StdEncoding.AppendDecode(tok, line[:sp])
		if err != nil {
			return nil, err
		}
		r, err := strconv.Atoi(string(line[sp+1:]))
		if err != nil {
			return nil, err
		}
		ranks.add(tok, int32(r))
	}
	if ranks.len() == 0 {
		return nil, errors.New("empty")
	}
	return ranks, nil
}

type hfParsed struct {
	bpe      *pairBPE
	patterns []string
	added    []string
}

// byteLevelChars 是 GPT-2 ByteLevel 的字节 → 字符映射（bytes_to_unicode）。
func byteLevelChars() [256]rune {
	var m [256]rune
	var used [256]bool
	for _, rg := range [][2]int{{'!', '~'}, {0xA1, 0xAC}, {0xAE, 0xFF}} {
		for b := rg[0]; b <= rg[1]; b++ {
			m[b], used[b] = rune(b), true
		}
	}
	n := 0
	for b := 0; b < 256; b++ {
		if !used[b] {
			m[b] = rune(256 + n)
			n++
		}
	}
	return m
}

// parseHF 解析 HF tokenizer.json。只支持本仓库用到的结构：model.type = BPE（没有 dropout、unk、前后缀），
// normalizer 为空，pre_tokenizer = Sequence[Split(Regex, Isolated)…, ByteLevel(use_regex=false)]。结构不符就报错（不猜）。
func parseHF(raw []byte) (*hfParsed, error) {
	var f struct {
		Normalizer *struct {
			Type        string            `json:"type"`
			Normalizers []json.RawMessage `json:"normalizers"`
		} `json:"normalizer"`
		PreTokenizer struct {
			Type          string `json:"type"`
			Pretokenizers []struct {
				Type    string `json:"type"`
				Pattern struct {
					Regex string `json:"Regex"`
				} `json:"pattern"`
				Behavior       string `json:"behavior"`
				Invert         bool   `json:"invert"`
				AddPrefixSpace bool   `json:"add_prefix_space"`
				UseRegex       bool   `json:"use_regex"`
			} `json:"pretokenizers"`
		} `json:"pre_tokenizer"`
		AddedTokens []struct {
			Content string `json:"content"`
			LStrip  bool   `json:"lstrip"`
			RStrip  bool   `json:"rstrip"`
		} `json:"added_tokens"`
		Model struct {
			Type     string           `json:"type"`
			Dropout  *float64         `json:"dropout"`
			UnkToken *string          `json:"unk_token"`
			Prefix   *string          `json:"continuing_subword_prefix"`
			Suffix   *string          `json:"end_of_word_suffix"`
			ByteFB   bool             `json:"byte_fallback"`
			Vocab    map[string]int32 `json:"vocab"`
			Merges   json.RawMessage  `json:"merges"`
		} `json:"model"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
	if f.Normalizer != nil && !(f.Normalizer.Type == "Sequence" && len(f.Normalizer.Normalizers) == 0) {
		return nil, errors.New("不支持 normalizer")
	}
	m := f.Model
	if m.Type != "BPE" || m.Dropout != nil || m.UnkToken != nil || (m.Prefix != nil && *m.Prefix != "") || (m.Suffix != nil && *m.Suffix != "") || m.ByteFB {
		return nil, errors.New("不支持的 BPE 设置")
	}
	out := &hfParsed{}
	pts := f.PreTokenizer.Pretokenizers
	if f.PreTokenizer.Type != "Sequence" || len(pts) == 0 {
		return nil, errors.New("不支持的 pre_tokenizer")
	}
	for i, p := range pts {
		last := i == len(pts)-1
		switch {
		case !last && p.Type == "Split" && p.Behavior == "Isolated" && !p.Invert && p.Pattern.Regex != "":
			out.patterns = append(out.patterns, p.Pattern.Regex)
		case last && p.Type == "ByteLevel" && !p.AddPrefixSpace && !p.UseRegex:
		default:
			return nil, fmt.Errorf("不支持的 pre_tokenizer 第 %d 项 %s", i, p.Type)
		}
	}
	for _, a := range f.AddedTokens {
		if a.LStrip || a.RStrip {
			return nil, errors.New("不支持 added_tokens 的 lstrip/rstrip")
		}
		out.added = append(out.added, a.Content)
	}
	chars := byteLevelChars()
	e := &pairBPE{pairs: map[uint64]uint64{}}
	for b := 0; b < 256; b++ {
		id, ok := m.Vocab[string(chars[b])]
		if !ok {
			return nil, fmt.Errorf("词表缺字节 %d", b)
		}
		e.byteID[b] = id
	}
	// merges 有两种写法：["a b", …] 或 [["a","b"], …]
	var asStr []string
	var asPair [][2]string
	if err := json.Unmarshal(m.Merges, &asStr); err != nil {
		if err2 := json.Unmarshal(m.Merges, &asPair); err2 != nil {
			return nil, fmt.Errorf("merges: %w", err)
		}
	} else {
		asPair = make([][2]string, len(asStr))
		for i, s := range asStr {
			a, b, ok := strings.Cut(s, " ")
			if !ok {
				return nil, fmt.Errorf("merges 第 %d 项 %q", i, s)
			}
			asPair[i] = [2]string{a, b}
		}
	}
	e.pairs = make(map[uint64]uint64, len(asPair))
	for i, p := range asPair {
		l, ok1 := m.Vocab[p[0]]
		r, ok2 := m.Vocab[p[1]]
		id, ok3 := m.Vocab[p[0]+p[1]]
		if !ok1 || !ok2 || !ok3 {
			return nil, fmt.Errorf("merges 第 %d 项 %q 不在词表里", i, p)
		}
		k := uint64(uint32(l))<<32 | uint64(uint32(r))
		if _, dup := e.pairs[k]; !dup { // 重复的合并取最先出现的（HF 同样以先出现的序号为准）
			e.pairs[k] = uint64(uint32(i))<<32 | uint64(uint32(id))
		}
	}
	out.bpe = e
	return out, nil
}
