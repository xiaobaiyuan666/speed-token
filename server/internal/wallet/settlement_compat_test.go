package wallet_test

// 引入 settlement 后，它的 init 用 settlement.Ledger 替换 wallet.Income：本包全部收入转入、卖家侧调账的测试
// 因此按 settlement 的台账实现跑一遍（与生产装配一致）。
import (
	"fmt"
	"testing"

	_ "speedtoken/server/internal/settlement"
	"speedtoken/server/internal/wallet"
)

func TestIncomeLedgerIsSettlement(t *testing.T) {
	if got := fmt.Sprintf("%T", wallet.Income); got != "settlement.Ledger" {
		t.Fatalf("Income = %s", got)
	}
}
