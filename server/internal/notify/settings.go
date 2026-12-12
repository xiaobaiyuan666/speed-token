package notify

import (
	"context"
	"encoding/json"
	"net/http"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/httpx"
)

// 通知设置（notify_settings.settings JSONB：{"<事件码>": {"email": bool, "sms": bool}}）。
// 附 A「站内信必发，邮件可选」：site 恒为 true，不可关闭；email 可开关（只对 emailKinds 生效并真实发送）；
// sms 只给前端留位，当前没有短信通知渠道，恒为 false（传 true 返回 400）。

type channelPref struct {
	Email bool `json:"email"`
	SMS   bool `json:"sms"`
}

type settingItem struct {
	Event    string   `json:"event"`
	Label    string   `json:"label"`
	Category Category `json:"category"`
	Site     bool     `json:"site"`
	Email    bool     `json:"email"`
	SMS      bool     `json:"sms"`
	// SiteLocked 表示站内信不可关闭（附 A：站内信必发）。
	SiteLocked bool `json:"site_locked"`
	// SMSAvailable 表示有短信通知渠道（当前恒为 false）。
	SMSAvailable bool `json:"sms_available"`
	// EmailAvailable 表示该事件发邮件（余额预警、Key 额度、在用挂牌涨价或下架、对账单待确认）；为 false 时 email 恒为 false。
	EmailAvailable bool `json:"email_available"`
}

type settingsDTO struct {
	Items []settingItem `json:"items"`
}

// EmailEnabled 返回用户是否为某事件打开了邮件通知（邮件渠道接入后由发送方调用）。
func EmailEnabled(ctx context.Context, q db.Querier, userID int64, k Kind) (bool, error) {
	prefs, err := loadPrefs(ctx, q, userID)
	if err != nil {
		return false, err
	}
	return prefs[k.Code()].Email, nil
}

func loadPrefs(ctx context.Context, q db.Querier, userID int64) (map[string]channelPref, error) {
	var raw []byte
	err := q.QueryRow(ctx, `SELECT settings FROM notify_settings WHERE user_id = $1`, userID).Scan(&raw)
	prefs := map[string]channelPref{}
	if db.IsNoRows(err) {
		return prefs, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &prefs); err != nil {
		// 旧格式或被手工改坏：按默认值处理，不让页面打不开
		return map[string]channelPref{}, nil
	}
	return prefs, nil
}

func buildSettings(prefs map[string]channelPref) settingsDTO {
	ks := KindsOf("")
	items := make([]settingItem, 0, len(ks))
	for _, k := range ks {
		if k == KindAnnouncementPush || k == KindSystemNotice {
			continue // 不是用户可订阅的业务事件
		}
		p := prefs[k.Code()]
		items = append(items, settingItem{Event: k.Code(), Label: k.Label(), Category: k.Category(),
			Site: true, SiteLocked: true, Email: p.Email && k.EmailAvailable(), SMS: false, SMSAvailable: false, EmailAvailable: k.EmailAvailable()})
	}
	return settingsDTO{Items: items}
}

func (h *handlers) getSettings(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	prefs, err := loadPrefs(r.Context(), h.d.DB, uid)
	if err != nil {
		return err
	}
	httpx.OK(w, buildSettings(prefs))
	return nil
}

type putSettingsReq struct {
	Items []struct {
		Event string `json:"event"`
		Label string `json:"label,omitempty"` // 前端回传的展示字段，忽略
		Site  *bool  `json:"site,omitempty"`
		Email bool   `json:"email"`
		SMS   bool   `json:"sms"`
		// 前端可能原样回传的只读字段，忽略
		Category       string `json:"category,omitempty"`
		SiteLocked     bool   `json:"site_locked,omitempty"`
		SMSAvailable   bool   `json:"sms_available,omitempty"`
		EmailAvailable bool   `json:"email_available,omitempty"`
	} `json:"items"`
}

// PUT /api/console/account/notify-settings：只改请求里出现的事件，其余保持原值。
func (h *handlers) putSettings(w http.ResponseWriter, r *http.Request) error {
	uid, err := currentUser(r)
	if err != nil {
		return err
	}
	var req putSettingsReq
	if err := httpx.ReadJSON(w, r, &req, 0); err != nil {
		return err
	}
	if len(req.Items) > 200 {
		return httpx.BadRequest("items 过多")
	}
	ctx := r.Context()
	prefs, err := loadPrefs(ctx, h.d.DB, uid)
	if err != nil {
		return err
	}
	for _, it := range req.Items {
		k, err := ParseKind(it.Event)
		if err != nil || k == KindAnnouncementPush || k == KindSystemNotice {
			return httpx.BadRequest("未知的通知事件：" + it.Event)
		}
		if it.Site != nil && !*it.Site {
			return httpx.BadRequest("站内信不能关闭")
		}
		if it.SMS {
			return httpx.BadRequest("暂不支持短信通知")
		}
		// 没有邮件渠道的事件按关闭存，不报错（前端「邮件全开」可能把它们一并带上）
		prefs[k.Code()] = channelPref{Email: it.Email && k.EmailAvailable()}
	}
	b, err := json.Marshal(prefs)
	if err != nil {
		return err
	}
	if _, err := h.d.DB.Exec(ctx, `INSERT INTO notify_settings (user_id, settings, updated_at) VALUES ($1, $2, $3)
		ON CONFLICT (user_id) DO UPDATE SET settings = EXCLUDED.settings, updated_at = EXCLUDED.updated_at`, uid, b, h.now()); err != nil {
		return err
	}
	httpx.OK(w, buildSettings(prefs))
	return nil
}
