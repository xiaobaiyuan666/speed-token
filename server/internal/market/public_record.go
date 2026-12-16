package market

import "encoding/json"

// SellerRecord 只公开每日评定中可核对的汇总。单条报价的实测结果独立展示。
// 不直接返回评级依据，其中可能有人工调整理由、内部处置和待复核信息。
type SellerRecord struct {
	WindowDays int64           `json:"window_days"`
	Success    *RecordRate     `json:"success,omitempty"`
	Metering   *RecordRate     `json:"metering,omitempty"`
	Sampling   *RecordRate     `json:"sampling,omitempty"`
	Disputes   *RecordDisputes `json:"disputes,omitempty"`
}

type RecordRate struct {
	N   int64  `json:"n"`
	PPM *int64 `json:"ppm"`
}

type RecordDisputes struct {
	Decided int64  `json:"decided"`
	Upheld  *int64 `json:"upheld"`
}

// 直接使用当时评定的统计窗口、样本门槛与更正结果，规则变化不追算历史。
func publicRecord(raw []byte, minSamples int64) *SellerRecord {
	var g SellerGrade
	if len(raw) == 0 || json.Unmarshal(raw, &g) != nil || g.WindowDays <= 0 || g.WindowDays > 30 {
		return nil
	}
	result := &SellerRecord{WindowDays: g.WindowDays}
	var upheld *GradeCriterion
	var disputePPM *int64
	for i := range g.Criteria {
		c := &g.Criteria[i]
		if c.Excluded || c.SampleN < 0 {
			continue
		}
		rate := &RecordRate{N: c.SampleN}
		if !c.Insufficient && c.Value != nil && c.SampleN > 0 && *c.Value >= 0 && *c.Value <= 1_000_000 {
			rate.PPM = c.Value
		}
		switch c.Key {
		case CritSuccess:
			if rate.N < minSamples {
				rate.PPM = nil
			}
			result.Success = rate
		case CritMeter:
			if rate.N < minSamples {
				rate.PPM = nil
			}
			result.Metering = rate
		case CritSampling:
			result.Sampling = rate
		case CritDisputeRate:
			result.Disputes = &RecordDisputes{Decided: c.SampleN}
			disputePPM = rate.PPM
		case CritDisputeUpheld:
			upheld = c
		}
	}
	// 笔数项的观察规则无样本下限，公开结果还需满足比例项的样本要求。
	if d := result.Disputes; d != nil && upheld != nil && !upheld.Insufficient && upheld.Value != nil && d.Decided > 0 &&
		upheld.SampleN == d.Decided && *upheld.Value >= 0 && *upheld.Value <= d.Decided {
		if disputePPM != nil && *disputePPM == *ratioPPM(*upheld.Value, d.Decided) {
			d.Upheld = upheld.Value
		}
	}
	return result
}
