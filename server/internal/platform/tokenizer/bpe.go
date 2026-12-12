package tokenizer

import "hash/maphash"

// 字节级 BPE 合并（只数个数，不产出 token id 序列）。
//
// 两种合并优先级：
//   - rankBPE（tiktoken）：相邻两段拼起来的字节串在词表里的 rank；整段本身就在词表里时直接算 1 个（与 tiktoken 相同的捷径）。
//   - pairBPE（HF tokenizers 的 BPE 模型）：相邻两个 token 这一对在 merges 表里的序号；不做整段捷径（HF 也不做）。
//
// 每轮合并优先级最小的一对，并列取最左（tiktoken 的线性扫描与 HF 的 (rank, 位置) 小根堆都是这个顺序）。
// 实现：符号数组 + 双向链表 + 带懒删除的小根堆，O(n log n)。

type bpe interface {
	countPiece(b []byte, st *scratch) int
}

// sym 是合并中的一个符号：[start, end) 是在段内的字节范围，id 是 HF 模式下的 token id。
type sym struct {
	start, end int32
	id         int32
	prev, next int32 // 链表；-1 表示没有
	dead       bool
}

type mergeItem struct {
	rank int32
	pos  int32 // 左符号下标
}

type mergeHeap []mergeItem

func (h mergeHeap) less(i, j int) bool {
	if h[i].rank != h[j].rank {
		return h[i].rank < h[j].rank
	}
	return h[i].pos < h[j].pos
}

func (h *mergeHeap) push(x mergeItem) {
	*h = append(*h, x)
	a := *h
	i := len(a) - 1
	for i > 0 {
		p := (i - 1) / 2
		if !a.less(i, p) {
			break
		}
		a[i], a[p] = a[p], a[i]
		i = p
	}
}

func (h *mergeHeap) pop() mergeItem {
	a := *h
	top := a[0]
	n := len(a) - 1
	a[0] = a[n]
	a = a[:n]
	i := 0
	for {
		l, r, m := 2*i+1, 2*i+2, i
		if l < n && a.less(l, m) {
			m = l
		}
		if r < n && a.less(r, m) {
			m = r
		}
		if m == i {
			break
		}
		a[i], a[m] = a[m], a[i]
		i = m
	}
	*h = a
	return top
}

// pairFunc 返回相邻两个符号合并的优先级与合并后的 id；不能合并时 ok=false。
type pairFunc func(l, r *sym) (rank int32, id int32, ok bool)

// merge 对已经初始化好的符号做 BPE，返回剩下的符号个数。
func merge(st *scratch, pair pairFunc) int {
	syms := st.syms
	n := len(syms)
	if n <= 1 {
		return n
	}
	h := st.heap[:0]
	for i := 0; i+1 < n; i++ {
		if rk, _, ok := pair(&syms[i], &syms[i+1]); ok {
			h.push(mergeItem{rank: rk, pos: int32(i)})
		}
	}
	alive := n
	for len(h) > 0 {
		it := h.pop()
		l := &syms[it.pos]
		if l.dead || l.next < 0 {
			continue
		}
		r := &syms[l.next]
		rk, id, ok := pair(l, r)
		if !ok || rk != it.rank {
			continue // 过期的条目（两边已经变了）
		}
		// 合并 r 进 l
		l.end, l.id = r.end, id
		r.dead = true
		l.next = r.next
		if r.next >= 0 {
			syms[r.next].prev = it.pos
		}
		alive--
		if l.prev >= 0 {
			if rk2, _, ok := pair(&syms[l.prev], l); ok {
				h.push(mergeItem{rank: rk2, pos: l.prev})
			}
		}
		if l.next >= 0 {
			if rk2, _, ok := pair(l, &syms[l.next]); ok {
				h.push(mergeItem{rank: rk2, pos: it.pos})
			}
		}
	}
	st.heap = h
	return alive
}

func initSyms(st *scratch, n int) []sym {
	if cap(st.syms) < n {
		st.syms = make([]sym, n)
	}
	syms := st.syms[:n]
	for i := range syms {
		syms[i] = sym{start: int32(i), end: int32(i + 1), prev: int32(i - 1), next: int32(i + 1)}
	}
	syms[n-1].next = -1
	st.syms = syms
	return syms
}

// ---- tiktoken ----

type rankBPE struct {
	ranks *vocab
}

func (e *rankBPE) countPiece(b []byte, st *scratch) int {
	if len(b) == 0 {
		return 0
	}
	if _, ok := e.ranks.get(b); ok {
		return 1
	}
	if len(b) == 1 {
		return 1
	}
	initSyms(st, len(b))
	return merge(st, func(l, r *sym) (int32, int32, bool) {
		rk, ok := e.ranks.get(b[l.start:r.end])
		return rk, 0, ok
	})
}

// ---- HF BPE ----

type pairBPE struct {
	byteID [256]int32        // 每个字节（经 ByteLevel 映射后的字符）的 token id
	pairs  map[uint64]uint64 // (左 id << 32 | 右 id) → (合并序号 << 32 | 合并后 id)
}

func (e *pairBPE) countPiece(b []byte, st *scratch) int {
	if len(b) <= 1 {
		return len(b)
	}
	syms := initSyms(st, len(b))
	for i := range syms {
		syms[i].id = e.byteID[b[i]]
	}
	return merge(st, func(l, r *sym) (int32, int32, bool) {
		v, ok := e.pairs[uint64(uint32(l.id))<<32|uint64(uint32(r.id))]
		return int32(v >> 32), int32(uint32(v)), ok
	})
}

// ---- 不含指针的词表（字节串 → rank） ----
//
// map[string]int32 有 20 万个字符串键，GC 每轮都要扫一遍（剖析里约占计数耗时的两成）。这里把字节串放进一整块 arena，
// 用开放寻址表存下标，整张表没有指针，GC 不扫。

type vocab struct {
	seed  maphash.Seed
	arena []byte
	off   []uint32 // 第 i 项是 arena[off[i]:off[i+1]]
	rank  []int32
	slots []uint32 // 0 = 空；否则是项下标 + 1
	mask  uint64
}

func newVocab(n int) *vocab {
	size := 1
	for size < n*2 {
		size <<= 1
	}
	return &vocab{seed: maphash.MakeSeed(), off: make([]uint32, 1, n+1), rank: make([]int32, 0, n), slots: make([]uint32, size), mask: uint64(size - 1)}
}

func (v *vocab) add(b []byte, rank int32) {
	h := maphash.Bytes(v.seed, b) & v.mask
	for v.slots[h] != 0 {
		i := v.slots[h] - 1
		if string(v.arena[v.off[i]:v.off[i+1]]) == string(b) {
			v.rank[i] = rank
			return
		}
		h = (h + 1) & v.mask
	}
	v.arena = append(v.arena, b...)
	v.off = append(v.off, uint32(len(v.arena)))
	v.rank = append(v.rank, rank)
	v.slots[h] = uint32(len(v.rank))
}

func (v *vocab) get(b []byte) (int32, bool) {
	h := maphash.Bytes(v.seed, b) & v.mask
	for {
		s := v.slots[h]
		if s == 0 {
			return 0, false
		}
		i := s - 1
		if string(v.arena[v.off[i]:v.off[i+1]]) == string(b) {
			return v.rank[i], true
		}
		h = (h + 1) & v.mask
	}
}

func (v *vocab) len() int { return len(v.rank) }
