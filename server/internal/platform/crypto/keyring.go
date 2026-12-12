package crypto

import (
	"bufio"
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// 本地密钥环：生产不用云 KMS 时的密钥管理（ST_KMS_PROVIDER=local）。
//
// 每个用途、每个版本一对随机 X25519 密钥（不从单一主密钥派生，生产仍禁止 ST_MASTER_KEY），包裹格式与 LocalKMS
// 受限视图完全相同（wrapV2、kekID(ver, purpose)），所以以后改接云 KMS 时用 Envelope.RewrapFor 逐行迁移即可。
//
// 目录布局（speedtoken kms-keygen 与 deploy/prod/scripts/kms-keyring.sh 生成同一格式）：
//
//	<dir>/keyring.pub               公钥环（不保密）：每个版本、每个用途的公钥，和当前版本
//	<dir>/<版本>/<用途>.key          私钥：一行 base64（32 字节原始 X25519 私钥），权限 0400
//
// keyring.pub 的格式（按行，# 开头为注释）：
//
//	format speedtoken-kms-keyring/1
//	current v2
//	v1 upstream_key <base64 公钥>
//	…
//	v2 upstream_key <base64 公钥>
//
// 进程只加载自己的那份目录：公钥环全量（能加密全部用途），私钥只有本进程允许解包的用途（api 三个、worker / probe 六个）。
// 多了不该有的私钥、缺了需要的私钥、私钥文件组或其他用户可读、目录或公钥环可被别人改写，一律拒绝启动（最小权限是强制的，不是忽略）。
// 轮换分两步：先暂存新版本（各进程带上它的私钥、仍按旧版本加密），各进程都重建后再切 current（PromoteKeyring）；
// 旧版本私钥保留，用于解旧数据，旧数据迁到新版本后才能下掉旧版本（从公钥环删掉并把 <版本>/ 移出服务器，否则进程拒绝启动）。

// KeyringFormat 是 keyring.pub 的格式标识。
const KeyringFormat = "speedtoken-kms-keyring/1"

// KeyringPubFile 是公钥环文件名。
const KeyringPubFile = "keyring.pub"

var keyringVersionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)

// ValidKeyringVersion 报告版本号是否合法（字母数字开头，只含字母数字 . _ -，最长 32；会进 kek_version 列与目录名）。
func ValidKeyringVersion(v string) bool { return keyringVersionRE.MatchString(v) }

// keyringPub 是解析后的公钥环。
type keyringPub struct {
	current  string
	versions map[string]map[Purpose]*ecdh.PublicKey
	order    []string // 文件里出现的顺序
}

func knownPurpose(name string) (Purpose, bool) {
	for _, p := range KnownPurposes {
		if string(p) == name {
			return p, true
		}
	}
	return "", false
}

