package settlement

import (
	"net/http"
	"strings"
	"time"

	"speedtoken/server/internal/file"
	"speedtoken/server/internal/platform/approval"
	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
	"speedtoken/server/internal/wallet"
)

// 认定程序的处理函数（路由在 module.go）。业务在 cases.go。

func caseFilterOf(r *http.Request, admin bool) (CaseFilter, error) {
	var f CaseFilter
	q := r.URL.Query()
	var err error
	if f.Status, err = parseEnumParam(r, "status", enum.ParseCaseStatus); err != nil {
		return f, err
	}
	if admin {
		f.Queue = strings.TrimSpace(q.Get("queue"))
		if f.SellerID, err = ParseOptionalID(r, "seller_id", ids.User); err != nil {
			return f, err
		}
	}
	if f.ListingID, err = ParseOptionalID(r, "listing_id", ids.Listing); err != nil {
		return f, err
	}
	f.Active = q.Get("active") == "1" || q.Get("active") == "true"
	return f, nil
}

// GET /api/admin/cases?status=&queue=conclude|review&listing_id=&seller_id=&active=1&page=&page_size=
func (s *Service) handleAdminCases(w http.ResponseWriter, r *http.Request) error {
	f, err := caseFilterOf(r, true)
	if err != nil {
		return err
	}
	// 单管理员模式下自己出的结论也由自己复核，不排除
	if f.Queue == "review" && !approval.SingleAdmin(r.Context(), s.DB) {
		if staff, err := StaffOf(r); err == nil {
			f.NotConcludedBy = staff.ID
		}
	}
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	items, total, err := s.AdminCases(r.Context(), f, p)
	if err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, p))
	return nil
}

// GET /api/admin/cases/{id}
func (s *Service) handleAdminCase(w http.ResponseWriter, r *http.Request) error {
	staff, err := StaffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.SellerCase)
	if err != nil {
		return err
	}
	out, err := s.AdminCase(r.Context(), staff, id)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

type openCaseBody struct {
	ListingID  string         `json:"listing_id"`
	Kind       string         `json:"kind"`
	PeriodFrom time.Time      `json:"period_from"`
	PeriodTo   time.Time      `json:"period_to"`
	Summary    string         `json:"summary"`
	Evidence   *EvidenceInput `json:"evidence"`
}

// POST /api/admin/cases：立案（草稿），随即给涉事明细加 investigation 暂挂。
func (s *Service) handleOpenCase(w http.ResponseWriter, r *http.Request) error {
	staff, err := StaffOf(r)
	if err != nil {
		return err
	}
	var b openCaseBody
	if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
		return err
	}
	lid, err := ids.Parse(ids.Listing, strings.TrimSpace(b.ListingID))
	if err != nil {
		return httpx.BadRequest("listing_id 格式不对")
	}
	kind, err := enum.ParseCaseKind(b.Kind)
	if err != nil {
		return httpx.BadRequest("kind 取 adulteration、metering、duplicate_id、tampering、address、source_breach、other")
	}
	if b.PeriodFrom.IsZero() || b.PeriodTo.IsZero() {
		return httpx.BadRequest("period_from、period_to 必填（RFC3339）")
	}
	out, err := s.OpenCase(r.Context(), staff, OpenCaseInput{ListingID: lid, Kind: kind, PeriodFrom: b.PeriodFrom, PeriodTo: b.PeriodTo,
		Summary: b.Summary, Evidence: b.Evidence})
	if err != nil {
		return mapErr(err)
	}
	httpx.WriteJSON(w, http.StatusCreated, out)
	return nil
}

type evidenceBody struct {
	EvidenceInput
	Summary *string `json:"summary"`
}

// PUT /api/admin/cases/{id}/evidence：草稿期整包替换证据包。
func (s *Service) handleCaseEvidence(w http.ResponseWriter, r *http.Request) error {
	staff, err := StaffOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.SellerCase)
	if err != nil {
		return err
	}
	var b evidenceBody
	if err := httpx.ReadJSON(w, r, &b, 4<<20); err != nil {
		return err
	}
	out, err := s.UpdateEvidence(r.Context(), staff, id, b.EvidenceInput, b.Summary)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

