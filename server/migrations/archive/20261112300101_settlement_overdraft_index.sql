-- settlement：超支暂挂（overdraft，enum.HoldOverdraft = 8）的解除与 90 天处理（02 8.6）。
-- settlement.overdraft 每分钟按买家找带 overdraft 暂挂、未全额冲正的成交明细；部分索引让这一步不扫全表。
CREATE INDEX IF NOT EXISTS settlement_entries_overdraft_idx ON settlement_entries (buyer_id, id)
  WHERE (hold_flags & 8) <> 0 AND type = 1;
