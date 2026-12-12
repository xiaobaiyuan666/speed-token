package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/audit"
	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

var usernameRe = regexp.MustCompile(`^[a-z][a-z0-9_.-]{2,31}$`)

// initialPassword 生成初始密码（16 位小写字母数字，展示一次，首次登录须修改）。
func initialPassword() string {
	for {
		p := ids.RandomToken(10)
		if checkPasswordPolicy(p) == nil {
			return p
		}
	}
}

// staffSnapshot 是写进审计的后台账号快照（不含密码哈希、两步验证密钥）。
func staffSnapshot(s *staffRow) map[string]any {
	d := s.dto()
	return map[string]any{"username": d.Username, "display_name": d.DisplayName, "role": d.Role.Code(),
		"status": d.Status.Code(), "totp_bound": d.TOTPBound, "must_change_password": d.MustChangePassword}
}

// GET /api/admin/staff?role=&status=&keyword=&page=&page_size=
func (h *handler) listStaff(w http.ResponseWriter, r *http.Request) error {
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	var a sqlArgs
	if v, ok, err := parseEnumQuery(r, "role", enum.ParseStaffRole); err != nil {
		return err
	} else if ok {
		a.add(`role = ?`, v)
	}
	if v, ok, err := parseEnumQuery(r, "status", enum.ParseStaffStatus); err != nil {
		return err
	} else if ok {
		a.add(`status = ?`, v)
	}
	if kw := strings.TrimSpace(r.URL.Query().Get("keyword")); kw != "" {
		like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.ToLower(kw)) + "%"
		a.add(`(username LIKE ? OR lower(coalesce(display_name, '')) LIKE ?)`, like, like)
	}
	ctx := r.Context()
	var total int64
	if err := h.d.DB.QueryRow(ctx, `SELECT count(*) FROM staff`+a.where(), a.args...).Scan(&total); err != nil {
		return err
	}
	lim, off := a.next(p.PageSize), a.next(p.Offset())
	rows, err := h.d.DB.Query(ctx, `SELECT `+staffCols+` FROM staff`+a.where()+` ORDER BY id LIMIT `+lim+` OFFSET `+off, a.args...)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (staffDTO, error) {
		s, err := scanStaff(row)
		if err != nil {
			return staffDTO{}, err
		}
		return s.dto(), nil
	})
	if err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(list, total, p))
	return nil
}

type staffWithPassword struct {
	staffDTO
	InitialPassword string `json:"initial_password"` // 只在本次响应出现一次
}

// pendingPasswordHash 是「待另一位超管签发初始密码」时 password_hash 的占位值：不是 argon2id 格式，任何密码都校验不过。
const pendingPasswordHash = "!pending-issue"

// selfIssue 表示发起的超管可以自己拿到新密码：开发环境跳过两步验证（ST_DEV_SKIP_TOTP=1，生产恒为 false）时，
// 那时只凭密码就能登录，签发人是谁无所谓；e2e 与演练只有一位超管，靠这条照旧自助建号。
// 单管理员模式开着时也是（只有一名主管理员，没有「另一位超管」可签发；四眼规则本身已放开）。
func (h *handler) selfIssue(ctx context.Context) bool {
	return h.skipTOTP || h.singleAdmin(ctx)
}

// singleAdmin 读单管理员模式开关。
func (h *handler) singleAdmin(ctx context.Context) bool {
	return h.d != nil && h.d.DB != nil && approval.SingleAdmin(ctx, h.d.DB)
}

