package review_test

import (
	"context"
	"testing"
	"time"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/review"
)

func TestPausedReviewPrioritizesCurrentHumanWork(t *testing.T) {
	k := testkit.New(t, asset.Register, review.Register)
	k.Model("gpt-4o", "OpenAI", 18_000_000, 72_000_000)
	s := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	a := k.Listing(s.ID, "review-a.example", "gpt-4o", enum.ListingPaused, 10_000_000, 40_000_000, now)
	b := k.Listing(s.ID, "review-b.example", "gpt-4o", enum.ListingPaused, 10_000_000, 40_000_000, now)
	k.Exec(`UPDATE listings SET pause_reason='fingerprint',paused_by=$1,paused_at=$2 WHERE id=$3`, enum.PausedBySystem, now.Add(-4*time.Hour), a.ListingID)
	k.Exec(`UPDATE listings SET pause_reason='overhead',paused_by=$1,paused_at=$2 WHERE id=$3`, enum.PausedBySystem, now.Add(-time.Hour), b.ListingID)
	k.Exec(`INSERT INTO listing_auto_retests(listing_id,paused_at,pause_reason,human_reason)
 SELECT id,paused_at,'overhead',CASE WHEN id=$1 THEN '过期原因' END FROM listings WHERE id IN ($1,$2)`, a.ListingID, b.ListingID)
	for _, n := range []int{1, 2} {
		rows, err := review.PausedReviews(context.Background(), k.D.DB, now, n)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != n || rows[0].ListingID != ids.Format(ids.Listing, b.ListingID) || rows[0].AutoRetest || rows[0].HumanReason == nil {
			t.Fatalf("human review missing with limit %d: %+v", n, rows)
		}
		if n == 2 && (rows[1].HumanReason != nil || !rows[1].AutoRetest) {
			t.Fatalf("stale review leaked: %+v", rows[1])
		}
	}
}
