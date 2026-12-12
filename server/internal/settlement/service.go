package settlement

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"golang.org/x/sync/singleflight"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/accountverify"
	"speedtoken/server/internal/platform/clock"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/invoicecheck"
	"speedtoken/server/internal/platform/settings"
	"speedtoken/server/internal/platform/storage"
)

// 本包读的系统设置里，platform/settings 没有常量的键（值在 0002_defaults.sql 与本组迁移里）。
const (
	keyTop3ConcentrationMaxPPM = "top3_concentration_max_ppm"
	keyRebateGMVCap            = "rebate_gmv_cap"
	keyRebateDays              = "rebate_days"
	keyInvoiceTimeoutDays      = "settle_invoice_timeout_days"
	keyStatementGenerateHour   = "statement_generate_hour"
)

// Service 是结算模块的业务实现。dispute、risk 通过 New(d) 拿到同一套能力（暂挂、冲正）。
type Service struct {
	DB        *pgxpool.Pool
	Settings  *settings.Store
	Clock     clock.Clock
	Encrypter crypto.Encrypter
	Hasher    *crypto.Hasher
	Log       *slog.Logger
	Storage   storage.Store // 读打款回单（GET /sell/settlement-requests/{id}/voucher）
	Redis     *redis.Client // 自动整单转入余额后通知钱包缓存失效
	// InvoiceCheck 是结算发票查验渠道（复用采购的 invoicecheck；开发 Fake，生产接入前一律服务不可用）。nil = 不查验
	InvoiceCheck invoicecheck.Verifier
	// AccountVerify 是收款账户核验渠道（开发 Fake，生产接入前 Unconfigured）。nil = 不核验
	AccountVerify accountverify.Verifier

	// 出对账单预览防连点（复核）：同参数合并、不同参数串行
	previewSF singleflight.Group
	previewMu sync.Mutex
}

// New 从 Deps 构造 Service。
func New(d *app.Deps) *Service {
	s := &Service{DB: d.DB, Settings: d.Settings, Clock: d.Clock, Encrypter: d.Encrypter, Hasher: d.Hasher, Log: d.Log, Storage: d.Storage,
		Redis: d.Redis, InvoiceCheck: d.InvoiceCheck, AccountVerify: d.AccountVerify}
	if s.Clock == nil {
		s.Clock = clock.Real{}
	}
	if s.Log == nil {
		s.Log = slog.Default()
	}
	if s.Settings == nil && d.DB != nil {
		s.Settings = settings.New(d.DB)
	}
	return s
}

func (s *Service) now() time.Time { return s.Clock.Now().UTC() }

func (s *Service) int64Setting(ctx context.Context, key string, def int64) int64 {
	v, err := s.Settings.Int64(ctx, key)
	if err != nil {
		s.Log.Warn("settlement: setting missing, using default", "key", key, "err", err)
		return def
	}
	return v
}

func (s *Service) boolSetting(ctx context.Context, key string) bool {
	v, err := s.Settings.Bool(ctx, key)
	if err != nil {
		s.Log.Warn("settlement: setting missing, using false", "key", key, "err", err)
		return false
	}
	return v
}
