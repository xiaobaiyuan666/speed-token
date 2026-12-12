package settlement

import "testing"

// 开户行会原样进代发文件，录入时拒绝公式开头与控制字符。
func TestCheckBankName(t *testing.T) {
	for _, ok := range []string{"中国工商银行股份有限公司北京海淀支行", "  招商银行（深圳分行） ", "Bank of China"} {
		if err := checkBankName(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "   ", `=HYPERLINK("https://evil")`, "+86", "-1", "@SUM(A1)", " =cmd|' /C calc'!A0", "工行\n北京", "工行\t北京",
		string(make([]rune, 101))} {
		if err := checkBankName(bad); err == nil {
			t.Errorf("%q 应被拒绝", bad)
		}
	}
}
