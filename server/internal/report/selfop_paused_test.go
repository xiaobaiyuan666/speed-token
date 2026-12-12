package report

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/platform/enum"
)

// 平台自有货源暂停满 2 小时进超管待办「自营挂牌暂停」，落到上游平台页暂停区；
// 不满 2 小时、卖家自己暂停的、第三方卖家的都不算；运营看不到。
func TestSelfOpPausedTodo(t *testing.T) {
	f := setup(t)
	bg := context.Background()
	p := f.d.DB
	sup := staffRow(t, f, "sup", enum.RoleSuper)
	ops := staffRow(t, f, "ops", enum.RoleOperator)
	find := func(view roleView, me int64) *AdminTodo {
		t.Helper()
		items, err := f.h.adminTodos(bg, f.now, view, me)
		if err != nil {
			t.Fatal(err)
		}
		for i := range items {
			if items[i].Type == "selfop_paused" {
				return &items[i]
			}
		}
		return nil
	}
	pause := func(lid int64, reason string, ago time.Duration) {
		t.Helper()
		if _, err := p.Exec(bg, `UPDATE listings SET status = $2, pause_reason = $3, paused_by = 4, paused_at = $4 WHERE id = $1`,
			lid, enum.ListingPaused, reason, f.now.Add(-ago)); err != nil {
			t.Fatal(err)
		}
	}
	// 第三方卖家的暂停不算
	pause(f.lA, enum.PauseUnavailable, 30*time.Hour)
	// 自营刚暂停 1 小时：还在自动重测第一档，不进待办
	pause(f.lB, enum.PauseUnavailable, time.Hour)
	if td := find(viewOf(enum.RoleSuper), sup); td != nil && td.Count != 0 {
		t.Fatalf("grace %+v", td)
	}
	// 满 2 小时：进待办；满 24 小时超期
	pause(f.lB, enum.PauseOverhead, 25*time.Hour)
	td := find(viewOf(enum.RoleSuper), sup)
	if td == nil || td.Count != 1 || td.Breakdown["overhead"] != 1 || td.Target != "/admin/upstream-platforms?focus=paused" || !td.Overdue {
		t.Fatalf("todo %+v", td)
	}
	if find(viewOf(enum.RoleOperator), ops) != nil {
		t.Fatal("ops must not see selfop_paused")
	}
	// 卖家（平台自己）主动暂停的不算
	pause(f.lB, enum.PauseSeller, 25*time.Hour)
	if td := find(viewOf(enum.RoleSuper), sup); td != nil && td.Count != 0 {
		t.Fatalf("seller pause %+v", td)
	}
	if todoTitle("selfop_paused") != "自营挂牌暂停" {
		t.Fatal("title")
	}
}
