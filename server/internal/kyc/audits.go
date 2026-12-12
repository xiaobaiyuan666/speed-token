package kyc

// 实名事后抽查。取消：不再新增抽查，也不再有抽查待办与「抽查」页签；kyc_audits 只留历史，
// 在实名详情里只读显示。迁移把当时未处理的抽查记为 4（取消，未检查）。

// ExpireAuditRevoked 是抽查撤销导致的失效原因（前的历史记录）。
const ExpireAuditRevoked = "audit_revoked"

func auditReasonCode(r int16) string {
	if r == AuditOperator {
		return ManualOperatorNotLegal
	}
	return "auto"
}

// auditResultCode：1 ok 无问题；2 revoked 已撤销实名；3 nothing_to_revoke 有问题，但记录早已失效、也没有凭它生效的实名；
// 4 cancelled 取消抽查时尚未处理（未检查）。
func auditResultCode(r int16) string {
	switch r {
	case 2:
		return "revoked"
	case 3:
		return "nothing_to_revoke"
	case 4:
		return "cancelled"
	}
	return "ok"
}