func parseKeyringPub(b []byte, path string) (*keyringPub, error) {
	kr := &keyringPub{versions: map[string]map[Purpose]*ecdh.PublicKey{}}
	var errs []error
	sawFormat := false
	sc := bufio.NewScanner(bytes.NewReader(b))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		bad := func(msg string) { errs = append(errs, fmt.Errorf("%s 第 %d 行：%s", path, n, msg)) }
		switch {
		case f[0] == "format":
			if len(f) != 2 || f[1] != KeyringFormat {
				bad("格式标识应为 format " + KeyringFormat)
			}
			sawFormat = true
		case f[0] == "current":
			if len(f) != 2 || !ValidKeyringVersion(f[1]) {
				bad("应为 current <版本>")
			} else if kr.current != "" {
				bad("current 出现了不止一次")
			} else {
				kr.current = f[1]
			}
		case len(f) == 3:
			ver, name := f[0], f[1]
			if !ValidKeyringVersion(ver) {
				bad(fmt.Sprintf("版本号 %q 不合法", ver))
				continue
			}
			p, ok := knownPurpose(name)
			if !ok {
				bad(fmt.Sprintf("不认识的用途 %q（只能是 %s）", name, purposeList(KnownPurposes)))
				continue
			}
			raw, err := base64.StdEncoding.DecodeString(f[2])
			if err != nil || len(raw) != 32 {
				bad(fmt.Sprintf("%s/%s 的公钥不是 32 字节的 base64", ver, name))
				continue
			}
			pub, err := ecdh.X25519().NewPublicKey(raw)
			if err != nil {
				bad(fmt.Sprintf("%s/%s 的公钥无效", ver, name))
				continue
			}
			m := kr.versions[ver]
			if m == nil {
				m = map[Purpose]*ecdh.PublicKey{}
				kr.versions[ver] = m
				kr.order = append(kr.order, ver)
			}
			if _, dup := m[p]; dup {
				bad(fmt.Sprintf("%s/%s 重复", ver, name))
				continue
			}
			m[p] = pub
		default:
			bad("无法识别（应为 format …、current <版本> 或 <版本> <用途> <公钥>）")
		}
	}
	if err := sc.Err(); err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", path, err))
	}
	if !sawFormat {
		errs = append(errs, fmt.Errorf("%s 缺少 format %s 行", path, KeyringFormat))
	}
	if kr.current == "" {
		errs = append(errs, fmt.Errorf("%s 缺少 current <版本> 行", path))
	} else if cur := kr.versions[kr.current]; cur == nil {
		errs = append(errs, fmt.Errorf("%s：当前版本 %s 没有任何公钥", path, kr.current))
	} else {
		var miss []Purpose
		for _, p := range KnownPurposes {
			if cur[p] == nil && !IsOptionalPurpose(p) { // 新增用途可以暂缺（add-purpose 补）
				miss = append(miss, p)
			}
		}
		if len(miss) > 0 {
			errs = append(errs, fmt.Errorf("%s：当前版本 %s 缺这些用途的公钥：%s（每个进程都要能加密全部用途）", path, kr.current, purposeList(miss)))
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return kr, nil
}

func purposeList(ps []Purpose) string {
	s := make([]string, len(ps))
	for i, p := range ps {
		s[i] = string(p)
	}
	return strings.Join(s, "、")
}

func (kr *keyringPub) encode() []byte {
	var b bytes.Buffer
	b.WriteString("# SpeedToken 本地 KMS 公钥环（00 D75 / A406）。只有公钥，不保密；私钥在 <版本>/<用途>.key，不要放进备份。\n")
	b.WriteString("format " + KeyringFormat + "\n")
	b.WriteString("current " + kr.current + "\n")
	for _, ver := range kr.order {
		for _, p := range KnownPurposes {
			if pub := kr.versions[ver][p]; pub != nil {
				fmt.Fprintf(&b, "%s %s %s\n", ver, p, base64.StdEncoding.EncodeToString(pub.Bytes()))
			}
		}
	}
	return b.Bytes()
}

// statSafe 检查路径是普通文件或目录本身（不跟随符号链接），且不能被组或其他用户写；private 时还不能被组或其他用户读。
func statSafe(path string, wantDir, private bool) error {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("缺少 %s", path)
		}
		return fmt.Errorf("读不了 %s: %v", path, err)
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%s 是符号链接（密钥环里只能是普通文件与目录）", path)
	case wantDir && !fi.IsDir():
		return fmt.Errorf("%s 应是目录", path)
	case !wantDir && !fi.Mode().IsRegular():
		return fmt.Errorf("%s 应是普通文件", path)
	}
	mode := fi.Mode().Perm()
	if mode&0o022 != 0 {
		want := "0400"
		if wantDir {
			want = "0500 或 0700"
		}
		return fmt.Errorf("%s 权限 %#o 过宽：组或其他用户可写（应为 %s）", path, mode, want)
	}
	if private && mode&0o077 != 0 {
		return fmt.Errorf("%s 权限 %#o 过宽：组或其他用户可读（私钥应为 0400）", path, mode)
	}
	return nil
}

