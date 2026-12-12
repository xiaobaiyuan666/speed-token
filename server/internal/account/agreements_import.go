package account

import (
	"context"
	"strings"
	"time"

	"speedtoken/server/internal/file"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/storage"
)

// 初始化导入（admin/initimport）用的导出函数：与 POST /api/admin/agreements 同一套规则。

// ValidAgreementVersion 判断协议版本号格式（1–32 位，字母、数字、点、下划线、横线）。
func ValidAgreementVersion(v string) bool { return versionRe.MatchString(v) }

// MaxAgreementContent 是协议正文（Markdown）的长度上限，与管理端登记新版本相同。
const MaxAgreementContent = 1 << 20

// InsertAgreement 把正文存进对象存储（files.purpose = agreement，上传者记 ownerStaffID），再写一个协议版本。
// q 传事务；(kind, version) 已存在返回 409。返回协议 ID 与正文的对象存储键。
func InsertAgreement(ctx context.Context, st storage.Store, q db.Querier, kind enum.AgreementKind, version, content string,
	effectiveFrom time.Time, ownerStaffID int64, now time.Time) (int64, string, error) {
	content = strings.TrimSpace(content)
	switch {
	case !kind.Valid():
		return 0, "", httpx.BadRequest("kind 取 user_service、seller、privacy")
	case !ValidAgreementVersion(version):
		return 0, "", httpx.BadRequest("版本号 1–32 位，只含字母、数字、点、下划线、横线")
	case content == "" || len(content) > MaxAgreementContent:
		return 0, "", httpx.BadRequest("协议正文不能为空，最长 1MB")
	}
	f, err := file.Save(ctx, st, q, file.Upload{OwnerType: enum.FileOwnerStaff, OwnerID: ownerStaffID, Purpose: enum.FileAgreement,
		Name: kind.Code() + "-" + version + ".md", Body: strings.NewReader(content), Now: now})
	if err != nil {
		return 0, "", err
	}
	id := ids.New()
	_, err = q.Exec(ctx, `INSERT INTO agreements (id, kind, version, content_key, effective_from, created_at, content_sha256) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		id, int16(kind), version, f.Key, effectiveFrom, now, f.SHA256) // 版本哈希
	if db.IsUniqueViolation(err, "") {
		return 0, "", httpx.Conflict("该协议已有同名版本：" + kind.Code() + " " + version)
	}
	if err != nil {
		return 0, "", err
	}
	return id, f.Key, nil
}
