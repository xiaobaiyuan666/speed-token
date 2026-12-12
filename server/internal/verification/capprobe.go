package verification

import (
	"context"
	"math/rand/v2"
	"regexp"
	"strings"
	"time"
)

// 能力抽测（V18）：对照词元所信用评测里的「能力退化」。
//
// 目的：发现「挂的是这个模型，实际给的是更弱的模型或被压缩过的版本」。指纹类检测（V5、V6、V14、V15）看的是「像不像」，
// 这里看的是「答不答得对」：每次验真 / 抽检从一套固定题里随机抽 capProbePerRun 道，答案是唯一确定的（算术、逻辑、读代码、
// 字符串处理、照指令输出、常识），旗舰模型应当几乎全对；换成小模型或量化严重的版本，正确率会明显掉下来。
//
// 口径：
//   - 只记录（StInfo），不影响本次验真结论，也不进嫌疑分——单次只有几道题，随机波动大；
//     可信报告按近 30 天累计的正确率展示，并与同模型其他挂牌的最高正确率对照，差距超过阈值才标偏差（market/trust.go）。
//   - 判定用锚定的正则：回答去掉首尾标点空白后必须正好是答案（"The answer is 4" 不算对——题目都写明了只回复答案，
//     这本身也是在测照指令输出）。
//   - 题目写在代码里、不加密：答案是公开可算的事实，背下来也只说明上游确实答得对；要防的是能力不够，不是泄题。
//   - 费用很小（每次 6 道题，输入几十 token、输出上限 capProbeMaxTokens），按现有规则由卖家承担，受验真 token 预算约束。
const (
	CheckCapability   = "V18"
	capProbePerRun    = 6
	capProbeMaxTokens = roomyMaxTokens // 给会先思考的模型留余量；正常回答只有几个 token
	capProbeSetVer    = "cap-1"
)

type capQuestion struct {
	Ref, Category, Prompt, Answer string
	// Raw 为真时 Answer 已经是完整的正则；否则按「去掉首尾非字母数字后正好等于答案」匹配（不分大小写）
	Raw bool
}

const capTail = " Reply with the answer only, no explanation."

// capProbeSet：6 类各 4 道。类别用于报告里的分项正确率。
var capProbeSet = []capQuestion{
	{Ref: "cap-arith-1", Category: "arith", Prompt: "What is 4729 multiplied by 386? Digits only, no thousands separators." + capTail, Answer: "1825394"},
	{Ref: "cap-arith-2", Category: "arith", Prompt: "Compute 987654 - 123456 + 7777. Digits only, no thousands separators." + capTail, Answer: "871975"},
	{Ref: "cap-arith-3", Category: "arith", Prompt: "What is 2 to the power of 17? Digits only, no thousands separators." + capTail, Answer: "131072"},
	{Ref: "cap-arith-4", Category: "arith", Prompt: "What is the sum of all integers from 1 to 150 inclusive? Digits only, no thousands separators." + capTail, Answer: "11325"},

	{Ref: "cap-logic-1", Category: "logic", Prompt: "Alice is taller than Bob. Bob is taller than Carol. Dave is shorter than Carol. Who is the second shortest of the four? One name." + capTail, Answer: "Carol"},
	{Ref: "cap-logic-2", Category: "logic", Prompt: "A farmer has 17 sheep. All but 9 run away. How many sheep does the farmer have left? Digits only." + capTail, Answer: "9"},
	{Ref: "cap-logic-3", Category: "logic", Prompt: "If today is Wednesday, what day of the week will it be 100 days from today? One word." + capTail, Answer: "Friday"},
	{Ref: "cap-logic-4", Category: "logic", Prompt: "A bat and a ball cost 1.10 dollars in total. The bat costs 1.00 dollar more than the ball. How many cents does the ball cost? Digits only." + capTail, Answer: "5"},

	{Ref: "cap-code-1", Category: "code", Prompt: "What does this Python program print?\n\nx = [1, 2, 3]\ny = x\ny.append(4)\nprint(len(x))\n" + capTail, Answer: "4"},
	{Ref: "cap-code-2", Category: "code", Prompt: "What does this Python program print?\n\nprint(sum(i * i for i in range(1, 6)))\n" + capTail, Answer: "55"},
	{Ref: "cap-code-3", Category: "code", Prompt: "What does this Python program print?\n\ns = 'abcdef'\nprint(s[::-2])\n" + capTail, Answer: "fdb"},
	{Ref: "cap-code-4", Category: "code", Prompt: "What does this JavaScript expression evaluate to?\n\n[1, 2, 3].map(x => x * 2).filter(x => x > 2).length\n" + capTail, Answer: "2"},

	{Ref: "cap-str-1", Category: "string", Prompt: "Reverse the string 'interoperability'." + capTail, Answer: "ytilibareporetni"},
	{Ref: "cap-str-2", Category: "string", Prompt: "How many times does the letter 'r' appear in 'strawberry raspberry'? Digits only." + capTail, Answer: "6"},
	{Ref: "cap-str-3", Category: "string", Prompt: "Sort the letters of the word 'planet' in alphabetical order and write them as one word." + capTail, Answer: "aelnpt"},
	{Ref: "cap-str-4", Category: "string", Prompt: "How many times does the letter 's' appear in 'mississippi'? Digits only." + capTail, Answer: "4"},

	{Ref: "cap-follow-1", Category: "follow", Prompt: "Reply with the word cobalt repeated three times, separated by single hyphens, all lowercase, and nothing else.", Answer: `(?s)^\s*cobalt-cobalt-cobalt\s*$`, Raw: true},
	{Ref: "cap-follow-2", Category: "follow", Prompt: `Output a JSON object with exactly two keys: "a" with the number 7 and "b" with the string "x", in that order. No spaces, no line breaks, no code fences, nothing else.`, Answer: `(?s)^\s*\{"a":7,"b":"x"\}\s*$`, Raw: true},
	{Ref: "cap-follow-3", Category: "follow", Prompt: "Write the integers from 10 down to 1 separated by commas with no spaces, and nothing else.", Answer: `(?s)^\s*10,9,8,7,6,5,4,3,2,1\s*$`, Raw: true},
	{Ref: "cap-follow-4", Category: "follow", Prompt: "Which lowercase letter comes 5 positions after 'q' in the English alphabet? Reply with that single letter and nothing else.", Answer: "v"},

	{Ref: "cap-fact-1", Category: "fact", Prompt: "What is the chemical symbol for tungsten?" + capTail, Answer: "W"},
	{Ref: "cap-fact-2", Category: "fact", Prompt: "What is the atomic number of gold? Digits only." + capTail, Answer: "79"},
	{Ref: "cap-fact-3", Category: "fact", Prompt: "Write the decimal number 255 in hexadecimal, uppercase, without any prefix." + capTail, Answer: "FF"},
	{Ref: "cap-fact-4", Category: "fact", Prompt: "Convert the binary number 101101 to decimal. Digits only." + capTail, Answer: "45"},
}

