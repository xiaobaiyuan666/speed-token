package bankfile

import "embed"

// samplesFS 是内置的样例文件（管理端「银行文件 › 文件格式」可下载，照着样例核对银行导出的列）。
//
//go:embed samples/*.csv
var samplesFS embed.FS
