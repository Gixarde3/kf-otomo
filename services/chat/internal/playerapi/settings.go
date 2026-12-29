package playerapi

import (
	"context"
	"net/http"

	"github.com/otomo-live/otomo/services/chat/internal/api"
	"github.com/otomo-live/otomo/services/chat/internal/chat"
)

// The player's chat settings (design/45-ai-features.md §7).
//
//	GET /api/player/chat/v1/settings   {"translate_messages": true|false|null}
//	PUT /api/player/chat/v1/settings   {"translate_messages": true|false}
//
// translate_messages is the player's consent to their own messages being sent to a translation
// model: null until they choose. What they read is unaffected; a game shows or hides translations
// on its own side.
const (
	SettingsGetPattern = "GET " + Prefix + "/settings"
	SettingsPutPattern = "PUT " + Prefix + "/settings"
)

// Settings is where the choice is kept (*store.Store implements it).
type Settings interface {
	TranslationConsent(ctx context.Context, playerID string) (*bool, error)
	SetTranslationConsent(ctx context.Context, playerID string, on bool) error
}

type settingsBody struct {
	TranslateMessages *bool `json:"translate_messages"`
}

func (a *API) getSettings(w http.ResponseWriter, r *http.Request, player string) {
	if a.Settings == nil {
		api.WriteJSON(w, http.StatusOK, settingsBody{})
		return
	}
	c, err := a.Settings.TranslationConsent(r.Context(), player)
	if err != nil {
		api.WriteInternal(w, r)
		return
	}
	api.WriteJSON(w, http.StatusOK, settingsBody{TranslateMessages: c})
}

func (a *API) putSettings(w http.ResponseWriter, r *http.Request, player string) {
	var body settingsBody
	if err := api.Decode(r, &body); err != nil || body.TranslateMessages == nil {
		api.WriteError(w, r, http.StatusBadRequest, chat.CodeInvalidRequest, `the body is {"translate_messages": true|false}`)
		return
	}
	if a.Settings == nil {
		api.WriteError(w, r, http.StatusServiceUnavailable, "unavailable", "settings cannot be saved right now")
		return
	}
	if err := a.Settings.SetTranslationConsent(r.Context(), player, *body.TranslateMessages); err != nil {
		api.WriteInternal(w, r)
		return
	}
	api.WriteJSON(w, http.StatusOK, body)
}
