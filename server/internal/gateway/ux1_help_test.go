package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"speedtoken/server/internal/platform/enum"
	"speedtoken/server/internal/platform/httpx"
	"speedtoken/server/internal/platform/ids"
)

type helpFields struct {
	Error struct {
		Message string `json:"message"`
		Help    string `json:"help"`
		HelpURL string `json:"help_url"`
	} `json:"error"`
}

func bodyHelp(t *testing.T, st style, e *apiErr) helpFields {
	t.Helper()
	var v helpFields
	if err := json.Unmarshal(errorBody(st, e, "req_1"), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// 错误体带完整地址 help_url（主站 + help），没配主站地址时不带；「API Key 无效」写常见原因。
func TestUX1HelpURL(t *testing.T) {
	t.Setenv("ST_PUBLIC_WEB_BASE", "")
	if v := bodyHelp(t, styleOpenAI, errKeyInvalid); v.Error.Help != "/buy/keys" || v.Error.HelpURL != "" {
		t.Fatalf("no web base: %+v", v)
	}
	t.Setenv("ST_PUBLIC_WEB_BASE", "https://www.example.com/")
	for _, st := range []style{styleOpenAI, styleAnthropic} {
		v := bodyHelp(t, st, errKeyInvalid)
		if v.Error.Help != "/buy/keys" || v.Error.HelpURL != "https://www.example.com/buy/keys" {
			t.Fatalf("style %d: %+v", st, v)
		}
		if !strings.Contains(v.Error.Message, "sk-st-") || !strings.Contains(v.Error.Message, "空格") || !strings.Contains(v.Error.Message, "重置") {
			t.Fatalf("invalid key reasons: %s", v.Error.Message)
		}
	}
	// 没有页面的错误码两个字段都不带
	if b := string(errorBody(styleOpenAI, newErr(httpx.CodeInvalidRequest, "x"), "r")); strings.Contains(b, "help") {
		t.Fatalf("invalid_request: %s", b)
	}
	if httpx.HelpURL("") != "" || httpx.HelpURL("buy/keys") != "" {
		t.Fatal("relative-only paths")
	}
	t.Setenv("ST_PUBLIC_WEB_BASE", "javascript:alert(1)")
	if httpx.HelpURL("/buy/keys") != "" {
		t.Fatal("non-http base must be ignored")
	}
}

// 「只用官方直连」报错按设置来源写文案与 help：账号级 → 路由配置；Key 级 → 编辑这把 Key；项目级 → 项目页；只有请求头 → 不带 help。
func TestUX1OfficialOnlyErrBySource(t *testing.T) {
	t.Setenv("ST_PUBLIC_WEB_BASE", "")
	acct := &caller{KeyID: 7, AcctRouteSource: enum.RouteOfficialOnly, KeyRouteSource: enum.RouteOfficialOnly}
	if acct.noOfficialErr() != errNoOfficial || acct.prefConflictErr() != errPrefConflict {
		t.Fatal("account level keeps the shared errors")
	}
	if v := bodyHelp(t, styleOpenAI, errNoOfficial); v.Error.Help != "/buy/routing?adv=1" {
		t.Fatalf("account help: %+v", v)
	}

	key := &caller{KeyID: 7, KeyRouteSource: enum.RouteOfficialOnly}
	want := "/buy/keys?edit=" + ids.Format(ids.APIKey, 7)
	for _, e := range []*apiErr{key.noOfficialErr(), key.prefConflictErr()} {
		v := bodyHelp(t, styleOpenAI, e)
		if v.Error.Help != want || !strings.Contains(v.Error.Message, "该 API Key") {
			t.Fatalf("key level: %+v", v)
		}
	}
	if key.noOfficialErr().Code != httpx.CodeNoOfficialListing || key.prefConflictErr().Code != httpx.CodeRoutePreferenceConflict {
		t.Fatal("codes unchanged")
	}

	proj := &caller{KeyID: 7, Project: &projectPolicy{Name: "P", OfficialOnly: true}}
	if v := bodyHelp(t, styleOpenAI, proj.noOfficialErr()); v.Error.Help != "/buy/projects" || !strings.Contains(v.Error.Message, "项目「P」") {
		t.Fatalf("project level: %+v", v)
	}

	hdr := &caller{KeyID: 7}
	for _, e := range []*apiErr{hdr.noOfficialErr(), hdr.prefConflictErr()} {
		b := string(errorBody(styleAnthropic, e, "r"))
		if strings.Contains(b, `"help"`) || !strings.Contains(b, "X-ST-Route") {
			t.Fatalf("header only: %s", b)
		}
	}
}