// LoadKeyring 从本进程的密钥环目录构造受限视图的 LocalKMS：公钥环里当前版本的全部用途可加密，
// 私钥只能是 unwrap 列出的用途（各版本）。目录里出现名单外用途的私钥、缺名单内用途的私钥、私钥与公钥环对不上、
// 权限过宽、多余文件，一律返回错误（列全，点出文件名），不做任何「忽略多余的」。
func LoadKeyring(dir string, unwrap []Purpose) (*LocalKMS, error) {
	dir = filepath.Clean(dir)
	allow := map[Purpose]bool{}
	var errs []error
	for _, p := range unwrap {
		if _, ok := knownPurpose(string(p)); !ok {
			errs = append(errs, fmt.Errorf("用途 %q 不能用本地密钥环解包（只支持 %s）", kmsLabel(p), purposeList(KnownPurposes)))
			continue
		}
		allow[p] = true
	}
	if err := statSafe(dir, true, false); err != nil {
		return nil, err
	}
	pubPath := filepath.Join(dir, KeyringPubFile)
	if err := statSafe(pubPath, false, false); err != nil {
		return nil, err
	}
	pb, err := os.ReadFile(pubPath)
	if err != nil {
		return nil, fmt.Errorf("读不了 %s: %v", pubPath, err)
	}
	kr, err := parseKeyringPub(pb, pubPath)
	if err != nil {
		return nil, err
	}

	k := &LocalKMS{current: kr.current, pubs: map[Purpose]*ecdh.PublicKey{}, privs: map[string]*ecdh.PrivateKey{}, unwrap: map[Purpose]bool{}}
	for p, pub := range kr.versions[kr.current] {
		k.pubs[p] = pub
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("读不了目录 %s: %v", dir, err)
	}
	for _, e := range entries {
		name := e.Name()
		path := filepath.Join(dir, name)
		if name == KeyringPubFile {
			continue
		}
		if _, ok := kr.versions[name]; !ok {
			errs = append(errs, fmt.Errorf("多余的 %s：密钥环目录里只应有 %s 与公钥环里列出的版本子目录", path, KeyringPubFile))
			continue
		}
		if err := statSafe(path, true, false); err != nil {
			errs = append(errs, err)
			continue
		}
		vEntries, err := os.ReadDir(path)
		if err != nil {
			errs = append(errs, fmt.Errorf("读不了目录 %s: %v", path, err))
			continue
		}
		for _, ve := range vEntries {
			fpath := filepath.Join(path, ve.Name())
			pname, ok := strings.CutSuffix(ve.Name(), ".key")
			p, known := knownPurpose(pname)
			if !ok || !known {
				errs = append(errs, fmt.Errorf("不认识的文件 %s：版本目录里只能是 <用途>.key（用途：%s）", fpath, purposeList(KnownPurposes)))
				continue
			}
			if !allow[p] {
				errs = append(errs, fmt.Errorf("本进程不该持有 %s（%s 的私钥）：只允许 %s 的私钥，请从这个进程的挂载目录删掉（kms-keyring.sh layout 会重建）",
					fpath, p, purposeList(sortedPurposes(allow))))
				continue
			}
			pub := kr.versions[name][p]
			if pub == nil {
				errs = append(errs, fmt.Errorf("%s 在公钥环 %s 里没有对应的 %s %s 公钥", fpath, pubPath, name, p))
				continue
			}
			if err := statSafe(fpath, false, true); err != nil {
				errs = append(errs, err)
				continue
			}
			priv, err := readPrivKey(fpath)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !bytes.Equal(priv.PublicKey().Bytes(), pub.Bytes()) {
				errs = append(errs, fmt.Errorf("%s 与公钥环 %s 里的公钥对不上（文件放错了版本或用途？）", fpath, pubPath))
				continue
			}
			k.privs[kekID(name, p)] = priv
		}
	}
	// 需要的私钥：允许解包的用途 × 公钥环里有这个用途的每个版本（旧版本也要，用于解旧数据）
	for _, ver := range kr.order {
		for _, p := range KnownPurposes {
			if !allow[p] || kr.versions[ver][p] == nil {
				continue
			}
			if _, ok := k.privs[kekID(ver, p)]; !ok && !hasErrFor(errs, filepath.Join(dir, ver, string(p)+".key")) {
				errs = append(errs, fmt.Errorf("缺少私钥 %s（本进程要解 %s，版本 %s 的数据要用它）", filepath.Join(dir, ver, string(p)+".key"), p, ver))
			}
		}
	}
	if len(errs) > 0 {
		k.Wipe()
		return nil, errors.Join(errs...)
	}
	for p := range allow {
		k.unwrap[p] = true
	}
	return k, nil
}

func hasErrFor(errs []error, path string) bool {
	for _, e := range errs {
		if strings.Contains(e.Error(), path) {
			return true
		}
	}
	return false
}

