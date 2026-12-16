package asset_test

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"speedtoken/server/internal/asset"
	"speedtoken/server/internal/asset/testkit"
	"speedtoken/server/internal/platform/crypto"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 恢复前连通检测、沿用已存 Key 重新检测、单独改协议。

// runProbe 模拟 probe 进程跑一轮检测任务。
func runProbe(t *testing.T, k *testkit.Kit) {
	t.Helper()
	if err := asset.RunDiscovery(context.Background(), k.D); err != nil {
		t.Fatal(err)
	}
}

// probeable 把 testkit 直接插入的资产（占位密文、不可连地址）接到真实可连的上游，并用 key 重新加密。
func probeable(t *testing.T, k *testkit.Kit, assetID int64, base, key string) {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	sealed, err := k.D.Encrypter.SealFor(context.Background(), crypto.PurposeUpstreamKey, []byte(key), asset.KeyAAD(assetID))
	if err != nil {
		t.Fatal(err)
	}
	k.Exec(`UPDATE assets SET base_url = $2, base_host = $3, base_port = $4, api_key_cipher = $5, dek_wrapped = $6, kek_version = $7 WHERE id = $1`,
		assetID, base, u.Hostname(), port, sealed.Ciphertext, sealed.WrappedDEK, sealed.KEKVersion)
}

func listingStatus(t *testing.T, k *testkit.Kit, id int64) int16 {
	t.Helper()
	l, err := asset.GetListing(context.Background(), k.D.DB, id, false)
	if err != nil {
		t.Fatal(err)
	}
	return l.Status
}

func TestResumeRunsConnectivityProbe(t *testing.T) {
	k := newKit(t)
	s := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	srv := fakeUpstream(t, "sk-good-77")
	base := devHost(t, srv)
	f := k.Listing(s.ID, "r1.example.com", "gpt-4o", enum.ListingPaused, 12_000_000, 48_000_000, now.Add(-30*24*time.Hour))
	probeable(t, k, f.AssetID, base, "sk-bad-77") // 上游不认这把 Key：连通检测会鉴权失败
	lp := "/api/console/sell/listings/" + ids.Format(ids.Listing, f.ListingID)

	// 恢复：先建检测任务，挂牌仍是暂停
	r := s.Do("POST", lp+"/resume", nil)
	if r.Status != 200 {
		t.Fatalf("resume %d %s", r.Status, r.Body)
	}
	m := r.M(t)
	tid, _ := m["probe_task_id"].(string)
	if tid == "" || m["status"] != "paused" {
		t.Fatalf("resume resp %s", r.Body)
	}
	if st := listingStatus(t, k, f.ListingID); st != enum.ListingPaused {
		t.Fatalf("listing resumed before probe: %d", st)
	}
	// 排队中再点一次：并入同一个任务
	if r := s.Do("POST", lp+"/resume", nil); r.Status != 200 || r.M(t)["probe_task_id"] != tid {
		t.Fatalf("second resume %d %s", r.Status, r.Body)
	}
	r = s.Do("GET", "/api/console/sell/quick/probe/"+tid, nil)
	if m := r.M(t); m["purpose"] != "resume" || m["status"] != "pending" || m["outcome"] != nil {
		t.Fatalf("pending task %s", r.Body)
	}

	// 连通未通过：保持暂停，结果写原因，发站内信
	runProbe(t, k)
	if st := listingStatus(t, k, f.ListingID); st != enum.ListingPaused {
		t.Fatalf("resumed although probe failed: %d", st)
	}
	r = s.Do("GET", "/api/console/sell/quick/probe/"+tid, nil)
	out, _ := r.M(t)["outcome"].(map[string]any)
	if out == nil || !strings.Contains(out["reason"].(string), "连通检测未通过") || len(out["resumed"].([]any)) != 0 || len(out["skipped"].([]any)) != 1 {
		t.Fatalf("failed outcome %s", r.Body)
	}
	if k.Count(`SELECT count(*) FROM messages WHERE user_id = $1 AND title LIKE '恢复未成功%'`, s.ID) != 1 {
		t.Fatal("seller not notified")
	}

	receipt := func() map[string]any {
		t.Helper()
		r := s.Do("GET", "/api/console/sell/listings", nil)
		if r.Status != 200 || strings.Contains(string(r.Body), "sk-bad-77") {
			t.Fatalf("list %d", r.Status)
		}
		return r.M(t)["items"].([]any)[0].(map[string]any)
	}
	result, ok := receipt()["recovery_result"].(map[string]any)
	if !ok || result["kind"] != "resume" || result["id"] != tid || result["result"] != asset.ErrCatAuth || result["finished_at"] == nil || len(result) != 4 {
		t.Fatalf("lost recovery failure after refresh: %+v", result)
	}
	// 修好 Key 后再恢复：通过 → 在售
	probeable(t, k, f.AssetID, base, "sk-good-77")
	r = s.Do("POST", lp+"/resume", nil)
	tid2, _ := r.M(t)["probe_task_id"].(string)
	if r.Status != 200 || tid2 == "" || tid2 == tid {
		t.Fatalf("resume again %d %s", r.Status, r.Body)
	}
	runProbe(t, k)
	if st := listingStatus(t, k, f.ListingID); st != enum.ListingListed {
		t.Fatalf("not resumed after probe pass: %d", st)
	}
	r = s.Do("GET", "/api/console/sell/quick/probe/"+tid2, nil)
	out, _ = r.M(t)["outcome"].(map[string]any)
	if out == nil || len(out["resumed"].([]any)) != 1 || out["reason"] != nil {
		t.Fatalf("pass outcome %s", r.Body)
	}
	if receipt()["recovery_result"] != nil {
		t.Fatal("stale receipt after recovery")
	}
	if k.Count(`SELECT count(*) FROM messages WHERE user_id=$1 AND title='连通检测通过，挂牌已恢复' AND target=$2`, s.ID,
		"/sell/assets/"+ids.Format(ids.Asset, f.AssetID)+"?listing_id="+ids.Format(ids.Listing, f.ListingID)) != 1 {
		t.Fatal("expected seller receipt linking to resumed listing")
	}
	if k.Count(`SELECT count(*) FROM audit_logs WHERE action = 'listing.resume' AND object_id = $1`, ids.Format(ids.Listing, f.ListingID)) != 1 {
		t.Fatal("resume audit")
	}
	// 已在售：不能再恢复
	if r := s.Do("POST", lp+"/resume", nil); r.Status != 409 {
		t.Fatalf("resume listed %d", r.Status)
	}
}

