// Package csvx 是控制台 / 管理端列表的 CSV 流式导出公共件（对标补齐第 1 波「CSV 导出」）。
//
// 口径：
//   - UTF-8 带 BOM（Excel 直接打开不乱码），Content-Disposition 同时给 ASCII 名与 RFC 5987 中文名；
//   - 单次上限 MaxRows = 10 万行：导出前先按同一筛选条件 count(*)，超过直接 400 并提示缩小范围分批导出，不流出半截文件；
//   - 流式写：逐行写、每 FlushEvery 行刷一次，不在内存里攒整份文件；
//   - 文本列防公式注入：以 = + - @ 制表符 回车开头的文本前加单引号（金额、数量列不经过 Text，不受影响）；
//   - 时间一律北京时间 "2006-01-02 15:04:05"；金额由调用方按微元换算成元（money.FormatYuan）。
//
// 开始写之后（响应头已发出）再出错无法改成错误体，Fail 在文件末尾写一行「导出中断」提示，调用方返回 nil。
package csvx

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/money"
)

// BOM 是 UTF-8 字节序标记。
const BOM = "\xEF\xBB\xBF"

// MaxRows 是单次导出行数上限（10 万行）。
const MaxRows = 100_000

// FlushEvery 是流式写的刷新间隔（行）。
const FlushEvery = 500

// CheckCap 校验将要导出的行数；超过上限返回 400（invalid_request），提示缩小范围。
func CheckCap(n int64) error {
	if n > MaxRows {
		return httpx.BadRequest(fmt.Sprintf("符合条件的记录共 %d 行，超过单次导出上限 %d 行；请缩小时间范围或增加筛选条件后分批导出", n, MaxRows))
	}
	return nil
}

// Writer 是流式 CSV 写入器。
type Writer struct {
	w     http.ResponseWriter
	cw    *csv.Writer
	rows  int
	flush http.Flusher
}

// Start 写响应头与 BOM 并写表头。asciiName 是兜底的 ASCII 文件名，name 是中文文件名（都含 .csv）。
func Start(w http.ResponseWriter, asciiName, name string, header []string) *Writer {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, asciiName, url.PathEscape(name)))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(BOM))
	x := &Writer{w: w, cw: csv.NewWriter(w)}
	x.flush, _ = w.(http.Flusher)
	_ = x.cw.Write(header)
	return x
}

// Row 写一行（单元格调用方已用 Text / Yuan / Time 等格式化）。
func (x *Writer) Row(cells ...string) error {
	if err := x.cw.Write(cells); err != nil {
		return err
	}
	x.rows++
	if x.rows%FlushEvery == 0 {
		x.cw.Flush()
		if x.flush != nil {
			x.flush.Flush()
		}
		return x.cw.Error()
	}
	return nil
}

// Rows 返回已写的数据行数（不含表头）。
func (x *Writer) Rows() int { return x.rows }

// Close 刷出剩余内容。
func (x *Writer) Close() error {
	x.cw.Flush()
	return x.cw.Error()
}

// Fail 在已开始的文件末尾写一行中断提示（响应头已发出，不能再改状态码）。
func (x *Writer) Fail() {
	_ = x.cw.Write([]string{"导出中断：服务端读取数据出错，本文件不完整，请稍后重试"})
	x.cw.Flush()
}

// Text 是文本单元格：防公式注入。
func Text(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}

// TextP 是可空文本。
func TextP(s *string) string {
	if s == nil {
		return ""
	}
	return Text(*s)
}

// Yuan 把微元格式化成元（decimals 0–6）。
func Yuan(micros int64, decimals int) string { return money.FormatYuan(money.Micros(micros), decimals) }

// Int 是整数单元格。
func Int(v int64) string { return strconv.FormatInt(v, 10) }

// IntP 是可空整数。
func IntP[T ~int16 | ~int32 | ~int64](v *T) string {
	if v == nil {
		return ""
	}
	return strconv.FormatInt(int64(*v), 10)
}

// Time 按北京时间格式化。
func Time(t time.Time) string { return t.In(clock.Shanghai).Format("2006-01-02 15:04:05") }

// TimeP 是可空时间。
func TimeP(t *time.Time) string {
	if t == nil {
		return ""
	}
	return Time(*t)
}

// Bool 是「是 / 否」。
func Bool(v bool) string {
	if v {
		return "是"
	}
	return "否"
}

// FileStamp 是文件名里的时间戳（北京时间，到秒）。
func FileStamp(now time.Time) string { return now.In(clock.Shanghai).Format("20060102-150405") }

// Join 把多个代码拼成一个单元格。
func Join(v []string) string { return Text(strings.Join(v, " ")) }
