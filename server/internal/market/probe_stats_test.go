package market

import "testing"

func TestGateProbe(t *testing.T) {
	ok, ttft := int32(995000), int32(820)
	// 样本够：两个数都给
	got := gateProbe(&ok, 400, &ttft, 60, 50)
	if got.ProbeSuccessRate24hPPM == nil || *got.ProbeSuccessRate24hPPM != 995000 || got.ProbeTTFTP5024hMS == nil || got.ProbeN24h != 400 {
		t.Fatalf("样本充足应给出两个数：%+v", got)
	}
	// 探测总数不到下限：成功率不给
	if got := gateProbe(&ok, 30, &ttft, 25, 50); got.ProbeSuccessRate24hPPM != nil || got.ProbeTTFTP5024hMS == nil {
		t.Fatalf("总样本不足时不给成功率，流式样本够仍给首字延迟：%+v", got)
	}
	// 流式探测不到下限：首字延迟不给
	if got := gateProbe(&ok, 400, &ttft, probeTTFTMinSamples-1, 50); got.ProbeTTFTP5024hMS != nil || got.ProbeSuccessRate24hPPM == nil {
		t.Fatalf("流式样本不足时不给首字延迟：%+v", got)
	}
	if got := gateProbe(nil, 0, nil, 0, 50); got.ProbeSuccessRate24hPPM != nil || got.ProbeTTFTP5024hMS != nil {
		t.Fatalf("没有探测时全空：%+v", got)
	}
}

func TestToolQuality(t *testing.T) {
	if p, s := toolQuality(10, 0, 50, 995000); p != nil || s {
		t.Fatal("样本不足不给正确率")
	}
	if p, s := toolQuality(1000, 3, 50, 995000); p == nil || *p != 997000 || !s {
		t.Fatalf("99.7%% 应为稳定：%v %v", p, s)
	}
	if p, s := toolQuality(1000, 40, 50, 995000); p == nil || *p != 960000 || s {
		t.Fatalf("96%% 不算稳定：%v %v", p, s)
	}
}
