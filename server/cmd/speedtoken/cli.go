package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/term"

	"speedtoken/server/internal/admin"
	"speedtoken/server/internal/admin/initimport"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/config"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/storage"
	"speedtoken/server/internal/platform/storage/alioss"
)

// 生产初始化的两个命令。都只连业务库（ST_DB_URL），不需要主密钥、Redis、LiteLLM，
// 开发与生产都可用；没有对应的 HTTP 接口，只能在服务器上执行（docker compose run --rm migrate …）。
// 例外：import-init --approve 还要写文件存储（协议正文），在 api 容器里 exec。

// runAdminCreate：speedtoken admin-create --username … --role super|ops|finance [--display-name …]
// 密码从标准输入读：终端上不回显、输两遍；非终端（管道）读第一行。密码不能从参数或环境变量传。
func runAdminCreate(ctx context.Context, cfg *config.Config, args []string, stdin *os.File, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("admin-create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	username := fs.String("username", "", "后台账号名（3–32 位小写字母、数字、_ . -，字母开头）")
	role := fs.String("role", "", "角色：super、ops、finance")
	display := fs.String("display-name", "", "显示名（可选）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("多余的参数 %q（密码从标准输入读，不能写在命令行上）", fs.Arg(0))
	}
	if *username == "" || *role == "" {
		return errors.New("--username 与 --role 必填")
	}
	r, err := enum.ParseStaffRole(strings.TrimSpace(*role))
	if err != nil {
		return errors.New("--role 取 super、ops、finance")
	}
	if err := cfg.Require("ST_DB_URL", cfg.DBURL); err != nil {
		return err
	}
	fd := int(stdin.Fd())
	pw, err := readPassword(stdin, term.IsTerminal(fd), func() ([]byte, error) { return term.ReadPassword(fd) }, stderr)
	if err != nil {
		return err
	}
	pool, err := db.Open(ctx, cfg.DBURL, "speedtoken-admin-create")
	if err != nil {
		return err
	}
	defer pool.Close()
	id, err := admin.CreateStaffCLI(ctx, pool, admin.CLIStaff{Username: *username, DisplayName: *display, Role: enum.StaffRole(r), Password: pw})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "已创建后台账号 %s（%s，%s）。首次登录须修改密码并绑定两步验证；已写审计 staff.create（操作人：系统，via=cli）。\n",
		ids.Format(ids.Staff, id), strings.ToLower(strings.TrimSpace(*username)), enum.StaffRole(r).Code())
	return nil
}

// readPassword 读密码。tty 为真时提示并用 readNoEcho 读两遍（不回显）；否则从 in 读第一行。
func readPassword(in io.Reader, tty bool, readNoEcho func() ([]byte, error), prompt io.Writer) (string, error) {
	if tty {
		fmt.Fprint(prompt, "密码（不回显，至少 10 位，含字母和数字）：")
		a, err := readNoEcho()
		fmt.Fprintln(prompt)
		if err != nil {
			return "", err
		}
		fmt.Fprint(prompt, "再输一次：")
		b, err := readNoEcho()
		fmt.Fprintln(prompt)
		if err != nil {
			return "", err
		}
		if string(a) != string(b) {
			return "", errors.New("两次输入的密码不一致")
		}
		return string(a), nil
	}
	line, err := bufio.NewReaderSize(io.LimitReader(in, 1024), 1024).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return "", errors.New("没有从标准输入读到密码")
	}
	return line, nil
}