// POST /api/admin/staff {username, display_name, role}
// 首次登录须改密并绑定两步验证（不在这里生成 TOTP 密钥：超管不应持有别人的第二因素）。
//
// 初始密码不返回给建号的超管，账号进入「待签发」，由另一位超管
// 调 POST /api/admin/staff/{id}/issue-password 签发（密码只给签发人、只展示一次）。否则一位超管能自己建个财务账号、
// 用返回的密码先登录绑上自己的认证器，再用两个身份走完调账、线下充值等双人复核。
func (h *handler) createStaff(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Username    string         `json:"username"`
		DisplayName string         `json:"display_name"`
		Role        enum.StaffRole `json:"role"`
	}
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	username := normUsername(req.Username)
	if !usernameRe.MatchString(username) {
		return httpx.BadRequest("账号名为 3–32 位小写字母、数字、下划线、点或短横线，以字母开头")
	}
	if !req.Role.Valid() {
		return httpx.BadRequest("role 取 ops、finance、super")
	}
	name := strings.TrimSpace(req.DisplayName)
	if utf8.RuneCountInString(name) > 32 {
		return httpx.BadRequest("显示名不能超过 32 字")
	}
	ctx := r.Context()
	me := staffOf(r)
	pw, hash := "", pendingPasswordHash
	var reqBy any = me.SubjectID
	selfIssue := h.selfIssue(ctx)
	if selfIssue {
		pw = initialPassword()
		var err error
		if hash, err = auth.HashPassword(pw); err != nil {
			return err
		}
		reqBy = nil
	}
	id := ids.New()
	var st *staffRow
	err := db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO staff (id, username, display_name, password_hash, role, status, must_change_password, created_by,
				credential_requested_by, credential_requested_at)
			VALUES ($1, $2, NULLIF($3, ''), $4, $5, $6, true, $7, $8, CASE WHEN $8::bigint IS NULL THEN NULL ELSE now() END)`,
			id, username, name, hash, int16(req.Role), enum.StaffActive, me.SubjectID, reqBy)
		if db.IsUniqueViolation(err, "") {
			return httpx.Conflict("账号名已存在")
		}
		if err != nil {
			return err
		}
		st, err = loadStaff(ctx, tx, `id = $1`, id)
		if err != nil {
			return err
		}
		aft := staffSnapshot(st)
		if selfIssue && !h.skipTOTP {
			aft["single_admin"] = true // 单管理员模式：初始密码直接给建号人
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "staff.create", ObjectType: "staff", ObjectID: ids.Format(ids.Staff, id), After: aft})
	})
	if err != nil {
		return err
	}
	if pw == "" {
		httpx.WriteJSON(w, http.StatusCreated, st.dto())
		return nil
	}
	httpx.WriteJSON(w, http.StatusCreated, staffWithPassword{staffDTO: st.dto(), InitialPassword: pw})
	return nil
}

// POST /api/admin/staff/{id}/issue-password {reason?}：签发「待签发」账号的初始密码。
//
// 只能由发起建号 / 重置密码以外的另一位超管签发，也不能给自己签发；密码只在本次响应出现一次，
// 账号 must_change_password = true（首次登录先改密、绑两步验证）。只有一位超管时，用服务器上的
// `speedtoken admin-create` 再建一位超管。
func (h *handler) issuePassword(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.Staff)
	if err != nil {
		return err
	}
	ctx := r.Context()
	me := staffOf(r)
	if id == me.SubjectID {
		return httpx.E(httpx.CodeForbidden, "不能给自己签发密码")
	}
	pw := initialPassword()
	hash, err := auth.HashPassword(pw)
	if err != nil {
		return err
	}
	var after *staffRow
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		cur, err := loadStaff(ctx, tx, `id = $1 FOR UPDATE`, id)
		if err != nil {
			return err
		}
		if cur == nil {
			return httpx.NotFound("后台账号不存在")
		}
		if cur.CredReqBy == nil {
			return httpx.Conflict("该账号没有待签发的初始密码")
		}
		if *cur.CredReqBy == me.SubjectID {
			if err := approval.Self(ctx, tx, httpx.E(httpx.CodeForbidden, "建号或重置密码的超管不能自己签发，请由另一位超管签发"),
				"staff.password_issue", "staff", ids.Format(ids.Staff, id)); err != nil {
				return err
			}
		}
		if cur.Status != enum.StaffActive {
			return httpx.Conflict("账号已停用，请先恢复启用")
		}
		if _, err := tx.Exec(ctx, `UPDATE staff SET password_hash = $2, must_change_password = true,
				credential_requested_by = NULL, credential_requested_at = NULL WHERE id = $1`, id, hash); err != nil {
			return err
		}
		if after, err = loadStaff(ctx, tx, `id = $1`, id); err != nil {
			return err
		}
		aft := staffSnapshot(after)
		aft["requested_by"] = ids.Format(ids.Staff, *cur.CredReqBy)
		return audit.Write(ctx, tx, audit.Entry{Action: "staff.password_issue", ObjectType: "staff", ObjectID: ids.Format(ids.Staff, id),
			Before: staffSnapshot(cur), After: aft})
	})
	if err != nil {
		return err
	}
	if err := h.d.Sessions.DestroyAll(ctx, h.d.Sessions.Staff, id); err != nil {
		return httpx.Wrap(httpx.CodeUnavailable, "密码已签发，但注销其会话失败，请重试", err)
	}
	httpx.OK(w, staffWithPassword{staffDTO: after.dto(), InitialPassword: pw})
	return nil
}

// PATCH /api/admin/staff/{id} {display_name?, role?, status?, reset_password?, reset_totp?, reason?}
//
// 规则：不能修改自己的角色、停用自己、重置自己的两步验证（防止把自己锁在外面，改自己密码走 /auth/password）；
// 不能让系统里没有正常状态的超管；改角色、停用、重置密码或两步验证后，该账号的全部会话立即失效。
func (h *handler) patchStaff(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathID(r, "id", ids.Staff)
	if err != nil {
		return err
	}
	var req struct {
		DisplayName   *string           `json:"display_name"`
		Role          *enum.StaffRole   `json:"role"`
		Status        *enum.StaffStatus `json:"status"`
		ResetPassword bool              `json:"reset_password"`
		ResetTOTP     bool              `json:"reset_totp"`
		Reason        string            `json:"reason"`
	}
	if err := httpx.ReadJSON(w, r, &req, 4<<10); err != nil {
		return err
	}
	if req.DisplayName == nil && req.Role == nil && req.Status == nil && !req.ResetPassword && !req.ResetTOTP {
		return httpx.BadRequest("没有要修改的字段")
	}
	if req.Role != nil && !req.Role.Valid() {
		return httpx.BadRequest("role 取 ops、finance、super")
	}
	if req.Status != nil && !req.Status.Valid() {
		return httpx.BadRequest("status 取 active、disabled")
	}
	if req.DisplayName != nil && utf8.RuneCountInString(strings.TrimSpace(*req.DisplayName)) > 32 {
		return httpx.BadRequest("显示名不能超过 32 字")
	}
	sensitive := req.Role != nil || req.Status != nil || req.ResetPassword || req.ResetTOTP
	reason := strings.TrimSpace(req.Reason)
	if sensitive {
		if reason, err = cleanReason(req.Reason, "原因"); err != nil {
			return err
		}
	}
	ctx := r.Context()
	me := staffOf(r)
	if id == me.SubjectID && (req.Role != nil || req.Status != nil || req.ResetTOTP || req.ResetPassword) {
		return httpx.E(httpx.CodeForbidden, "不能修改自己的角色、状态、密码或两步验证；改自己的密码请用「修改密码」")
	}

	// 重置密码同建号，只登记「待签发」，新密码由另一位超管签发（开发跳过两步验证时除外）
	var newPW string
	var hash string
	pending := false
	singleIssue := false
	if req.ResetPassword {
		if h.selfIssue(ctx) {
			singleIssue = !h.skipTOTP
			newPW = initialPassword()
			if hash, err = auth.HashPassword(newPW); err != nil {
				return err
			}
		} else {
			hash, pending = pendingPasswordHash, true
		}
	}
	var before, after *staffRow
	var revoke bool
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		// 锁住全部正常状态的超管，保证「至少留一个超管」的检查与修改原子
		if _, err := tx.Exec(ctx, `SELECT id FROM staff WHERE role = $1 AND status = $2 ORDER BY id FOR UPDATE`, enum.RoleSuper, enum.StaffActive); err != nil {
			return err
		}
		cur, err := loadStaff(ctx, tx, `id = $1 FOR UPDATE`, id)
		if err != nil {
			return err
		}
		if cur == nil {
			return httpx.NotFound("后台账号不存在")
		}
		before = cur
		role, status := cur.Role, cur.Status
		if req.Role != nil {
			role = int16(*req.Role)
		}
		if req.Status != nil {
			status = int16(*req.Status)
		}
		if cur.Role == enum.RoleSuper && cur.Status == enum.StaffActive && (role != enum.RoleSuper || status != enum.StaffActive) {
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM staff WHERE role = $1 AND status = $2 AND id <> $3`,
				enum.RoleSuper, enum.StaffActive, id).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return httpx.Conflict("系统里至少要保留一个正常状态的超管")
			}
		}
		if req.ResetTOTP && len(cur.TOTPEnc) == 0 {
			return httpx.Conflict("该账号尚未绑定两步验证")
		}
		revoke = role != cur.Role || status != cur.Status || req.ResetPassword || req.ResetTOTP
		name := cur.DisplayName
		if req.DisplayName != nil {
			v := strings.TrimSpace(*req.DisplayName)
			name = &v
		}
		_, err = tx.Exec(ctx, `UPDATE staff SET display_name = NULLIF($2, ''), role = $3, status = $4,
				password_hash = CASE WHEN $5 THEN $6 ELSE password_hash END,
				must_change_password = CASE WHEN $5 THEN true ELSE must_change_password END,
				totp_secret_enc = CASE WHEN $7 THEN NULL ELSE totp_secret_enc END,
				totp_last_step = CASE WHEN $7 THEN NULL ELSE totp_last_step END,
				totp_bound_at = CASE WHEN $7 THEN NULL ELSE totp_bound_at END,
				credential_requested_by = CASE WHEN $8 THEN $9::bigint WHEN $5 THEN NULL ELSE credential_requested_by END,
				credential_requested_at = CASE WHEN $8 THEN now() WHEN $5 THEN NULL ELSE credential_requested_at END
			WHERE id = $1`, id, deref(name), role, status, req.ResetPassword, hash, req.ResetTOTP, pending, me.SubjectID)
		if err != nil {
			return err
		}
		after, err = loadStaff(ctx, tx, `id = $1`, id)
		if err != nil {
			return err
		}
		aft := staffSnapshot(after)
		if req.ResetPassword {
			aft["password_reset"] = true
			if pending {
				aft["password_issue_pending"] = true
			}
			if singleIssue {
				aft["single_admin"] = true
			}
		}
		if req.ResetTOTP {
			aft["totp_reset"] = true
		}
		if reason != "" {
			aft["reason"] = reason
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "staff.update", ObjectType: "staff", ObjectID: ids.Format(ids.Staff, id),
			Before: staffSnapshot(before), After: aft})
	})
	if err != nil {
		return err
	}
	if revoke {
		if err := h.d.Sessions.DestroyAll(ctx, h.d.Sessions.Staff, id); err != nil {
			return httpx.Wrap(httpx.CodeUnavailable, "账号已修改，但注销其会话失败，请重试", err)
		}
	}
	if req.ResetPassword && newPW != "" {
		httpx.OK(w, staffWithPassword{staffDTO: after.dto(), InitialPassword: newPW})
		return nil
	}
	httpx.OK(w, after.dto())
	return nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// jsonOf 编码为 JSON（出错时返回 null，只用于审计快照）。
func jsonOf(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return b
}
