package token

import (
	"encoding/base64"
	"strings"
	"testing"
)

const pin = "sha256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func TestRoundTrip(t *testing.T) {
	tok, err := New("core", "west-1", pin, "https://play.example.com:7443")
	if err != nil {
		t.Fatal(err)
	}
	s := tok.Encode()
	if !strings.HasPrefix(s, Prefix) {
		t.Fatalf("token %q has no prefix", s)
	}
	got, err := Parse("  " + s + "\n")
	if err != nil || got != tok {
		t.Fatalf("Parse = %+v, %v", got, err)
	}
	if !SecretMatches(tok.Secret, SecretHash(tok.Secret)) || SecretMatches(tok.Secret+"x", SecretHash(tok.Secret)) {
		t.Fatal("SecretMatches is wrong")
	}
	again, _ := New("core", "west-1", pin, "")
	if again.ID == tok.ID || again.Secret == tok.Secret {
		t.Fatal("two tokens share an id or a secret")
	}
}

func TestParseRefusesDamagedTokens(t *testing.T) {
	good, _ := New("core", "west-1", pin, "")
	body := func(js string) string { return Prefix + base64.RawURLEncoding.EncodeToString([]byte(js)) }
	cases := map[string]string{
		"no prefix":      strings.TrimPrefix(good.Encode(), Prefix),
		"not base64":     Prefix + "!!!",
		"not json":       body("nope"),
		"unknown field":  body(`{"j":"core","r":"west-1","id":"` + good.ID + `","s":"` + good.Secret + `","pin":"` + pin + `","x":1}`),
		"bad region":     body(`{"j":"core","r":"West","id":"` + good.ID + `","s":"` + good.Secret + `","pin":"` + pin + `"}`),
		"short secret":   body(`{"j":"core","r":"west-1","id":"` + good.ID + `","s":"abc","pin":"` + pin + `"}`),
		"bad pin":        body(`{"j":"core","r":"west-1","id":"` + good.ID + `","s":"` + good.Secret + `","pin":"md5:x"}`),
		"http link":      body(`{"j":"core","r":"west-1","id":"` + good.ID + `","s":"` + good.Secret + `","pin":"` + pin + `","url":"http://play.example.com:7443"}`),
		"link with path": body(`{"j":"core","r":"west-1","id":"` + good.ID + `","s":"` + good.Secret + `","pin":"` + pin + `","url":"https://play.example.com/x"}`),
	}
	for name, s := range cases {
		if _, err := Parse(s); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
