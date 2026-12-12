// tsgen 按后端响应 DTO 的 json tag 生成 web/src/api/generated/*.ts。
//
//	cd server && make tsgen          # 写文件
//	cd server && go run ./cmd/tsgen -check   # 只比对，不一致时退出码 1（CI 用；go test ./cmd/tsgen 做同样的比对）
//
// 新增一组接口：在该业务包里加 TSTypes() tsgen.File（见 internal/kyc/tsgen.go），再加进下面的 files()。
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"speedtoken/server/internal/kyc"
	"speedtoken/server/internal/payment"
	"speedtoken/server/internal/platform/tsgen"
	"speedtoken/server/internal/review"
	"speedtoken/server/internal/settlement"
)

func files() []tsgen.File {
	return []tsgen.File{kyc.TSTypes(), review.TSTypes(), payment.TSTypes(), settlement.TSTypes()}
}

// defaultOut 是相对 server/ 的输出目录。
const defaultOut = "../web/src/api/generated"

func main() {
	out := flag.String("out", defaultOut, "输出目录")
	check := flag.Bool("check", false, "只比对仓库里的文件，不一致时退出码 1")
	flag.Parse()
	diffs, err := run(*out, !*check)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if *check && len(diffs) > 0 {
		fmt.Fprintf(os.Stderr, "tsgen: 以下生成文件与后端 DTO 不一致，请在 server/ 下执行 make tsgen 并提交：\n  %s\n", strings.Join(diffs, "\n  "))
		os.Exit(1)
	}
}

// run 生成全部文件；write 为 true 时写盘（并删掉目录里多余的生成文件）。返回与磁盘不一致的文件名。
func run(dir string, write bool) ([]string, error) {
	gen, err := tsgen.Generate(files())
	if err != nil {
		return nil, err
	}
	var diffs []string
	names := make([]string, 0, len(gen))
	for n := range gen {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		p := filepath.Join(dir, n)
		old, err := os.ReadFile(p)
		if err == nil && bytes.Equal(old, []byte(gen[n])) {
			continue
		}
		diffs = append(diffs, n)
		if write {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(p, []byte(gen[n]), 0o644); err != nil {
				return nil, err
			}
		}
	}
	// 目录里有、但这次没生成的文件（DTO 组被删了）：只认带生成文件头的
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".ts") {
			continue
		}
		if _, ok := gen[e.Name()]; ok {
			continue
		}
		p := filepath.Join(dir, e.Name())
		b, err := os.ReadFile(p)
		if err != nil || !bytes.HasPrefix(b, []byte(tsgen.Header)) {
			continue
		}
		diffs = append(diffs, e.Name()+"（多余）")
		if write {
			if err := os.Remove(p); err != nil {
				return nil, err
			}
		}
	}
	return diffs, nil
}