func TestAssetResumeRecheckAtProbeTime(t *testing.T) {
	k := newKit(t)
	s := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	srv := fakeUpstream(t, "sk-good-88")
	f := k.Listing(s.ID, "r1.example.com", "gpt-4o", enum.ListingPaused, 12_000_000, 48_000_000, now.Add(-30*24*time.Hour))
	probeable(t, k, f.AssetID, devHost(t, srv), "sk-good-88")

	r := s.Do("POST", "/api/console/sell/assets/"+ids.Format(ids.Asset, f.AssetID)+"/resume", nil)
	m := r.M(t)
	if r.Status != 200 || m["probe_task_id"] == nil || len(m["affected"].([]any)) != 1 {
		t.Fatalf("asset resume %d %s", r.Status, r.Body)
	}
	tid := m["probe_task_id"].(string)
	// 排队期间运营强制暂停：检测通过也不恢复，列在 skipped
	k.Exec(`UPDATE listings SET pause_reason = $2, paused_by = $3 WHERE id = $1`, f.ListingID, enum.PauseOperator, enum.PausedByOperator)
	runProbe(t, k)
	if st := listingStatus(t, k, f.ListingID); st != enum.ListingPaused {
		t.Fatalf("operator-paused listing resumed: %d", st)
	}
	r = s.Do("GET", "/api/console/sell/quick/probe/"+tid, nil)
	out, _ := r.M(t)["outcome"].(map[string]any)
	if out == nil || len(out["resumed"].([]any)) != 0 || !strings.Contains(string(r.Body), "运营") {
		t.Fatalf("recheck outcome %s", r.Body)
	}
}

