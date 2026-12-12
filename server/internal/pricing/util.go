package pricing

import (
	"strconv"
	"time"

	"speedtoken/server/internal/app"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/platform/money"
)

func itoa(n int) string { return strconv.Itoa(n) }

func newID() int64 { return ids.New() }

func nowOf(d *app.Deps) time.Time {
	if d != nil && d.Clock != nil {
		return d.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func moneyUP(v int64) money.UnitPrice { return money.UnitPrice(v) }