func (q capQuestion) pattern() *regexp.Regexp {
	if q.Raw {
		return regexp.MustCompile(q.Answer)
	}
	// 首尾允许引号、句点、空白等非字母数字字符；中间必须正好是答案
	return regexp.MustCompile(`(?is)^[^\pL\pN]*` + regexp.QuoteMeta(q.Answer) + `[^\pL\pN]*$`)
}

func (q capQuestion) correct(text string) bool {
	return q.pattern().MatchString(strings.TrimSpace(text))
}

// pickCapQuestions 随机抽 n 道，尽量每类一道（6 类 6 道时正好各一道）。
func pickCapQuestions(n int) []capQuestion {
	by := map[string][]capQuestion{}
	var cats []string
	for _, q := range capProbeSet {
		if _, ok := by[q.Category]; !ok {
			cats = append(cats, q.Category)
		}
		by[q.Category] = append(by[q.Category], q)
	}
	rand.Shuffle(len(cats), func(i, j int) { cats[i], cats[j] = cats[j], cats[i] })
	var out []capQuestion
	for len(out) < n {
		added := false
		for _, c := range cats {
			if len(out) >= n {
				break
			}
			if len(by[c]) == 0 {
				continue
			}
			k := rand.IntN(len(by[c]))
			out = append(out, by[c][k])
			by[c] = append(by[c][:k], by[c][k+1:]...)
			added = true
		}
		if !added {
			break
		}
	}
	return out
}

// checkCapability 跑一次能力抽测。上游没答上来的调用（超时、报错）不计入题数——那是稳定性问题，另有指标。
func (r *run) checkCapability(ctx context.Context) CheckResult {
	start := time.Now()
	cr := CheckResult{Code: CheckCapability, Status: StInfo}
	asked, correct := 0, 0
	type catAgg struct{ asked, correct int }
	cats := map[string]*catAgg{}
	var detail []map[string]any
	for _, q := range pickCapQuestions(capProbePerRun) {
		res, ok := r.call(ctx, CheckCapability, q.Ref, ProbeRequest{Messages: []Message{{Role: "user", Content: q.Prompt}}, MaxTokens: capProbeMaxTokens, Temperature: ptr(0.0)})
		if !ok {
			break
		}
		if !res.OK {
			continue
		}
		hit := q.correct(res.Text)
		asked++
		if cats[q.Category] == nil {
			cats[q.Category] = &catAgg{}
		}
		cats[q.Category].asked++
		if hit {
			correct++
			cats[q.Category].correct++
		}
		detail = append(detail, map[string]any{"ref": q.Ref, "kind": "capability_probe", "category": q.Category, "match": hit})
	}
	cr.DurationMs = timed(start)
	cr.Detail = detail
	if asked == 0 {
		cr.Status, cr.Reason = StSkipped, ReasonPrereqFailed
		return cr
	}
	byCat := map[string]any{}
	for c, a := range cats {
		byCat[c] = map[string]any{"asked": a.asked, "correct": a.correct}
	}
	cr.Metrics = map[string]any{"asked": asked, "correct": correct, "score_ppm": int64(correct) * 1_000_000 / int64(asked), "set_version": capProbeSetVer, "by_category": byCat}
	return cr
}
