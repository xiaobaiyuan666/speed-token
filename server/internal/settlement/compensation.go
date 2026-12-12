package settlement

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// CreateCompensation 生成一条平台赔付卖家的结算明细（type = compensation）并立即过账到 payable（生成即可用，进下一期对账单、计入随时转）。
// 会计按「营业外支出—赔付」入账（accounting 的 compensation 分录）。争议自动退款经卖家申请复核、认定不该退时，
// 由平台补回卖家被冲掉的收入，不再向买家追扣。amount 为正（微元）。tx 传调用方事务。
func CreateCompensation(ctx context.Context, tx pgx.Tx, sellerID, amount int64, now time.Time) (int64, error) {
	if amount <= 0 {
		return 0, errors.New("settlement: 赔付金额必须为正")
	}
	now = now.UTC()
	eid := ids.New()
	if _, err := tx.Exec(ctx, `INSERT INTO settlement_entries (id, seller_id, type, gross_amount, platform_fee, seller_income, status,
		release_at, settle_at, released_at, created_at) VALUES ($1, $2, $3, 0, 0, $4, $5, $6, $6, $6, $6)`,
		eid, sellerID, enum.EntryCompensation, amount, enum.EntryReleased, now); err != nil {
		return 0, err
	}
	e, err := lockEntry(ctx, tx, eid)
	if err != nil {
		return 0, err
	}
	s := &Service{Clock: clock.NewFake(now)}
	if err := s.postEntries(ctx, tx, []*Entry{e}); err != nil {
		return 0, err
	}
	return eid, nil
}