// runImportInit 有两种用法：
//
//	speedtoken import-init --file … --requested-by … [--dry-run] [--allow-example]   发起一张数据导入单（待复核）
//	speedtoken import-init --approve <imp_…> --by <超管账号名> [--opinion …]          在服务器上直接复核通过
//
// --approve 与管理端「通过」走同一套复核逻辑（initimport.ApproveCLI → Review）：复核人须是在用超管；复核人是发起人时
// 按单管理员模式开关放行或拒绝；整批写入一个事务，有冲突整批不写、单子保持待复核；审计操作人记该超管，after.via = cli。
// 通过时要把协议正文写进文件存储，所以要在 api 容器里执行（它有 ST_STORAGE_* 与文件目录挂载）：
//
//	docker compose exec api-a speedtoken import-init --approve imp_… --by <账号名>
func runImportInit(ctx context.Context, cfg *config.Config, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("import-init", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	file := fs.String("file", "", "导入文件（JSON，格式见 deploy/prod/init-import.example.json）")
	by := fs.String("requested-by", "", "发起人后台账号名（复核人须是另一位超管；单管理员模式开着时可以是发起人本人）")
	dry := fs.Bool("dry-run", false, "只校验（含查库的重复检查），不写库")
	allowExample := fs.Bool("allow-example", false, "允许导入示例模板（只在开发环境可用）")
	approve := fs.String("approve", "", "直接复核通过这张导入单（单号 imp_…），与管理端「通过」同一套规则")
	reviewer := fs.String("by", "", "--approve 时的复核人后台账号名（须是在用超管）")
	opinion := fs.String("opinion", "", "--approve 时的复核意见（可选）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("多余的参数 %q", fs.Arg(0))
	}
	if *allowExample && !cfg.IsDev() {
		return errors.New("--allow-example 只能在开发环境使用：生产不接受示例数据")
	}
	if *approve != "" {
		if *file != "" || *by != "" || *dry {
			return errors.New("--approve 不能与 --file、--requested-by、--dry-run 同用：发起与复核分两次执行")
		}
		if strings.TrimSpace(*reviewer) == "" {
			return errors.New("--approve 时 --by 必填（复核人后台账号名）")
		}
		return approveImport(ctx, cfg, os.Getenv, *approve, *reviewer, *opinion, *allowExample, stdout)
	}
	if *reviewer != "" || *opinion != "" {
		return errors.New("--by、--opinion 只用于 --approve")
	}
	if *file == "" || (*by == "" && !*dry) {
		return errors.New("--file 与 --requested-by 必填（--dry-run 时 --requested-by 可省）；直接复核用 --approve <单号> --by <账号名>")
	}
	if err := cfg.Require("ST_DB_URL", cfg.DBURL); err != nil {
		return err
	}
	raw, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	f, err := initimport.Parse(raw, filepath.Dir(*file))
	if err != nil {
		return err
	}
	pool, err := db.Open(ctx, cfg.DBURL, "speedtoken-import-init")
	if err != nil {
		return err
	}
	defer pool.Close()
	opt := initimport.Options{AllowExample: *allowExample, Now: time.Now().UTC()}
	if *dry {
		p, err := initimport.Validate(ctx, pool, f, opt)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "校验通过（未写库）：%s；文件 SHA-256 %s\n", summaryText(p.Summary()), initimport.Digest(raw))
		return nil
	}
	out, err := initimport.Submit(ctx, pool, initimport.SubmitInput{SourceName: filepath.Base(*file), Raw: raw, File: f, RequestedBy: *by, Options: opt})
	if err != nil {
		return err
	}
	who := "请另一位超管"
	if approval.SingleAdmin(ctx, pool) {
		who = "单管理员模式：可由发起人本人或其他超管"
	}
	fmt.Fprintf(stdout, "已发起数据导入 %s：%s；文件 SHA-256 %s。\n%s核对文件摘要后，在服务器上执行 speedtoken import-init --approve %s --by <超管账号名> 复核；通过后才生效。\n",
		out.Ref, summaryText(out.Summary), out.Digest, who, out.Ref)
	return nil
}

// approveImport 是 --approve：连库、取文件存储，调 initimport.ApproveCLI。
func approveImport(ctx context.Context, cfg *config.Config, env func(string) string, ref, by, opinion string, allowExample bool, stdout io.Writer) error {
	if err := cfg.Require("ST_DB_URL", cfg.DBURL); err != nil {
		return err
	}
	files, err := cliStorage(cfg, env)
	if err != nil {
		return err
	}
	// 在 api 容器里 exec 时会继承 api 的 ST_NODE_ID；换一个随机节点号，免得与正在运行的 api 同毫秒生成相同 ID
	ids.SetNode(-1)
	pool, err := db.Open(ctx, cfg.DBURL, "speedtoken-import-approve")
	if err != nil {
		return err
	}
	defer pool.Close()
	x, err := initimport.ApproveCLI(ctx, pool, pool, initimport.ApproveInput{Ref: ref, By: by, Opinion: strings.TrimSpace(opinion),
		Storage: files, AllowExample: allowExample && cfg.IsDev(), Now: time.Now().UTC()})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "数据导入 %s 已复核通过并生效：%s。已写审计 init_import.approve（复核人 %s，via=cli）。\n",
		ids.Format(ids.InitImport, x.ID), summaryText(x.Summary), strings.ToLower(strings.TrimSpace(by)))
	return nil
}

// cliStorage 取协议正文要写入的文件存储：开发环境是本地目录（ST_FILE_DIR）；生产按 ST_STORAGE_PROVIDER（与 api 进程同一份配置）。
func cliStorage(cfg *config.Config, env func(string) string) (storage.Store, error) {
	if cfg.IsDev() {
		return storage.NewLocalDir(cfg.FileDir)
	}
	switch p := strings.ToLower(strings.TrimSpace(env("ST_STORAGE_PROVIDER"))); p {
	case storageLocal:
		m, _, err := storage.OpenProdDir(strings.TrimSpace(env("ST_STORAGE_DIR")))
		if err != nil {
			return nil, fmt.Errorf("本地文件存储不可用: %w", err)
		}
		return m, nil
	case storageAliyun:
		c, err := alioss.ConfigFromEnv(env)
		if err != nil {
			return nil, err
		}
		return alioss.New(c)
	case "":
		return nil, errors.New("缺少文件存储配置（ST_STORAGE_PROVIDER）：--approve 要写入协议正文，请在 api 容器里执行：" +
			"docker compose exec api-a speedtoken import-init --approve <单号> --by <账号名>")
	default:
		return nil, fmt.Errorf("ST_STORAGE_PROVIDER=%q 不支持：填 local 或 aliyun", p)
	}
}

func summaryText(s initimport.Summary) string {
	fee := "无"
	if s.PlatformFee {
		fee = "有"
	}
	return fmt.Sprintf("模型 %d 个、官方端点 %d 条、平台默认费率 %s、协议 %d 个、披露文案 %d 条", s.Models, s.Endpoints, fee, s.Agreements, s.Disclosures)
}
