package verification

import (
	"context"
	"errors"
	"time"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/ids"
)

// 给其他模块调用的函数（README「跨模块需求」登记了调用方）。q 传调用方的事务。

// StartListingVerification 由 asset 在「第三步 提交」（DRAFT → VERIFYING）的同一事务里调用：创建上架验真（全量 7 组）。
// 验真 deployment 由 probe 执行前经 outbox 请求注册，asset 不需要另行入队。
func StartListingVerification(ctx context.Context, q db.Querier, listingID, assetVersionID, applicantID int64) (int64, error) {
	by := enum.ActorUser
	if applicantID == 0 {
		by = enum.ActorSystem
	}
	return Start(ctx, q, StartInput{ListingID: listingID, AssetVersionID: assetVersionID, Trigger: enum.TriggerListing, Scope: ScopeFull,
		RequestedByType: by, RequestedBy: applicantID, ReplaceQueuedSampling: true})
}

// ChangeKind 是在售挂牌变更的类型（02 第 3 节「已上架挂牌的变更」）。
type ChangeKind int

const (
	ChangeKeyOrLimit    ChangeKind = iota + 1 // 改 Key、限速、只改路径：快速验真
	ChangeUpstreamModel                       // 改上游模型名：快速验真 + 指纹项
	ChangeHost                                // 换主机名：完整验真（之后走人工审核）
	// ChangeProxy 是换出站代理（含去掉代理）：快速验真（V0-2 含代理地址检查、V1、V2、V3），不需要人工审核。
	// 代理只做 CONNECT / SOCKS 转发，到上游仍是端到端 TLS（egress 校验上游证书），看不到也改不了内容，只影响可达性、延迟与出口 IP。
	ChangeProxy
)

// StartChangeVerification 由 asset 在变更提交的同一事务里调用（trigger=change）。结论经 AfterVerdict 交回 asset 决定是否切换版本，
// 挂牌状态不因变更验真改变（通过前旧版本继续服务）。
func StartChangeVerification(ctx context.Context, q db.Querier, listingID, assetVersionID, applicantID int64, kind ChangeKind) (int64, error) {
	scope := ScopeQuick
	switch kind {
	case ChangeUpstreamModel:
		scope = ScopeQuickIdentity
	case ChangeHost:
		scope = ScopeFull
	}
	by := enum.ActorUser
	if applicantID == 0 {
		by = enum.ActorSystem
	}
	return Start(ctx, q, StartInput{ListingID: listingID, AssetVersionID: assetVersionID, Trigger: enum.TriggerChange, Scope: scope,
		RequestedByType: by, RequestedBy: applicantID, ReplaceQueuedSampling: true})
}

// StartDisputeVerification 由 dispute 在受理「模型一致性存疑」争议时调用：加跑一轮指纹抽检，结果附在争议里。
// 不受 verify_daily_max、probe_daily_budget 限制。
func StartDisputeVerification(ctx context.Context, q db.Querier, listingID, staffID int64) (int64, error) {
	return Start(ctx, q, StartInput{ListingID: listingID, Trigger: enum.TriggerDispute, Scope: ScopeIdentity,
		RequestedByType: enum.ActorStaff, RequestedBy: staffID, ReplaceQueuedSampling: true})
}

