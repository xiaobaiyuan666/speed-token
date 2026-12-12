package admin

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/auth"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

// pickDTO 是用户选择器里的一行：只给认人用的最少信息，手机号一律脱敏，不给个人实名姓名。
type pickDTO struct {
	ID             string  `json:"id"`
	Label          string  `json:"label"` // 昵称 → 企业名称 → 脱敏手机号
	PhoneMasked    string  `json:"phone_masked"`
	Nickname       *string `json:"nickname"`
	EnterpriseName *string `json:"enterprise_name"`
	KYCType        string  `json:"kyc_type"`
	SellStatus     string  `json:"sell_status"`
}

// pickLimit 是选择器一次最多返回的条数（尾号 4 位、昵称可能命中多人，让员工再加条件）。
const pickLimit = 10

// GET /api/admin/users/pick?q=（运营、财务、超管）：管理页按买家 / 卖家 / 供应商筛选时的「用户选择器」。
// q：usr_… 按 ID；11 位数字按手机号；4 位数字按手机尾号；其他按昵称或已通过的企业名称包含匹配（至少 2 个字）。
// 个人实名姓名不参与模糊搜索（与用户列表同口径，避免按姓氏枚举个人）。最多 10 条，按注册时间倒序。
func (h *handler) pickUsers(w http.ResponseWriter, r *http.Request) error {
	kw := strings.TrimSpace(r.URL.Query().Get("q"))
	var a sqlArgs
	switch {
	case kw == "":
		httpx.OK(w, map[string]any{"items": []pickDTO{}})
		return nil
	case strings.HasPrefix(kw, string(ids.User)+"_"):
		id, err := ids.Parse(ids.User, kw)
		if err != nil {
			return httpx.BadRequest("用户 ID 格式不对")
		}
		a.add(`u.id = ?`, id)
	case isDigits(kw) && len(kw) == 11:
		a.add(`u.phone = ?`, kw)
	case isDigits(kw) && len(kw) == 4:
		a.add(`right(u.phone, 4) = ?`, kw)
	case isDigits(kw):
		return httpx.BadRequest("输入 11 位手机号、手机尾号 4 位、昵称、企业名称或用户 ID（usr_…）")
	case utf8.RuneCountInString(kw) < 2:
		return httpx.BadRequest("昵称或企业名称至少输入 2 个字")
	default:
		like := "%" + escapeLike(kw) + "%"
		a.add(`(u.nickname ILIKE ? OR EXISTS (SELECT 1 FROM identity_verifications iv WHERE iv.user_id = u.id AND iv.status = ? AND iv.kind = ?
			AND iv.real_name ILIKE ?))`, like, enum.KYCApproved, enum.IdentityEnterprise, like)
	}
	lim := a.next(pickLimit)
	rows, err := h.d.DB.Query(r.Context(), `SELECT u.id, u.phone, NULLIF(btrim(u.nickname), ''), u.kyc_type, COALESCE(sp.status, 0),
		(SELECT iv.real_name FROM identity_verifications iv WHERE iv.user_id = u.id AND iv.kind = 2 AND iv.status = 3
		  ORDER BY iv.decided_at DESC NULLS LAST LIMIT 1)
		FROM users u LEFT JOIN seller_profiles sp ON sp.user_id = u.id`+a.where()+` ORDER BY u.id DESC LIMIT `+lim, a.args...)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (pickDTO, error) {
		var x pickDTO
		var id int64
		var phone string
		var kyc, sell int16
		if err := row.Scan(&id, &phone, &x.Nickname, &kyc, &sell, &x.EnterpriseName); err != nil {
			return x, err
		}
		x.ID = ids.Format(ids.User, id)
		x.PhoneMasked = auth.MaskPhone(phone)
		x.KYCType = enum.KYCType(kyc).Code()
		x.SellStatus = enum.SellerStatus(sell).Code()
		switch {
		case x.Nickname != nil:
			x.Label = *x.Nickname
		case x.EnterpriseName != nil:
			x.Label = *x.EnterpriseName
		default:
			x.Label = x.PhoneMasked
		}
		return x, nil
	})
	if err != nil {
		return err
	}
	if list == nil {
		list = []pickDTO{}
	}
	httpx.OK(w, map[string]any{"items": list})
	return nil
}
