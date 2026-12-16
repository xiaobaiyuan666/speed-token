package gateway

import "speedtoken/server/internal/platform/enum"

// checkLiveListings 每次真正转发前用一次查询复核可用性。暂停事务提交后，
// 路由快照和引擎里的部署都可能尚未更新，不能只核对快照里的首选挂牌。
func (x *exchange) checkLiveListings(p *plan) *apiErr {
	const query = `
		SELECT l.id, l.status = $1 AND l.engine_state = $2 AND NOT EXISTS (
			SELECT 1 FROM gateway_blocklist b
			WHERE b.scope = $3 AND b.scope_id = l.id AND b.lifted_at IS NULL)
		FROM listings l
		WHERE l.model_code = $4 AND l.engine_state <> $5`
	args := []any{enum.ListingListed, enum.EngineActive, enum.BlockListing, x.model.Code, enum.EngineNotSynced}
	sql := query
	if !p.group {
		ids := make([]int64, 0, len(p.prices))
		for _, l := range p.prices {
			if !p.tried[l.ID] {
				ids = append(ids, l.ID)
			}
		}
		sql += " AND l.id = ANY($6::bigint[])"
		args = append(args, ids)
	}
	rows, err := x.g.db.Query(x.ctx, sql, args...)
	if err != nil {
		return errUnavailable
	}
	defer rows.Close()
	live := make(map[int64]bool, len(p.prices))
	for rows.Next() {
		var id int64
		var ok bool
		if err := rows.Scan(&id, &ok); err != nil {
			return errUnavailable
		}
		live[id] = ok
	}
	if rows.Err() != nil {
		return errUnavailable
	}
	if p.pinned != nil {
		if !live[p.pinned.ID] {
			return errListingBlocked
		}
		return nil
	}

	// 暂停即使已同步到引擎，其他副本也可能还未刷新。组内混入暂停、
	// 同步失败或快照外的部署时，改用挂牌 ID 定向。
	// 保留原先的偏好、顺序、权重和预算，绝不放宽候选范围。
	remaining := 0
	for _, l := range p.cands {
		if !live[l.ID] {
			p.tried[l.ID] = true
		} else if !p.tried[l.ID] {
			remaining++
		}
	}
	if remaining == 0 {
		return errAllBlocked
	}
	if remaining != len(p.cands) || remaining != len(live) {
		p.group, p.restricted = false, true
	}
	if remaining != len(p.cands) {
		// 路由份额也只应计算当次可选的挂牌。前一次尝试可能正在异步记录，不能原地改切片。
		kept := make([]*Listing, 0, remaining)
		for _, l := range p.cands {
			if !p.tried[l.ID] {
				kept = append(kept, l)
			}
		}
		p.cands = kept
	}
	return nil
}

// 只有定向转发才知道哪些挂牌已试过。保留自定义路由的范围，禁止把
// 引擎组级错误当作某一挂牌失败，也不替指定挂牌的买家擅自换线。
func (p *plan) canReplan() bool {
	return p.pinned == nil && !p.group && len(p.tried) > 0 && (p.deferred || p.custom && p.fallbackSmart)
}

// 重选时先排除已尝试或实时不可用的所有挂牌，再应用完整的协议、价格、
// 卖家、能力和长度约束。新方案仍需重新验资并在转发前复核状态。
func (x *exchange) remainingPlan(p *plan) (*plan, *apiErr) {
	var next *plan
	var err *apiErr
	if p.custom {
		next, err = x.defaultPlan(p.tried)
	} else {
		next, err = x.smartPlanEx(p.tried)
	}
	if err != nil {
		return nil, err
	}
	next.tried = p.tried
	return next, nil
}