func TestReprobeKeepsStoredKeyAndProtocolPatch(t *testing.T) {
	k := newKit(t)
	ctx := context.Background()
	srv := fakeUpstream(t, "sk-keep-1234")
	base := devHost(t, srv)
	s := k.Seller(enum.KYCEnterprise)
	p := quickAsset(t, k, s, base, "sk-keep-1234")
	aid, _ := ids.Parse(ids.Asset, p.AssetID)

	// 不填地址和 Key、只改协议重新检测：沿用已存的，密文不变
	var cipher1 []byte
	if err := k.D.DB.QueryRow(ctx, `SELECT api_key_cipher FROM assets WHERE id = $1`, aid).Scan(&cipher1); err != nil {
		t.Fatal(err)
	}
	r := s.Do("POST", "/api/console/sell/quick/probe", map[string]any{"asset_id": p.AssetID, "protocol": "anthropic"})
	if r.Status != 200 {
		t.Fatalf("reprobe keep %d %s", r.Status, r.Body)
	}
	m := r.M(t)
	if m["protocol"] != "anthropic" || m["key_masked"] != "****1234" || m["task_id"] == p.TaskID {
		t.Fatalf("reprobe resp %s", r.Body)
	}
	runProbe(t, k)
	r = s.Do("GET", "/api/console/sell/quick/probe/"+m["task_id"].(string), nil)
	if res, _ := r.M(t)["result"].(map[string]any); res["connectivity"] != "pass" || r.M(t)["purpose"] != "listing" {
		t.Fatalf("reprobe result %s", r.Body)
	}
	var cipher2 []byte
	var proto int16
	if err := k.D.DB.QueryRow(ctx, `SELECT api_key_cipher, protocol FROM assets WHERE id = $1`, aid).Scan(&cipher2, &proto); err != nil {
		t.Fatal(err)
	}
	if string(cipher1) != string(cipher2) || proto != enum.ProtocolAnthropic {
		t.Fatalf("key must be kept, protocol changed: proto %d", proto)
	}
	if key, err := asset.OpenUpstreamKey(ctx, k.D.DB, k.D.Opener, aid, false); err != nil || string(key) != "sk-keep-1234" {
		t.Fatalf("stored key %v", err)
	}

	// PATCH 只改协议：建新的检测任务（latest_probe 换成新任务）
	r = s.Do("PATCH", "/api/console/sell/assets/"+p.AssetID, map[string]any{"protocol": "openai"})
	if r.Status != 200 {
		t.Fatalf("patch protocol %d %s", r.Status, r.Body)
	}
	lp, _ := r.M(t)["latest_probe"].(map[string]any)
	if r.M(t)["protocol"] != "openai" || lp == nil || lp["status"] != "pending" || lp["task_id"] == m["task_id"] {
		t.Fatalf("patch resp %s", r.Body)
	}
	runProbe(t, k)
	r = s.Do("GET", "/api/console/sell/quick/probe/"+lp["task_id"].(string), nil)
	if res, _ := r.M(t)["result"].(map[string]any); res["connectivity"] != "pass" {
		t.Fatalf("patch probe %s", r.Body)
	}
	// 协议不变：不建任务
	before := k.Count(`SELECT count(*) FROM asset_probe_tasks WHERE asset_id = $1`, aid)
	if r := s.Do("PATCH", "/api/console/sell/assets/"+p.AssetID, map[string]any{"protocol": "openai"}); r.Status != 200 {
		t.Fatalf("patch same %d", r.Status)
	}
	if k.Count(`SELECT count(*) FROM asset_probe_tasks WHERE asset_id = $1`, aid) != before {
		t.Fatal("same protocol must not enqueue")
	}

	// 别人的资产：404；Key 已销毁时不能沿用
	other := k.Seller(enum.KYCEnterprise)
	if r := other.Do("POST", "/api/console/sell/quick/probe", map[string]any{"asset_id": p.AssetID}); r.Status != 404 {
		t.Fatalf("other seller %d", r.Status)
	}
	k.Exec(`UPDATE assets SET key_destroyed_at = now() WHERE id = $1`, aid)
	if r := s.Do("POST", "/api/console/sell/quick/probe", map[string]any{"asset_id": p.AssetID}); r.Status != 409 {
		t.Fatalf("destroyed key %d %s", r.Status, r.Body)
	}
	if r := s.Do("PATCH", "/api/console/sell/assets/"+p.AssetID, map[string]any{"protocol": "anthropic"}); r.Status != 409 {
		t.Fatalf("patch destroyed %d", r.Status)
	}
	k.Exec(`UPDATE assets SET key_destroyed_at = NULL WHERE id = $1`, aid)

	// 有在售挂牌：不能改协议
	f := k.Listing(s.ID, "r9.example.com", "gpt-4o", enum.ListingListed, 12_000_000, 48_000_000, k.Clock.Now().Add(-time.Hour))
	if r := s.Do("PATCH", "/api/console/sell/assets/"+ids.Format(ids.Asset, f.AssetID), map[string]any{"protocol": "anthropic"}); r.Status != 409 {
		t.Fatalf("patch listed %d %s", r.Status, r.Body)
	}
}