func sortedPurposes(m map[Purpose]bool) []Purpose {
	out := make([]Purpose, 0, len(m))
	for p := range m {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func readPrivKey(path string) (*ecdh.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读不了 %s: %v", path, err)
	}
	defer Zero(b)
	line := bytes.TrimSpace(b)
	raw := make([]byte, base64.StdEncoding.DecodedLen(len(line)))
	defer Zero(raw)
	n, err := base64.StdEncoding.Decode(raw, line)
	if err != nil || n != 32 {
		return nil, fmt.Errorf("%s 不是一行 32 字节私钥的 base64", path) // 不回显内容
	}
	priv, err := ecdh.X25519().NewPrivateKey(raw[:32])
	if err != nil {
		return nil, fmt.Errorf("%s 的私钥无效", path)
	}
	return priv, nil
}

// CurrentVersion 返回当前（加密用的）密钥版本。
func (k *LocalKMS) CurrentVersion() string { return k.current }

// KeygenOptions 是 GenerateKeyring 的参数。
type KeygenOptions struct {
	// Version 是新版本号；为空时首版用 v1、之后按 vN 递增。
	Version string
	// Init 表示首次生成：目录里必须还没有公钥环（也没有别的文件）。没有公钥环又不带 Init 时拒绝——
	// 恢复服务器时应先从离线备份恢复密钥环，新生成一套同名 v1 会和备份里的 v1 冲突，期间写入的数据解不开。
	Init bool
}

// GenerateKeyring 在 dir 里生成一个新版本的密钥环（每个已知用途一对随机 X25519 密钥）。
//   - 首次（opt.Init）：建第一版并设为当前版本；
//   - 轮换：只暂存新版本（公钥环里加上它的公钥，current 不变），旧版本私钥原样保留。各进程带着新私钥重建之后
//     再用 PromoteKeyring 切 current——这样谁先重启都不会用别的进程还没有的私钥加密。已有暂存未启用的版本时拒绝。
//
// 私钥文件 0400、版本目录 0700：先在 dir 下的临时目录里写全并 fsync，再整体改名成 <dir>/<版本>，最后原子替换公钥环（0400）；
// 中途失败会删掉临时目录或已改名的版本目录，不留公钥环里没有的半成品。dir 不能是符号链接、不能给组或其他用户访问。
// 返回新版本号与写出的私钥文件路径（不返回、不打印私钥内容）。
func GenerateKeyring(dir string, opt KeygenOptions) (string, []string, error) {
	dir = filepath.Clean(dir)
	pubPath := filepath.Join(dir, KeyringPubFile)
	kr := &keyringPub{versions: map[string]map[Purpose]*ecdh.PublicKey{}}
	if b, err := os.ReadFile(pubPath); err == nil {
		if opt.Init {
			return "", nil, fmt.Errorf("已有密钥环 %s：--init 只用于首次生成（轮换去掉 --init）", pubPath)
		}
		if kr, err = parseKeyringPub(b, pubPath); err != nil {
			return "", nil, err
		}
		if st := kr.staged(); len(st) > 0 {
			return "", nil, fmt.Errorf("已有暂存、还没启用的版本 %s：先让各进程带着它重建再 promote，然后才能再生成新版本", strings.Join(st, "、"))
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", nil, err
	} else if !opt.Init {
		return "", nil, fmt.Errorf("没有现有密钥环 %s：首次生成用 --init；恢复服务器请先从离线备份恢复完整密钥环（新生成的同名版本会和备份冲突，期间写入的数据解不开）", pubPath)
	} else if ents, err := os.ReadDir(dir); err == nil && len(ents) > 0 {
		return "", nil, fmt.Errorf("%s 不是空目录但没有 %s：先查清来源，不要在上面生成", dir, KeyringPubFile)
	}
	version := opt.Version
	if version == "" {
		version = nextKeyringVersion(kr)
		if version == "" {
			return "", nil, fmt.Errorf("当前版本 %q 不是 vN 形式，无法自动递增：请用 --version 指定新版本号", kr.current)
		}
	}
	if !ValidKeyringVersion(version) {
		return "", nil, fmt.Errorf("版本号 %q 不合法（字母数字开头，只含字母数字 . _ -，最长 32）", version)
	}
	if _, dup := kr.versions[version]; dup {
		return "", nil, fmt.Errorf("版本 %s 已存在，不覆盖（轮换请用新的版本号）", version)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	if err := statSafe(dir, true, true); err != nil {
		return "", nil, fmt.Errorf("%w（完整密钥环目录只能给属主访问：chmod 700）", err)
	}
	vdir := filepath.Join(dir, version)
	if _, err := os.Lstat(vdir); err == nil {
		return "", nil, fmt.Errorf("%s 已存在（退役后没移走的版本目录？），不覆盖：轮换请用新的版本号", vdir)
	}
	tmpRoot, err := os.MkdirTemp(dir, ".gen.")
	if err != nil {
		return "", nil, err
	}
	defer func() {
		_ = chmodTreeWritable(tmpRoot)
		_ = os.RemoveAll(tmpRoot)
	}()
	tmpV := filepath.Join(tmpRoot, version)
	if err := os.Mkdir(tmpV, 0o700); err != nil {
		return "", nil, err
	}
	pubs := map[Purpose]*ecdh.PublicKey{}
	var names []string
	for _, p := range KnownPurposes {
		priv, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			return "", nil, err
		}
		name := string(p) + ".key"
		raw := priv.Bytes()
		line := []byte(base64.StdEncoding.EncodeToString(raw) + "\n")
		Zero(raw)
		err = writeSynced(filepath.Join(tmpV, name), line, 0o400)
		Zero(line)
		if err != nil {
			return "", nil, err
		}
		pubs[p] = priv.PublicKey()
		names = append(names, name)
	}
	if err := syncDir(tmpV); err != nil {
		return "", nil, err
	}
	first := kr.current == ""
	kr.versions[version] = pubs
	kr.order = append(kr.order, version)
	if first {
		kr.current = version
	}
	tmpPub := filepath.Join(tmpRoot, KeyringPubFile)
	if err := writeSynced(tmpPub, kr.encode(), 0o400); err != nil {
		return "", nil, err
	}
	if err := os.Rename(tmpV, vdir); err != nil {
		return "", nil, err
	}
	if err := os.Rename(tmpPub, pubPath); err != nil {
		// 公钥环换不过去：撤掉刚改名的版本目录，不留孤儿
		_ = chmodTreeWritable(vdir)
		_ = os.RemoveAll(vdir)
		return "", nil, err
	}
	if err := syncDir(dir); err != nil {
		return "", nil, err
	}
	files := make([]string, len(names))
	for i, n := range names {
		files[i] = filepath.Join(vdir, n)
	}
	return version, files, nil
}

// PromoteKeyring 把公钥环的当前版本切到已暂存的 version（轮换第二步）：version 必须在公钥环里、全部用途的公钥与私钥文件齐全。
// 调用方负责先让各进程带着 version 的私钥重建（kms-keyring.sh promote 会检查各进程的挂载目录）。返回切换前的版本。
func PromoteKeyring(dir, version string) (string, error) {
	dir = filepath.Clean(dir)
	pubPath := filepath.Join(dir, KeyringPubFile)
	b, err := os.ReadFile(pubPath)
	if err != nil {
		return "", fmt.Errorf("读不了 %s: %v", pubPath, err)
	}
	kr, err := parseKeyringPub(b, pubPath)
	if err != nil {
		return "", err
	}
	if version == kr.current {
		return "", fmt.Errorf("%s 已经是当前版本", version)
	}
	m := kr.versions[version]
	if m == nil {
		return "", fmt.Errorf("公钥环 %s 里没有版本 %q（先生成暂存）", pubPath, version)
	}
	for _, p := range KnownPurposes {
		if m[p] == nil && IsOptionalPurpose(p) {
			continue // 旧代码暂存的版本没有新增用途：promote 之后用 add-purpose 补
		}
		if m[p] == nil {
			return "", fmt.Errorf("公钥环里版本 %s 缺 %s 的公钥，不能设为当前版本", version, p)
		}
		kf := filepath.Join(dir, version, string(p)+".key")
		priv, err := readPrivKey(kf)
		if err != nil {
			return "", fmt.Errorf("%v，不能设为当前版本", err)
		}
		if !bytes.Equal(priv.PublicKey().Bytes(), m[p].Bytes()) {
			return "", fmt.Errorf("%s 与公钥环里的公钥对不上，不能设为当前版本", kf)
		}
	}
	prev := kr.current
	kr.current = version
	tmp, err := os.MkdirTemp(dir, ".gen.")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	tp := filepath.Join(tmp, KeyringPubFile)
	if err := writeSynced(tp, kr.encode(), 0o400); err != nil {
		return "", err
	}
	if err := os.Rename(tp, pubPath); err != nil {
		return "", err
	}
	return prev, syncDir(dir)
}

// AddKeyringPurposes 在当前版本里补生成缺的用途（已上线的 v1 密钥环没有 channel_secret）。
// 只补 KnownPurposes 里当前版本还没有的用途：每个一对新的随机 X25519 密钥，私钥写 <dir>/<当前版本>/<用途>.key（0400），
// 再原子替换公钥环（current 不变、已有密钥一个字节都不动）。没有缺的返回空列表（重复执行无害）。
// 有暂存未启用的版本时拒绝（先 promote）；版本目录里已有同名私钥文件（上次中断的残留）时拒绝，不覆盖。
// 返回补上的用途与写出的私钥文件路径（不返回、不打印私钥内容）。
func AddKeyringPurposes(dir string) ([]Purpose, []string, error) {
	dir = filepath.Clean(dir)
	pubPath := filepath.Join(dir, KeyringPubFile)
	b, err := os.ReadFile(pubPath)
	if err != nil {
		return nil, nil, fmt.Errorf("读不了 %s: %v（先 generate --init，或从离线备份恢复完整密钥环）", pubPath, err)
	}
	kr, err := parseKeyringPub(b, pubPath)
	if err != nil {
		return nil, nil, err
	}
	if st := kr.staged(); len(st) > 0 {
		return nil, nil, fmt.Errorf("有暂存、还没启用的版本 %s：先 promote 再补用途", strings.Join(st, "、"))
	}
	if err := statSafe(dir, true, true); err != nil {
		return nil, nil, fmt.Errorf("%w（完整密钥环目录只能给属主访问：chmod 700）", err)
	}
	cur := kr.versions[kr.current]
	var missing []Purpose
	for _, p := range KnownPurposes {
		if cur[p] == nil {
			missing = append(missing, p)
		}
	}
	if len(missing) == 0 {
		return nil, nil, nil
	}
	vdir := filepath.Join(dir, kr.current)
	if err := statSafe(vdir, true, false); err != nil {
		return nil, nil, err
	}
	// 版本目录可能是 0500：临时给属主加回写权限，写完恢复原权限
	fi, err := os.Stat(vdir)
	if err != nil {
		return nil, nil, err
	}
	if err := os.Chmod(vdir, fi.Mode().Perm()|0o700); err != nil {
		return nil, nil, err
	}
	defer os.Chmod(vdir, fi.Mode().Perm())
	var files []string
	undo := func() {
		for _, f := range files {
			_ = os.Remove(f)
		}
	}
	for _, p := range missing {
		f := filepath.Join(vdir, string(p)+".key")
		if _, err := os.Lstat(f); err == nil {
			undo()
			return nil, nil, fmt.Errorf("%s 已存在但公钥环里没有对应公钥（上次中断的残留？）：确认来源后移走再执行", f)
		}
		priv, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			undo()
			return nil, nil, err
		}
		raw := priv.Bytes()
		line := []byte(base64.StdEncoding.EncodeToString(raw) + "\n")
		Zero(raw)
		err = writeSynced(f, line, 0o400)
		Zero(line)
		if err != nil {
			undo()
			return nil, nil, err
		}
		files = append(files, f)
		cur[p] = priv.PublicKey()
	}
	if err := syncDir(vdir); err != nil {
		undo()
		return nil, nil, err
	}
	tmp, err := os.MkdirTemp(dir, ".gen.")
	if err != nil {
		undo()
		return nil, nil, err
	}
	defer os.RemoveAll(tmp)
	tp := filepath.Join(tmp, KeyringPubFile)
	if err := writeSynced(tp, kr.encode(), 0o400); err != nil {
		undo()
		return nil, nil, err
	}
	if err := os.Rename(tp, pubPath); err != nil {
		undo()
		return nil, nil, err
	}
	return missing, files, syncDir(dir)
}

// staged 返回排在 current 之后的版本（已暂存、还没启用）。
func (kr *keyringPub) staged() []string {
	i := slices.Index(kr.order, kr.current)
	if i < 0 {
		return nil
	}
	return slices.Clone(kr.order[i+1:])
}

func writeSynced(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// chmodTreeWritable 给属主加回写权限，好删除 0400 文件所在的 0500 目录（清理用）。
func chmodTreeWritable(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
}

func nextKeyringVersion(kr *keyringPub) string {
	if kr.current == "" {
		return "v1"
	}
	n, err := strconv.Atoi(strings.TrimPrefix(kr.current, "v"))
	if !strings.HasPrefix(kr.current, "v") || err != nil || n < 0 {
		return ""
	}
	for {
		n++
		v := "v" + strconv.Itoa(n)
		if !slices.Contains(kr.order, v) {
			return v
		}
	}
}
