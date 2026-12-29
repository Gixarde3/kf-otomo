package rules

import (
	"strings"
	"testing"
	"time"
)

// A document with no invites section means invitations on, no expiry, no cap, and the
// default redeem rate.
func TestInviteDefaultsAreNeutral(t *testing.T) {
	for name, r := range map[string]*Rules{"Defaults": Defaults(), "empty document": mustParse(t, `{}`)} {
		i := r.Invites
		if !i.Enabled || i.TTL() != 0 || i.MaxRedeems() != 0 || i.RedeemRate.Count != 20 || i.RedeemRate.Window() != time.Hour {
			t.Errorf("%s: invites = %+v, want enabled, no ttl, no cap, 20 an hour", name, i)
		}
	}
}

func TestParseInvitesMergesFieldByField(t *testing.T) {
	r := mustParse(t, `{"invites":{"ttl_seconds":86400,"max_redemptions":5}}`)
	i := r.Invites
	if !i.Enabled || i.TTL() != 24*time.Hour || i.MaxRedeems() != 5 || i.RedeemRate.Count != 20 {
		t.Errorf("invites = %+v, want ttl and cap from the document and the rest default", i)
	}
	r = mustParse(t, `{"invites":{"enabled":false,"redeem_rate":{"count":3,"window_seconds":60}}}`)
	i = r.Invites
	if i.Enabled || i.RedeemRate.Count != 3 || i.RedeemRate.Window() != time.Minute || i.TTL() != 0 {
		t.Errorf("invites = %+v", i)
	}
	// Only the field that is given changes inside redeem_rate too.
	r = mustParse(t, `{"invites":{"redeem_rate":{"count":5}}}`)
	if r.Invites.RedeemRate.Count != 5 || r.Invites.RedeemRate.Window() != time.Hour {
		t.Errorf("redeem_rate = %+v", r.Invites.RedeemRate)
	}
}

func TestParseRejectsBadInvitePolicy(t *testing.T) {
	for _, tt := range []struct{ doc, want string }{
		{`{"invites":{"ttl_seconds":0}}`, "invites.ttl_seconds"},
		{`{"invites":{"ttl_seconds":-5}}`, "invites.ttl_seconds"},
		{`{"invites":{"ttl_seconds":31536001}}`, "invites.ttl_seconds"},
		{`{"invites":{"ttl_seconds":"1h"}}`, "invites"},
		{`{"invites":{"ttl_seconds":1.5}}`, "invites"},
		{`{"invites":{"max_redemptions":0}}`, "invites.max_redemptions"},
		{`{"invites":{"redeem_rate":{"count":0,"window_seconds":60}}}`, "invites.redeem_rate.count"},
		{`{"invites":{"redeem_rate":{"count":1001,"window_seconds":60}}}`, "invites.redeem_rate.count"},
		{`{"invites":{"redeem_rate":{"count":5,"window_seconds":0}}}`, "invites.redeem_rate.window_seconds"},
		{`{"invites":{"redeem_rate":{"count":5,"window_seconds":86401}}}`, "invites.redeem_rate.window_seconds"},
		{`{"invites":{"enabled":"yes"}}`, "invites"},
		{`{"invites":{"colour":"red"}}`, "invites"},
		{`{"invites":{"redeem_rate":{"count":5,"per":60}}}`, "invites"},
	} {
		if _, err := Parse([]byte(tt.doc)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("Parse(%s) = %v, want an error mentioning %q", tt.doc, err, tt.want)
		}
	}
}

func mustParse(t *testing.T, doc string) *Rules {
	t.Helper()
	r, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse(%s): %v", doc, err)
	}
	return r
}