// 恢复检测本身出错（平台侧，如 Key 解不开）不说 Key 无效、不归咎卖家；租约过期重跑不重复发站内信。
func TestResumeProbePlatformErrorAndDedupe(t *testing.T) {
	k := newKit(t)
	s := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	// testkit 的资产是占位密文：probe 解密必然失败，模拟平台侧故障
	f := k.Listing(s.ID, "r1.example.com", "gpt-4o", enum.ListingPaused, 12_000_000, 48_000_000, now.Add(-30*24*time.Hour))
	r := s.Do("POST", "/api/console/sell/listings/"+ids.Format(ids.Listing, f.ListingID)+"/resume", nil)
	tid, _ := r.M(t)["probe_task_id"].(string)
	if r.Status != 200 || tid == "" {
		t.Fatalf("resume %d %s", r.Status, r.Body)
	}
	runProbe(t, k)
	if st := listingStatus(t, k, f.ListingID); st != enum.ListingPaused {
		t.Fatalf("resumed although probe errored: %d", st)
	}
	r = s.Do("GET", "/api/console/sell/quick/probe/"+tid, nil)
	body := string(r.Body)
	out, _ := r.M(t)["outcome"].(map[string]any)
	if out == nil || !strings.Contains(out["reason"].(string), "平台检测出错") || strings.Contains(body, "Key 已失效") || strings.Contains(body, "key_unavailable") {
		t.Fatalf("platform error outcome %s", body)
	}
	item := s.Do("GET", "/api/console/sell/listings?status=paused", nil).M(t)["items"].([]any)[0].(map[string]any)
	if result, ok := item["recovery_result"].(map[string]any); !ok || result["result"] != "platform_error" {
		t.Fatalf("platform problem shown as seller key failure: %v", result)
	}
	cnt := func() int {
		return k.Count(`SELECT count(*) FROM messages WHERE user_id = $1 AND title LIKE '恢复未成功%'`, s.ID)
	}
	if cnt() != 1 || k.Count(`SELECT count(*) FROM messages WHERE user_id = $1 AND title = '恢复未成功：平台检测出错' AND body NOT LIKE '%Key 已失效%'`, s.ID) != 1 {
		t.Fatal("platform error message")
	}
	// 租约过期后任务被重新领取再跑：不重复发信
	tidN, err := ids.Parse(asset.ProbeTaskKind, tid)
	if err != nil {
		t.Fatal(err)
	}
	k.Exec(`UPDATE asset_probe_tasks SET status = $2, lease_until = $3 WHERE id = $1`, tidN, asset.ProbeRunning, now.Add(-time.Minute))
	runProbe(t, k)
	if k.Count(`SELECT count(*) FROM asset_probe_tasks WHERE id = $1 AND attempts = 2`, tidN) != 1 {
		t.Fatal("task not re-run")
	}
	if cnt() != 1 {
		t.Fatalf("duplicate message on rerun: %d", cnt())
	}
}

func TestResumeCycleRejectsOldProbe(t *testing.T) {
	k := newKit(t)
	seller := k.Seller(enum.KYCEnterprise)
	now := k.Clock.Now()
	f := k.Listing(seller.ID, "resume-cycle.example.com", "gpt-4o", enum.ListingPaused, 12_000_000, 48_000_000, now.Add(-time.Hour))
	probeable(t, k, f.AssetID, devHost(t, fakeUpstream(t, "sk-good-cycle")), "sk-good-cycle")
	path := "/api/console/sell/listings/" + ids.Format(ids.Listing, f.ListingID) + "/resume"
	start := func() string {
		r := seller.Do("POST", path, nil)
		if r.Status != 200 {
			t.Fatalf("%d %s", r.Status, r.Body)
		}
		return r.M(t)["probe_task_id"].(string)
	}
	first := start()
	k.Clock.Advance(time.Second)
	k.Exec(`UPDATE listings SET paused_at=$1 WHERE id=$2`, k.Clock.Now(), f.ListingID)
	runProbe(t, k)
	if listingStatus(t, k, f.ListingID) != enum.ListingPaused {
		t.Fatal("old probe resumed a new seller pause")
	}
	if result := seller.Do("GET", "/api/console/sell/quick/probe/"+first, nil); !strings.Contains(string(result.Body), "暂停") {
		t.Fatal(string(result.Body))
	}
	start()
	runProbe(t, k)
	if listingStatus(t, k, f.ListingID) != enum.ListingListed {
		t.Fatal("fresh probe should resume")
	}
}
