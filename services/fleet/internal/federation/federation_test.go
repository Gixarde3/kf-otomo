package federation

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/pki"
	"github.com/otomo-live/otomo/services/fleet/internal/store"
	"github.com/otomo-live/otomo/services/fleet/internal/token"
)

type rig struct {
	console *Console
	st      *store.MemFederation
	link    *httptest.Server
}

func newRig(t *testing.T) *rig {
	t.Helper()
	ca, err := pki.NewEphemeralCA("otomo fleet CA home", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	st := store.NewMemFederation()
	c := &Console{Store: st, CA: ca, Jurisdiction: "home", Dir: t.TempDir()}
	srvCert, err := ca.IssueServer([]string{"127.0.0.1"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	link := httptest.NewUnstartedServer(WithEnroll(c, http.NotFoundHandler()))
	link.TLS = &tls.Config{Certificates: []tls.Certificate{srvCert}, MinVersion: tls.VersionTLS13, ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: ca.Pool()}
	link.StartTLS()
	t.Cleanup(link.Close)
	return &rig{console: c, st: st, link: link}
}

func (r *rig) mint(t *testing.T, member string) token.Token {
	t.Helper()
	ctx := context.Background()
	if _, err := r.st.GetMember(ctx, member); err != nil {
		if err := r.st.CreateMember(ctx, store.Member{ID: member, URL: "https://203.0.113.20:7444", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	tok, err := token.New("home", member, r.console.CA.Pin(), r.link.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.st.CreateMemberToken(ctx, store.MemberToken{ID: tok.ID, Member: member, SecretHash: token.SecretHash(tok.Secret), CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestAMemberEnrolsAndTheConsoleDirectoryNamesIt(t *testing.T) {
	r := newRig(t)
	tok := r.mint(t, "south")
	dir := t.TempDir()
	doc, err := Federate(context.Background(), FederateConfig{Token: tok.EncodeFederation(), Member: "south", Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if doc.Console != "home" || doc.Member != "south" || doc.ClientURI != pki.ConsoleURI("home") {
		t.Fatalf("console.json = %+v", doc)
	}
	for _, f := range []string{ServerKeyFile, ServerCertFile, ConsoleCAFile, ConsoleFile} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	if _, err := tls.LoadX509KeyPair(filepath.Join(dir, ServerCertFile), filepath.Join(dir, ServerKeyFile)); err != nil {
		t.Fatalf("the member's listener key pair: %v", err)
	}

	// The token is spent.
	if _, err := Federate(context.Background(), FederateConfig{Token: tok.EncodeFederation(), Dir: t.TempDir()}); err == nil || !strings.Contains(err.Error(), "invalid_token") {
		t.Fatalf("a second use = %v", err)
	}

	if err := r.console.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	var members MembersDoc
	raw, _ := os.ReadFile(filepath.Join(r.console.Dir, MembersFile))
	if err := json.Unmarshal(raw, &members); err != nil {
		t.Fatal(err)
	}
	certs, _ := pki.ParseCertificates(mustRead(t, filepath.Join(dir, ServerCertFile)))
	if members.Console != "home" || len(members.Members) != 1 || len(members.Members[0].Serials) != 1 || members.Members[0].Serials[0] != pki.SerialHex(certs[0]) {
		t.Fatalf("members.json = %s", raw)
	}

	// The console's client certificate is a console certificate of this jurisdiction, and a member
	// trusts it through the bundle it was given.
	cc, _ := pki.ParseCertificates(mustRead(t, filepath.Join(r.console.Dir, ClientCertFile)))
	if j, err := pki.ConsoleOf(cc[0]); err != nil || j != "home" {
		t.Fatalf("console certificate: %q, %v", j, err)
	}

	// Removing the member empties its entry at the next sync.
	if err := r.st.RemoveMember(context.Background(), "south", "ops", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := r.console.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(filepath.Join(r.console.Dir, MembersFile))
	if strings.Contains(string(raw), `"south"`) {
		t.Fatalf("a removed member is still in members.json: %s", raw)
	}
}

func TestTheTokenIsNotSentToAConsoleWithAnotherCA(t *testing.T) {
	r := newRig(t)
	tok := r.mint(t, "south")
	other, _ := pki.NewEphemeralCA("elsewhere", time.Now())
	tok.Pin = other.Pin()
	_, err := Federate(context.Background(), FederateConfig{Token: tok.EncodeFederation(), Dir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "pin") {
		t.Fatalf("a wrong pin = %v", err)
	}
	// Not spent: the right token still works.
	tok.Pin = r.console.CA.Pin()
	if _, err := Federate(context.Background(), FederateConfig{Token: tok.EncodeFederation(), Dir: t.TempDir()}); err != nil {
		t.Fatalf("the token was spent by the refused attempt: %v", err)
	}
}

func TestARegionTokenDoesNotEnrolAMember(t *testing.T) {
	r := newRig(t)
	tok := r.mint(t, "south")
	if _, err := Federate(context.Background(), FederateConfig{Token: tok.Encode(), Dir: t.TempDir()}); err == nil {
		t.Fatal("a region-format token was accepted by federate")
	}
	_, code, err := r.console.Enroll(context.Background(), EnrollRequest{Token: tok.Encode(), CSR: "x"})
	if err == nil || code != "invalid_token" {
		t.Fatalf("the link accepted a region-format token: %s %v", code, err)
	}
}

func TestATokenForAnotherMemberIsRefusedLocally(t *testing.T) {
	r := newRig(t)
	tok := r.mint(t, "south")
	if _, err := Federate(context.Background(), FederateConfig{Token: tok.EncodeFederation(), Member: "north", Dir: t.TempDir()}); err == nil {
		t.Fatal("a token for another member was used")
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
