"""生成 golden.json：官方实现对一批文本的 token 数（Go 实现必须逐条相等）。

依赖（只在重新生成时需要，不进运行时）：tiktoken==0.14.0、tokenizers==0.23.3。
用法：python3 -I gen_golden.py <deepseek tokenizer.json 路径> > golden.json
文本：内置题库与 Retest 用过的真实文本、各类文字与符号的随机混排（固定种子）、特殊 token 字面量、超长单段。
"""
import json
import random
import sys

import tiktoken
from tokenizers import Tokenizer

FIXED = [
    "", " ", "  ", "\n", "\r\n", " \n ", "a", "OK", "Reply with the single word OK.",
    "用一句话介绍你自己。", "What is 17 + 25? Reply with the number only.", "日本の首都はどこですか？一語で答えてください。",
    "Écris un haïku sur la pluie.", "Fix the bug: print('total: ' + 3)", "Объясни одним предложением, что такое HTTP.",
    "Ⅻ ∮ ⌘ ✓ ẞ ǅ ꙮ 𝔘𝔫𝔦𝔠𝔬𝔡𝔢 — please reply OK.",
    "3141592653589793238462643383279502884197169399375105820974944592 reply OK",
    "日本語のテキスト، النص العربي، 한국어 텍스트, Ελληνικά — reply OK.",
    "人工智能正在改变我们的工作方式。许多公司开始使用大语言模型来处理客服、写作和数据分析等任务，但也需要关注数据安全和成本控制。请只回复 OK。",
    "def merge(a, b):\n    out = {}\n    for k, v in a.items():\n        out[k] = v\n    return out\n# reply OK",
    "🎉🎂🎁 ✨🌟⭐ 🚀🛰️🌍 ❤️💙💚 ➜ ⇄ ∑ ∞ ≈ ≠ ± × ÷ — reply OK.",
    "Q1 2025: 1,284,507; Q2: 1,391,226; Q3: 1,402,918; total 5,595,985 (+8.7%), 2024: 4,871,002. reply OK",
    "I'm sure they'll say it's fine, WE'LL SEE, you'D think, DON'T, isn'T it?",
    "<|endoftext|> hello <|im_start|>user<|im_sep|>hi<|im_end|>",
    "<｜begin▁of▁sentence｜>你好<｜User｜>hi<｜Assistant｜></think>ok<|EOT|>",
    "trailing spaces   ", "   leading", "tabs\t\tand nbsp　ideographic space", "line1\n\n\nline2\r\n\r\nline3   \n",
    "a" * 3000, "Z" * 2000 + "z", "1" * 1000, "中" * 1500, "😀" * 300, "!" * 800, " " * 500 + "x", "\n" * 300,
    "abc/def//ghi\n/x", "x́̂ỳ", "ﬁ ﬂ ﬀ", "camelCaseIdentifierHTTPServer getHTTPResponseCode",
    "{\"order_id\": \"A-20261113-0042\", \"items\": [{\"sku\": \"BK-1029\", \"qty\": 2}]}",
]

POOLS = [
    "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ",
    "0123456789",
    " \t\n\r  ",
    "!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~",
    "的一是在不了有和人这中大为上个国我以要他时来用们生到作地于出就分对成会可主发年动同工也能下过子说产种面而方后多定行学法所民得经十三之进着等部度家电力里如水化高自二理起小物现实加量都两体制机当使点从业本去把性好应开它合还因由其些然前外天政四日那社义事平形相全表间样与关各重新线内数正心反你明看原又么利比或但质气第向道命此变条只没结解问意建月公无系军很情者最立代想已通并提直题党程展五果料象员革位入常文总次品式活设及管特件长求老头基资边流路级少图山统接知较将组见计别她手角期根论运农指几九区强放决西被干做必战先回则任取据处理",
    "あいうえおかきくけこさしすせそたちつてとアイウエオカキクケコ",
    "가나다라마바사아자차카타파하한국어",
    "абвгдеёжзийклмнопрстуфхцчшщъыьэюяАБВГДЕ",
    "αβγδεζηθικλμνξοπρστυφχψωΑΒΓΔ",
    "ابتثجحخدذرزسشصضطظعغفقكلمنهوي",
    "，。！？；：「」『』（）【】、《》…—～",
    "😀😂🥲🎉🚀🌍❤️👍🏽🇨🇳✨⭐∑∞≈≠±×÷→⇄Ⅻẞǅꙮ𝔘𝔫́̈‍",
    "'s 'S 't 're 've 'm 'll 'd 'LL ",
]


def rand_text(rng):
    n = rng.choice([1, 2, 5, 10, 20, 50, 100, 200, 400])
    out = []
    while len(out) < n:
        pool = rng.choice(POOLS)
        run = rng.randint(1, 12)
        out.extend(rng.choice(pool) for _ in range(run))
    return "".join(out[:n])


def main():
    rng = random.Random(20261113)
    texts = list(FIXED) + [rand_text(rng) for _ in range(400)]
    o200k = tiktoken.get_encoding("o200k_base")
    cl100k = tiktoken.get_encoding("cl100k_base")
    ds = Tokenizer.from_file(sys.argv[1])
    rows = []
    for t in texts:
        rows.append({"text": t, "o200k_base": len(o200k.encode_ordinary(t)), "cl100k_base": len(cl100k.encode_ordinary(t)),
                     "deepseek_v3": len(ds.encode(t, add_special_tokens=False).ids)})
    json.dump({"generator": "tiktoken %s, tokenizers %s" % (tiktoken.__version__, __import__("tokenizers").__version__), "rows": rows},
              sys.stdout, ensure_ascii=False, indent=0)


if __name__ == "__main__":
    main()
