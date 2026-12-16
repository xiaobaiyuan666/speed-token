package notify

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/jackc/pgx/v5"

	"speedtoken/server/internal/platform/db"
	"speedtoken/server/internal/platform/httpx"
)

// 通知设置（notify_settings.settings JSONB：{"<事件码>": {"email": bool, "sms": bool}}）。
// 附 A「站内信必发，邮件可选」：site 恒为 true，不可关闭；email 可开关（只对 emailKinds 生效并真实发送）；
// 短信按业务事件单独订阅，必须先配置对应通知模板。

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
	// SMSAvailable 表示后台已配置该事件的短信通知模板。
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
	if err := json.Unmarshal(raw, &prefs); err != nil || prefs == nil {
		// 旧格式或被手工改坏：按默认值处理，不让页面打不开
		return map[string]channelPref{}, nil
	}
	return prefs, nil
}

// 公告、系统通知无订阅渠道。自选与求购提醒由业务入口管理，不列为必发事件。
func hasChannelSettings(k Kind) bool {
	switch k {
	case KindAnnouncementPush, KindSystemNotice, KindWatchSupply, KindWatchPriceDrop, KindDemandOffer, KindDemandReady:
		return false
	}
	return true
}

func buildSettings(prefs map[string]channelPref, channel smsChannel) settingsDTO {
	ks := KindsOf("")
	items := make([]settingItem, 0, len(ks))
	for _, k := range ks {
		if !hasChannelSettings(k) {
			continue
		}
		p := prefs[k.Code()]
		items = append(items, settingItem{Event: k.Code(), Label: k.Label(), Category: k.Category(),
			Site: true, SiteLocked: true, Email: p.Email && k.EmailAvailable(), SMS: p.SMS && smsKinds[k] != "", SMSAvailable: channel.available(k), EmailAvailable: k.EmailAvailable()})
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
	httpx.OK(w, buildSettings(prefs, smsFromChannels(r.Context(), h.d)))
	return nil
}

type putSettingsReq struct {
	Items []struct {
		Event string `json:"event"`
		Label string `json:"label,omitempty"` // 前端回传的展示字段，忽略
		Site  *bool  `json:"site,omitempty"`
		Email *bool  `json:"email"`
		SMS   *bool  `json:"sms"`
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
	channel := smsFromChannels(ctx, h.d)
	var prefs map[string]channelPref
	// 同一用户首次保存也要串行，避免两个页面分别修改邮件和短信时覆盖退订操作。
	err = db.InTx(ctx, h.d.DB, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT id FROM users WHERE id=$1 FOR UPDATE`, uid); err != nil {
			return err
		}
		var err error
		prefs, err = loadPrefs(ctx, tx, uid)
		if err != nil {
			return err
		}
		for _, it := range req.Items {
			k, err := ParseKind(it.Event)
			if err != nil || !hasChannelSettings(k) {
				return httpx.BadRequest("未知的通知事件：" + it.Event)
			}
			if it.Site != nil && !*it.Site {
				return httpx.BadRequest("站内信不能关闭")
			}
			p := prefs[k.Code()]
			if it.SMS != nil {
				if *it.SMS && !channel.available(k) {
					return httpx.BadRequest("该事件暂未开通短信通知")
				}
				p.SMS = *it.SMS
			}
			if it.Email != nil {
				p.Email = *it.Email && k.EmailAvailable()
			}
			prefs[k.Code()] = p
		}
		b, err := json.Marshal(prefs)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO notify_settings (user_id, settings, updated_at) VALUES ($1, $2, $3)
        ON CONFLICT (user_id) DO UPDATE SET settings = EXCLUDED.settings, updated_at = EXCLUDED.updated_at`, uid, b, h.now())
		return err
	})
	if err != nil {
		return err
	}
	httpx.OK(w, buildSettings(prefs, channel))
	return nil
}
