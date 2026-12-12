package market

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"

	"speedtoken/server/internal/platform/crypto"
)

// 买家侧「卖家 · 分组」展示。

// platformJoin 关联挂牌资产所属的上游平台（已删除的平台不算；B1 删除平台时会把分组资产的 platform_id 置空）。
const platformJoin = ` LEFT JOIN supplier_platforms spl ON spl.id = a.platform_id AND spl.deleted_at IS NULL`

// sellerNameCol 是买家侧卖家名：卖家昵称；为空时平台名；再为空时资产名。平台自营卖家（含它导入的上游平台，2026-11-23）一律显示「SpeedToken 自营」，不露上游平台名。平台采购挂牌与 seller_display_name 相同。
const sellerNameCol = `CASE WHEN COALESCE(sp.is_self_operated, false) THEN COALESCE(NULLIF(u.nickname, ''), 'SpeedToken 自营')
	WHEN l.po_item_id IS NULL THEN COALESCE(NULLIF(u.nickname, ''), NULLIF(spl.name, ''), a.name)
	ELSE COALESCE(NULLIF(u.nickname, ''), ` + poAssetName + `) END`

// groupNameCol / groupNoteCol：只有上游平台的分组资产才有分组名与分组说明（卖家自述），其余为 NULL。
// 平台自营卖家导入的上游平台分组不下发分组名与说明（评估 G1：自营统一显示「SpeedToken 自营」，不露上游分组）。要求查询里 sp = 挂牌卖家的 seller_profiles（与 sellerNameCol 相同）。
const groupNameCol = `CASE WHEN l.po_item_id IS NULL AND spl.id IS NOT NULL AND NOT COALESCE(sp.is_self_operated, false) THEN a.group_name END`
const groupNoteCol = `CASE WHEN l.po_item_id IS NULL AND spl.id IS NOT NULL AND NOT COALESCE(sp.is_self_operated, false) THEN NULLIF(a.group_note, '') END`

// SellerFoldKey 是同一卖家挂牌的折叠键：Hasher.Hash("seller_fold", 卖家 ID 十进制) 的前 16 位；不暴露卖家 ID。
// 没有 Hasher（只在部分测试里）时退回不带密钥的 SHA-256，仍然同一卖家相同、不同卖家不同。
func SellerFoldKey(h *crypto.Hasher, sellerID int64) string {
	v := strconv.FormatInt(sellerID, 10)
	if h != nil {
		return h.Hash("seller_fold", v)[:16]
	}
	s := sha256.Sum256([]byte("seller_fold\x00" + v))
	return hex.EncodeToString(s[:])[:16]
}
