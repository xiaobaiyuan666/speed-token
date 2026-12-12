package crypto

import (
	"errors"

	"github.com/prometheus/client_golang/prometheus"
)

// st_kms_decrypt_total{purpose,result}：每次解开数据密钥（UnwrapDEK，生产是一次云 KMS Decrypt）计一次，含被用途隔离拦下的。
// 在信封层统一计数，本地 KMS 与云 KMS 同一口径；proc 标签由装配层注册时加（prometheus.WrapRegistererWith），
// 云 KMS 适配器（alikms）的 Hooks.OnDecrypt 不要再接到同名指标上，否则重复计数。
var decryptTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "st_kms_decrypt_total",
	Help: "解开数据密钥的次数（按用途、结果 ok/denied/error）；突增说明有进程在批量解密。",
}, []string{"purpose", "result"})

// Collectors 返回本包的指标（注册时由装配层加 proc 常量标签）。
func Collectors() []prometheus.Collector { return []prometheus.Collector{decryptTotal} }

func purposeLabel(p Purpose) string {
	if p == purposeUnscoped {
		return "unscoped"
	}
	for _, k := range KnownPurposes {
		if p == k {
			return string(p)
		}
	}
	return "other"
}

func countDecrypt(p Purpose, err error) {
	result := "ok"
	switch {
	case errors.Is(err, ErrDecryptNotPermitted):
		result = "denied"
	case err != nil:
		result = "error"
	}
	decryptTotal.WithLabelValues(purposeLabel(p), result).Inc()
}