type caseActionBody struct {
	// cancel
	Reason string `json:"reason"`
	// retest
	Result      string     `json:"result"`
	Note        string     `json:"note"`
	FileKeys    []string   `json:"file_keys"`
	PerformedAt *time.Time `json:"performed_at"`
	// conclude
	Basis      string     `json:"basis"`
	PeriodFrom *time.Time `json:"period_from"`
	PeriodTo   *time.Time `json:"period_to"`
	// review
	Decision string `json:"decision"`
}

// POST /api/admin/cases/{id}/disclose、/cancel、/retest、/conclude、/review
func (s *Service) handleCaseAction(act string) http.Handler {
	return httpx.Handle(func(w http.ResponseWriter, r *http.Request) error {
		staff, err := StaffOf(r)
		if err != nil {
			return err
		}
		id, err := httpx.PathID(r, "id", ids.SellerCase)
		if err != nil {
			return err
		}
		var b caseActionBody
		if r.ContentLength != 0 {
			if err := httpx.ReadJSON(w, r, &b, 0); err != nil {
				return err
			}
		}
		ctx := r.Context()
		var out *CaseDTO
		switch act {
		case "disclose":
			out, err = s.DiscloseCase(ctx, staff, id)
		case "cancel":
			out, err = s.CancelCase(ctx, staff, id, b.Reason)
		case "retest":
			out, err = s.RegisterRetest(ctx, staff, id, RetestInput{Result: strings.TrimSpace(b.Result), Note: b.Note, FileKeys: b.FileKeys, PerformedAt: b.PerformedAt})
		case "conclude":
			res, perr := enum.ParseCaseResult(b.Result)
			if perr != nil {
				return httpx.BadRequest("result 取 upheld（成立）或 dismissed（不成立）")
			}
			out, err = s.ConcludeCase(ctx, staff, id, ConcludeInput{Result: res, Basis: b.Basis, PeriodFrom: b.PeriodFrom, PeriodTo: b.PeriodTo})
		case "review":
			var rr *CaseReviewResult
			rr, err = s.ReviewCase(ctx, staff, id, Decision{Decision: strings.TrimSpace(b.Decision), Note: b.Note})
			if err == nil {
				wallet.NotifyChanged(ctx, s.Redis, rr.Buyers...) // 冲正退回买家：提交后让钱包缓存失效
				out = rr.Case
			}
		}
		if err != nil {
			return mapErr(err)
		}
		httpx.OK(w, out)
		return nil
	})
}

// GET /api/console/sell/cases?status=&listing_id=&active=1
func (s *Service) handleSellerCases(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	f, err := caseFilterOf(r, false)
	if err != nil {
		return err
	}
	p, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	items, total, err := s.SellerCases(r.Context(), uid, f, p)
	if err != nil {
		return err
	}
	httpx.OK(w, httpx.NewList(items, total, p))
	return nil
}

// GET /api/console/sell/cases/{id}
func (s *Service) handleSellerCase(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.SellerCase)
	if err != nil {
		return err
	}
	out, err := s.SellerCase(r.Context(), uid, id)
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

type appealBody struct {
	Text          string   `json:"text"`
	FileKeys      []string `json:"file_keys"`
	RequestRetest bool     `json:"request_retest"`
}

// POST /api/console/sell/cases/{id}/appeal
func (s *Service) handleSellerAppeal(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.SellerCase)
	if err != nil {
		return err
	}
	var b appealBody
	if err := httpx.ReadJSON(w, r, &b, 64<<10); err != nil {
		return err
	}
	out, err := s.AppealCase(r.Context(), uid, id, AppealInput{Text: b.Text, FileKeys: b.FileKeys, RequestRetest: b.RequestRetest})
	if err != nil {
		return err
	}
	httpx.OK(w, out)
	return nil
}

// GET /api/console/sell/cases/{id}/files/{fid}：卖家查看证据包、复测附件（运营上传的文件，经本接口鉴权）。
func (s *Service) handleSellerCaseFile(w http.ResponseWriter, r *http.Request) error {
	uid, err := userOf(r)
	if err != nil {
		return err
	}
	id, err := httpx.PathID(r, "id", ids.SellerCase)
	if err != nil {
		return err
	}
	fid, err := httpx.PathID(r, "fid", ids.File)
	if err != nil {
		return err
	}
	f, err := s.sellerCaseFile(r.Context(), uid, id, fid)
	if err != nil {
		return err
	}
	if s.Storage == nil {
		return httpx.E(httpx.CodeUnavailable, "文件存储未配置")
	}
	return file.Serve(w, r, s.Storage, f)
}
