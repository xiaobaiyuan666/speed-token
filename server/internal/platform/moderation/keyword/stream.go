package keyword

// Stream 是一路流式输出（一个回答选项）的同步词库检查。网关每拿到一个文本增量就 Feed 一次，在把这个增量写给买家之前看结果。
//
// 自动机状态跨增量保留，所以词被切到两个、多个增量里也能命中（等价于「带最长词长度的滑动窗口」）：Stream 只记住最近
// MaxWordRunes 个规范化字符的来源位置（滑动窗口），用来算跨增量命中的起点。
//
// 位置口径：全部位置是「这一路已喂入原文」的累计字节偏移（第一个增量从 0 起，第二个增量从第一个的长度起……）。
// StreamHit.DeltaStart / DeltaEnd 是相对本次增量的字节偏移：
//
//	DeltaStart >= 0  命中文本整个在本次增量里：先写 delta[:DeltaStart]（命中词之前的部分）再中断，买家看不到命中词的任何字
//	DeltaStart <  0  命中文本从更早的增量开始（-DeltaStart 字节已经喂过）：如果那部分已经写给买家，买家看到过词的前一截
//	                 （最多 MaxWordRunes-1 个规范化字符），但看不到完整的词；不写本次增量直接中断即可
//
// 想做到「词的任何一截都不到达买家」，网关可以扣住 Held() 字节不写：那是已喂文本末尾、可能是某个词开头的部分
// （自动机当前状态的深度），绝大多数增量为 0；下一个增量喂进去后再看。流结束时扣住的部分可以放心写出（已经不可能再凑成词）。
// 扣住不写会推迟 ContentForwarded 与首字时间，网关要在真正写出时再记（critic.md 第 2 条）。
//
// 不是并发安全的：一路输出只由转发协程使用。
type Stream struct {
	m      *Matcher
	state  int32
	win    []normRune // 最近最多 MaxWordRunes 个规范化字符（来源位置是累计偏移）
	fed    int        // 已喂入的原文字节数
	spans  []normRune // 复用的缓冲
	maxWin int
}

// StreamHit 是流式命中：Hit.Start / Hit.End 是累计偏移，DeltaStart / DeltaEnd 是相对本次增量的偏移（DeltaStart 可能为负）。
type StreamHit struct {
	Hit
	DeltaStart int
	DeltaEnd   int
}

// NewStream 为一路输出建检查器。m 为 nil 或空词表时 Feed 永远不命中。
func (m *Matcher) NewStream() *Stream {
	return &Stream{m: m, maxWin: m.MaxWordRunes()}
}

// Feed 喂入一个增量，返回在本次增量里「完成」的命中（每个命中只报一次；同一结尾先长后短）。没有命中返回 nil。
func (s *Stream) Feed(delta string) []StreamHit {
	base := s.fed
	s.fed += len(delta)
	if s.m.Len() == 0 || delta == "" {
		return nil
	}
	s.spans = normalizeSpans(s.spans[:0], delta, base)
	var hits []StreamHit
	for _, nr := range s.spans {
		s.win = append(s.win, nr)
		if len(s.win) > 2*s.maxWin { // 只留最近 maxWin 个，攒到两倍再搬一次
			s.win = append(s.win[:0], s.win[len(s.win)-s.maxWin:]...)
		}
		s.state = s.m.step(s.state, nr.r)
		s.m.emit(s.state, func(w int32) {
			start := s.win[len(s.win)-s.m.wordLen[w]].start
			hits = append(hits, StreamHit{
				Hit:        Hit{Word: s.m.words[w].Text, Category: s.m.words[w].Category, Start: start, End: nr.end},
				DeltaStart: start - base, DeltaEnd: nr.end - base,
			})
		})
	}
	return hits
}

// Held 返回已喂原文末尾「可能是某个词开头」的字节数（自动机当前深度对应的原文，含其后被去掉的分隔符）。
// 0 表示到目前为止喂入的全部原文都不可能再和后续增量凑成词。
func (s *Stream) Held() int {
	if s.m.Len() == 0 {
		return 0
	}
	d := int(s.m.nodes[s.state].depth)
	if d == 0 || d > len(s.win) {
		return 0
	}
	return s.fed - s.win[len(s.win)-d].start
}

// Fed 返回已喂入的原文字节数。
func (s *Stream) Fed() int { return s.fed }
