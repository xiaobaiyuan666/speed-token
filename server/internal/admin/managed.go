package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/account"
	"speedtoken/server/internal/app"
	"speedtoken/server/internal/kyc"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/outbox"
	"speedtoken/server/internal/procurement"
	"speedtoken/server/internal/wallet"
)

// PlatformSellerInput 是建（或升级）平台自营卖家的输入。Phone 为空时建平台托管账号（占位号，不能短信或密码登录，
// 超管经管理端「托管账号 › 进入卖家中心」使用）；有手机号时建可用该手机号短信登录的普通账号。
type PlatformSellerInput struct {
	Phone        string
	StaffID      int64
	ListingLimit int
	Via          string // cli / admin
}

// PlatformSellerResult 是结果。
type PlatformSellerResult struct {
	UserID   int64
	Created  bool
	Operator string
	CanSell  bool
}

var mobileRe = regexp.MustCompile(`^1[3-9]\d{9}$`)

// CreatePlatformSeller 在同一事务内创建平台自营卖家或升级已有账号。
// 企业实名取系统设置 operator_entity（全称、统一社会信用代码）、签卖家协议、卖出能力 APPROVED、is_self_operated、挂牌上限、
// 系统设置 po_platform_seller 指向它、审计 user.platform_seller。重复执行幂等。需要 d.Encrypter（id_no 用途）与 d.Hasher（api 进程）。
func CreatePlatformSeller(ctx context.Context, d *app.Deps, in PlatformSellerInput) (PlatformSellerResult, error) {
	var res PlatformSellerResult
	p := strings.TrimSpace(in.Phone)
	if p != "" && !mobileRe.MatchString(p) {
		return res, errors.New("手机号须是 11 位手机号")
	}
	if in.ListingLimit < 1 || in.ListingLimit > 10000 {
		return res, errors.New("挂牌上限取 1～10000")
	}
	if d.Encrypter == nil || d.Hasher == nil {
		return res, errors.New("本进程没有加密或哈希能力：请在 api 进程里执行")
	}
	staffID := in.StaffID
	var op struct {
		Name string `json:"name"`
		USCC string `json:"uscc"`
	}
	var raw []byte
	if err := d.DB.QueryRow(ctx, `SELECT value FROM system_settings WHERE key = 'operator_entity'`).Scan(&raw); err != nil {
		return res, err
	}
	_ = json.Unmarshal(raw, &op)
	op.Name, op.USCC = strings.TrimSpace(op.Name), strings.ToUpper(strings.TrimSpace(op.USCC))
	if op.Name == "" || !regexp.MustCompile(`^[0-9A-Z]{18}$`).MatchString(op.USCC) {
		return res, errors.New("系统设置 operator_entity 的全称或统一社会信用代码没填好：先在管理端「系统设置 › 基本信息 › 运营主体」填写")
	}
	idHash := d.Hasher.Hash("uscc", op.USCC)

	now := time.Now().UTC()
	var uid int64
	created := false
	err := db.InTx(ctx, d.DB, func(tx pgx.Tx) error {
		created = false
		var err error
		if p != "" {
			err = tx.QueryRow(ctx, `SELECT id FROM users WHERE phone = $1 FOR UPDATE`, p).Scan(&uid)
		} else {
			// 托管：沿用已有的平台托管自营卖家（只应有一个）
			err = tx.QueryRow(ctx, `SELECT u.id FROM users u JOIN seller_profiles sp ON sp.user_id = u.id
				WHERE u.managed_by_platform AND sp.is_self_operated ORDER BY u.id LIMIT 1 FOR UPDATE OF u`).Scan(&uid)
		}
		switch {
		case db.IsNoRows(err):
			uid, created = ids.New(), true
			phone, managed := p, false
			if phone == "" { // 占位号：9 开头、11 位，不是手机号格式，短信与密码登录都进不来
				phone, managed = fmt.Sprintf("9%010d", uid%10_000_000_000), true
			}
			if _, err := tx.Exec(ctx, `INSERT INTO users (id, phone, managed_by_platform, created_at, updated_at) VALUES ($1, $2, $3, $4, $4)`,
				uid, phone, managed, now); err != nil {
				return err
			}
			if err := kyc.EnsureSellerProfile(ctx, tx, uid); err != nil {
				return err
			}
			if err := wallet.CreateEmpty(ctx, tx, uid); err != nil {
				return err
			}
			cur, err := account.CurrentAgreements(ctx, tx, now)
			if err != nil {
				return err
			}
			for _, k := range []int16{enum.AgreementUserService, enum.AgreementPrivacy} {
				if a, ok := cur[k]; ok {
					if err := account.Sign(ctx, tx, a.ID, uid, nil, now); err != nil {
						return err
					}
				}
			}
			if _, err := outbox.Enqueue(ctx, tx, outbox.Task{Kind: outbox.KindUserCreate, ObjectID: ids.Format(ids.User, uid), ObjectVersion: 1}); err != nil {
				return err
			}
		case err != nil:
			return err
		}
		ext := ids.Format(ids.User, uid)

		// 企业实名：已有通过的记录就不再写；同一主体在别的账号已通过时拒绝（与正常实名同一规则）
		var hasApproved bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM identity_verifications WHERE user_id = $1 AND status = $2)`,
			uid, enum.KYCApproved).Scan(&hasApproved); err != nil {
			return err
		}
		if !hasApproved {
			var other bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM identity_verifications WHERE kind = $1 AND id_no_hash = $2 AND status = $3 AND user_id <> $4)`,
				enum.IdentityEnterprise, idHash, enum.KYCApproved, uid).Scan(&other); err != nil {
				return err
			}
			if other {
				return errors.New("运营主体已在其他账号完成企业实名：请改用那个账号的手机号")
			}
			recID := ids.New()
			sealed, err := d.Encrypter.SealFor(ctx, crypto.PurposeIDNo, []byte(op.USCC), "id_no:"+ids.Format(ids.IdentityVerify, recID))
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO identity_verifications (id, user_id, kind, real_name, id_no_enc, id_no_tail, id_no_hash, provider,
				status, reviewer_id, opinion, submitted_at, decided_at) VALUES ($1, $2, $3, $4, $5, $6, $7, 'platform', $8, $9, $10, $11, $11)`,
				recID, uid, enum.IdentityEnterprise, op.Name, sealed.Pack(), op.USCC[len(op.USCC)-4:], idHash, enum.KYCApproved, staffID,
				"平台自营主体：取自系统设置运营主体（platform-seller 命令）", now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE users SET kyc_type = 2, kyc_verified_at = $2, updated_at = $2 WHERE id = $1`, uid, now); err != nil {
				return err
			}
		}
		// 卖家协议
		cur, err := account.CurrentAgreements(ctx, tx, now)
		if err != nil {
			return err
		}
		sa, ok := cur[enum.AgreementSeller]
		if !ok {
			return errors.New("没有生效的卖家协议：先导入协议")
		}
		if err := account.Sign(ctx, tx, sa.ID, uid, nil, now); err != nil {
			return err
		}
		if err := kyc.EnsureSellerProfile(ctx, tx, uid); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE seller_profiles SET status = $2, is_self_operated = true, listing_limit = GREATEST(listing_limit, $3), updated_at = $4
			WHERE user_id = $1`, uid, enum.SellerApproved, in.ListingLimit, now); err != nil {
			return err
		}
		if _, _, err := kyc.RecomputeCanSell(ctx, tx, uid); err != nil {
			return err
		}
		v, _ := json.Marshal(ext)
		if _, err := tx.Exec(ctx, `UPDATE system_settings SET value = $2, updated_by = $3, updated_at = now() WHERE key = $1`,
			procurement.SettingPlatformSeller, v, staffID); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{ActorType: enum.ActorStaff, ActorID: staffID, Action: "user.platform_seller", ObjectType: "user",
			ObjectID: ext, After: map[string]any{"via": in.Via, "created": created, "managed": p == "", "listing_limit": in.ListingLimit, "operator": op.Name}})
	})
	if err != nil {
		return res, err
	}
	if d.Settings != nil {
		d.Settings.Invalidate()
	}
	res = PlatformSellerResult{UserID: uid, Created: created, Operator: op.Name}
	_ = d.DB.QueryRow(ctx, `SELECT can_sell FROM users WHERE id = $1`, uid).Scan(&res.CanSell)
	return res, nil
}