// CancelForListing 取消该 listing 进行中的验真（卖家撤回 VERIFYING → DRAFT、下架等），并请求删除验真 deployment。
// 正在执行的探针在下一次写进度时发现被取消并停止。返回取消的报告数。
func CancelForListing(ctx context.Context, q db.Querier, listingID int64, reason string) (int, error) {
	if reason == "" {
		reason = "withdrawn"
	}
	rows, err := q.Query(ctx, `
		UPDATE verification_reports SET state = $2, error_code = $3, finished_at = now(), lease_until = NULL, updated_at = now()
		 WHERE listing_id = $1 AND state IN ($4, $5)
		RETURNING id, channel_at IS NOT NULL`, listingID, StateCancelled, reason, StateQueued, StateRunning)
	if err != nil {
		return 0, err
	}
	type c struct {
		id      int64
		channel bool
	}
	var list []c
	for rows.Next() {
		var x c
		if err := rows.Scan(&x.id, &x.channel); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, x := range list {
		if x.channel {
			if err := (OutboxChannel{}).Release(ctx, q, listingID, x.id); err != nil {
				return 0, err
			}
		}
	}
	return len(list), nil
}

// ReusableReport 返回 7 天内、同一资产版本、已出结论且没有失败的上架或全量验真报告（02 第 3 节 PENDING_REVIEW → DRAFT 后
// 「接入配置未变可复用 7 天内的验真报告」）。没有返回 0, false。
func ReusableReport(ctx context.Context, q db.Querier, listingID, assetVersionID int64) (int64, bool, error) {
	var id int64
	err := q.QueryRow(ctx, `
		SELECT id FROM verification_reports
		 WHERE listing_id = $1 AND asset_version_id = $2 AND state = $3 AND scope = $4 AND verdict IN ($5, $6)
		   AND finished_at > now() - interval '7 days'
		 ORDER BY finished_at DESC LIMIT 1`, listingID, assetVersionID, StateFinished, ScopeFull, enum.VerdictPass, enum.VerdictGray).Scan(&id)
	if db.IsNoRows(err) {
		return 0, false, nil
	}
	return id, err == nil, err
}

// Approval 是审核通过前的验真检查结果（review 调用）。
type Approval struct {
	ReportID   int64
	Verdict    int16
	GrayFlag   bool
	Decision   *int16 // 灰区裁决：enum.ApprovalApproved / ApprovalRejected
	CanApprove bool
	Reason     string
}

// ErrNoReport 表示该 listing 没有可用的验真报告。
var ErrNoReport = errors.New("verification: 没有已完成的验真报告")

// ApprovalCheck：必过项失败不可强制通过（任何角色都不行）；灰区必须先裁决放行（必填理由）。
// 取该 listing 最近一份已出结论的全量验真（上架、重新验真）。
func ApprovalCheck(ctx context.Context, q db.Querier, listingID int64) (Approval, error) {
	var a Approval
	err := q.QueryRow(ctx, `
		SELECT id, verdict, gray_flag, decision FROM verification_reports
		 WHERE listing_id = $1 AND state = $2 AND scope = $3 AND verdict IS NOT NULL
		 ORDER BY finished_at DESC LIMIT 1`, listingID, StateFinished, ScopeFull).Scan(&a.ReportID, &a.Verdict, &a.GrayFlag, &a.Decision)
	if db.IsNoRows(err) {
		return a, ErrNoReport
	}
	if err != nil {
		return a, err
	}
	switch {
	case a.Verdict == enum.VerdictFail:
		a.Reason = "验真必过项未通过，不能放行"
	case a.Verdict == enum.VerdictGray && (a.Decision == nil || *a.Decision != enum.ApprovalApproved):
		a.Reason = "模型身份灰区尚未裁决放行"
	default:
		a.CanApprove = true
	}
	return a, nil
}

// Badge 是交易大厅验真徽章需要的数据：7 组结论与最近验真时间。
type Badge struct {
	ListingID  string           `json:"listing_id"`
	VerifiedAt *time.Time       `json:"verified_at"`
	Groups     map[Group]Status `json:"groups"`
	Official   bool             `json:"official"`
	Notes      []string         `json:"notes"`
	Metering   map[string]any   `json:"metering,omitempty"`
}

// Badges 返回一组挂牌的验真徽章（market 的报价表、挂牌详情调用；只含结论，不含原始数据）。
func Badges(ctx context.Context, q db.Querier, listingIDs []int64) (map[int64]Badge, error) {
	out := map[int64]Badge{}
	if len(listingIDs) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `
		SELECT DISTINCT ON (r.listing_id) `+reportCols+`
		  FROM verification_reports r
		 WHERE r.listing_id = ANY ($1) AND r.state = $2 AND r.verdict IS NOT NULL
		 ORDER BY r.listing_id, r.finished_at DESC`, listingIDs, StateFinished)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanReport(rows)
		if err != nil {
			return nil, err
		}
		b := Badge{ListingID: ids.Format(ids.Listing, r.ListingID), VerifiedAt: utc(r.FinishedAt), Groups: map[Group]Status{}, Official: r.Items.Official, Notes: r.Items.Notes}
		if b.Notes == nil {
			b.Notes = []string{}
		}
		for g, gr := range r.Items.Groups {
			b.Groups[g] = gr.Status
		}
		if gr := r.Items.Groups[GroupMetering]; gr != nil {
			for _, c := range gr.Checks {
				if c.Metrics == nil {
					continue
				}
				switch c.Code {
				case CheckMeter: // 偏差已是扣除附加量后的口径
					if b.Metering == nil {
						b.Metering = map[string]any{}
					}
					b.Metering["in_deviation_ppm"], b.Metering["out_deviation_ppm"] = c.Metrics["in_deviation_ppm"], c.Metrics["out_deviation_ppm"]
				case CheckOverhead: // 本次实测的每次附加提示词 token（挂牌详情验真气泡用）
					if v, ok := c.Metrics["overhead_input_tokens"]; ok {
						if b.Metering == nil {
							b.Metering = map[string]any{}
						}
						b.Metering["overhead_tokens"] = v
						// 分布与「不固定」标记（验真气泡显示「每次约 min～max」）
						for _, k := range []string{"overhead_min", "overhead_median", "overhead_unstable"} {
							if x, ok := c.Metrics[k]; ok {
								b.Metering[k] = x
							}
						}
					}
				}
			}
		}
		out[r.ListingID] = b
	}
	return out, rows.Err()
}
