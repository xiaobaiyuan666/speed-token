package asset

// SetTestResolver 替换 DNS 解析（测试用）。
func SetTestResolver(r Resolver) { testResolver = r }

// SetDevHosts 替换开发白名单（测试用）。
func SetDevHosts(m map[string]string) { devHostsOverride = m }

// SetDevProxyHosts 替换开发假代理白名单（测试用）。
func SetDevProxyHosts(m map[string]bool) { devProxyHostsOverride = m }

// BuildSpecForTest 暴露 deployment 组装（测试 api_base 在直连与 egress 反代之间切换）。
var BuildSpecForTest = buildSpec
