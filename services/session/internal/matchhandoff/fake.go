package matchhandoff

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Fake is an in-memory transport that implements Module, Gate and Issuer, so a test can
// run a match through the whole contract with no network and no game. It stands in for the
// Allocator's credential minting (Mint, Issue) and for the transport and game server that
// admit clients (Place, Admit). It is also the worked example the contract promises: a
// fifth of the code a real adapter needs to get right, and none of it knows what a game is.
//
// Its credentials are an HMAC over a small payload, not a JWT: the point is that they are
// opaque, signed, expiring and single-use, which is what the contract requires of any
// credential. It is for tests and examples and must not be used to guard anything real.
type Fake struct {
	opt    FakeOptions
	secret []byte

	mu      sync.Mutex
	matches map[string]*fakeMatch
	rooms   int
}

// FakeOptions configures a Fake. The zero value is a transport named "fake" with room for
// 8 matches that holds a placement for 60 s and reads the real clock.
type FakeOptions struct {
	Name     string
	Region   string
	Slots    int           // matches it can hold at once; 0 means 8, negative means none
	HoldFor  time.Duration // how long a placement waits for players; 0 means 60 s
	Now      func() time.Time
	Reporter Reporter // told of joins and ends; nil tells nobody
}

type fakeMatch struct {
	req       PlaceRequest
	placement Placement
	state     State
	used      map[string]bool // credential ids already used to join
	revoked   map[string]bool
	joined    []string
	endReason string
}

// NewFake returns a Fake with a fresh signing secret.
func NewFake(opt FakeOptions) *Fake {
	if opt.Name == "" {
		opt.Name = "fake"
	}
	if opt.Slots == 0 {
		opt.Slots = 8
	}
	if opt.HoldFor == 0 {
		opt.HoldFor = 60 * time.Second
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		panic(fmt.Sprintf("handoff: no randomness for the fake transport: %v", err))
	}
	return &Fake{opt: opt, secret: secret, matches: map[string]*fakeMatch{}}
}

// Capabilities: the fake does everything.
func (f *Fake) Capabilities() []Capability {
	return []Capability{CapJoinReports, CapEndReports, CapRevoke, CapRegions}
}

// Mint makes a credential for a player of a match, valid for ttl. It plays the Allocator,
// which is the only thing that mints credentials in the contract.
func (f *Fake) Mint(matchID, playerID string, ttl time.Duration) Credential {
	jti := make([]byte, 8)
	if _, err := rand.Read(jti); err != nil {
		panic(fmt.Sprintf("handoff: no randomness for a fake credential: %v", err))
	}
	exp := f.opt.Now().Add(ttl)
	payload, _ := json.Marshal(fakeClaim{Match: matchID, Player: playerID, ID: hex.EncodeToString(jti), Exp: exp.Unix()})
	body := base64.RawURLEncoding.EncodeToString(payload)
	return Credential{Kind: CredentialPlacementClaim, Value: body + "." + f.sign(body), ExpiresAt: exp}
}

type fakeClaim struct {
	Match  string `json:"m"`
	Player string `json:"p"`
	ID     string `json:"j"`
	Exp    int64  `json:"e"`
}

func (f *Fake) sign(body string) string {
	mac := hmac.New(sha256.New, f.secret)
	mac.Write([]byte(body))
	return hex.EncodeToString(mac.Sum(nil))
}

// parse checks the signature and shape of a credential value and returns its claim.
func (f *Fake) parse(value string) (fakeClaim, error) {
	body, sig, ok := strings.Cut(value, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(f.sign(body))) {
		return fakeClaim{}, newError(CodeClaimInvalid, "the credential's signature does not verify")
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return fakeClaim{}, newError(CodeClaimInvalid, "the credential is malformed")
	}
	var c fakeClaim
	if err := json.Unmarshal(raw, &c); err != nil || c.Match == "" || c.Player == "" || c.ID == "" {
		return fakeClaim{}, newError(CodeClaimInvalid, "the credential is malformed")
	}
	return c, nil
}

// expireLocked ends a ready match whose placement time has run out with nobody joined,
// as doc 14 §9 says. It is applied whenever a match is looked at, so no timer is needed.
func (f *Fake) expireLocked(m *fakeMatch) {
	if m.state == StateReady && !f.opt.Now().Before(m.placement.ExpiresAt) {
		if next, err := Next(m.state, EventExpired); err == nil {
			m.state, m.endReason = next, "expired"
		}
	}
}

// Place implements Module.
func (f *Fake) Place(_ context.Context, req PlaceRequest) (Placement, error) {
	if err := req.Validate(); err != nil {
		return Placement{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	if old, ok := f.matches[req.MatchID]; ok && old.state != StateFailed {
		if !sameMembers(old.req, req) {
			return Placement{}, newError(CodeConflict, "match %s exists with different members", req.MatchID)
		}
		return old.placement, nil
	}
	if f.activeLocked() >= f.opt.Slots {
		f.matches[req.MatchID] = &fakeMatch{req: req, state: StateFailed, used: map[string]bool{}, revoked: map[string]bool{}}
		return Placement{}, newError(CodeNoCapacity, "all %d slots are taken", f.opt.Slots)
	}

	f.rooms++
	region := req.Region
	if region == "" {
		region = f.opt.Region
	}
	endpoint, _ := json.Marshal(map[string]any{"room": fmt.Sprintf("%s-%d", f.opt.Name, f.rooms)})
	meta, _ := json.Marshal(map[string]any{"adapter": "fake"})
	p := Placement{
		MatchID:   req.MatchID,
		Transport: f.opt.Name,
		Region:    region,
		Endpoint:  endpoint,
		Meta:      meta,
		ExpiresAt: f.opt.Now().Add(f.opt.HoldFor),
	}
	if err := p.Validate(); err != nil {
		return Placement{}, err
	}
	state, err := Next(StatePlacing, EventPlaced)
	if err != nil {
		return Placement{}, err
	}
	f.matches[req.MatchID] = &fakeMatch{
		req: req, placement: p, state: state,
		used: map[string]bool{}, revoked: map[string]bool{},
	}
	return p, nil
}

// activeLocked counts the matches holding a slot.
func (f *Fake) activeLocked() int {
	n := 0
	for _, m := range f.matches {
		f.expireLocked(m)
		if m.state == StateReady || m.state == StateLive {
			n++
		}
	}
	return n
}

func sameMembers(a, b PlaceRequest) bool {
	if len(a.Members) != len(b.Members) {
		return false
	}
	have := make(map[string]bool, len(a.Members))
	for _, m := range a.Members {
		have[m.PlayerID] = true
	}
	for _, m := range b.Members {
		if !have[m.PlayerID] {
			return false
		}
	}
	return true
}

// Cancel implements Module.
func (f *Fake) Cancel(_ context.Context, matchID, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.matches[matchID]
	if !ok {
		return newError(CodeUnknownMatch, "no match %s", matchID)
	}
	f.expireLocked(m)
	next, err := Next(m.state, EventCancelled)
	if err != nil {
		return err
	}
	m.state = next
	return nil
}

// Revoke implements Module.
func (f *Fake) Revoke(_ context.Context, matchID, playerID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.matches[matchID]
	if !ok {
		return newError(CodeUnknownMatch, "no match %s", matchID)
	}
	if !isMember(m.req, playerID) {
		return invalidf("player %s is not in match %s", playerID, matchID)
	}
	m.revoked[playerID] = true
	return nil
}

// Health implements Module.
func (f *Fake) Health(context.Context) (Health, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := Health{OK: true, Capacity: f.opt.Slots - f.activeLocked()}
	if h.Capacity < 0 {
		h.Capacity = 0
	}
	if f.opt.Region != "" {
		h.Regions = []string{f.opt.Region}
	}
	return h, nil
}

func isMember(r PlaceRequest, playerID string) bool {
	for _, m := range r.Members {
		if m.PlayerID == playerID {
			return true
		}
	}
	return false
}

// Admit implements Gate. The checks run in this order, so the answer for a bad credential
// never depends on anything about the match: signature, then expiry, then whether this
// transport knows the match, then the match's state, then membership, then reuse.
func (f *Fake) Admit(ctx context.Context, cred Credential) (Admission, error) {
	claim, err := f.parse(cred.Value)
	if err != nil {
		return Admission{}, err
	}

	f.mu.Lock()
	if !f.opt.Now().Before(time.Unix(claim.Exp, 0)) {
		f.mu.Unlock()
		return Admission{}, newError(CodeClaimExpired, "the credential expired at %s", time.Unix(claim.Exp, 0).UTC().Format(time.RFC3339))
	}
	m, ok := f.matches[claim.Match]
	if !ok {
		f.mu.Unlock()
		return Admission{}, newError(CodeClaimRefused, "this transport has no match %s", claim.Match)
	}
	f.expireLocked(m)
	switch m.state {
	case StateCancelled:
		f.mu.Unlock()
		return Admission{}, newError(CodeMatchCancelled, "match %s was cancelled", claim.Match)
	case StateEnded, StateFailed:
		f.mu.Unlock()
		return Admission{}, newError(CodeMatchEnded, "match %s is over", claim.Match)
	}
	if !isMember(m.req, claim.Player) || m.revoked[claim.Player] {
		f.mu.Unlock()
		return Admission{}, newError(CodeClaimRefused, "player %s is not admitted to match %s", claim.Player, claim.Match)
	}
	if m.used[claim.ID] {
		f.mu.Unlock()
		return Admission{}, newError(CodeClaimReused, "the credential was already used to join")
	}
	next, err := Next(m.state, EventJoined)
	if err != nil {
		f.mu.Unlock()
		return Admission{}, err
	}
	m.state = next
	m.used[claim.ID] = true
	m.joined = append(m.joined, claim.Player)
	adm := Admission{MatchID: claim.Match, PlayerID: claim.Player, Loadout: loadoutOf(m.req, claim.Player)}
	reporter := f.opt.Reporter
	f.mu.Unlock()

	if reporter != nil {
		if err := reporter.Joined(ctx, adm.MatchID, adm.PlayerID); err != nil {
			return adm, err
		}
	}
	return adm, nil
}

// loadoutOf returns a copy of the player's snapshot, so a caller cannot change what the
// match holds.
func loadoutOf(r PlaceRequest, playerID string) *LoadoutSnapshot {
	for _, m := range r.Members {
		if m.PlayerID == playerID && m.Loadout != nil {
			cp := *m.Loadout
			cp.Document = append(json.RawMessage(nil), m.Loadout.Document...)
			return &cp
		}
	}
	return nil
}

// Issue implements Issuer: a fresh credential for a player of a ready or live match.
func (f *Fake) Issue(_ context.Context, matchID, playerID string) (Credential, error) {
	f.mu.Lock()
	m, ok := f.matches[matchID]
	if !ok {
		f.mu.Unlock()
		return Credential{}, newError(CodeUnknownMatch, "no match %s", matchID)
	}
	f.expireLocked(m)
	state := m.state
	member := isMember(m.req, playerID) && !m.revoked[playerID]
	f.mu.Unlock()

	if err := CanReissue(state); err != nil {
		return Credential{}, err
	}
	if !member {
		return Credential{}, newError(CodeClaimRefused, "player %s is not admitted to match %s", playerID, matchID)
	}
	return f.Mint(matchID, playerID, 60*time.Second), nil
}

// End plays the game finishing: it ends the match with a reason and tells the Reporter.
func (f *Fake) End(ctx context.Context, matchID, reason string) error {
	f.mu.Lock()
	m, ok := f.matches[matchID]
	if !ok {
		f.mu.Unlock()
		return newError(CodeUnknownMatch, "no match %s", matchID)
	}
	f.expireLocked(m)
	next, err := Next(m.state, EventEnded)
	if err != nil {
		f.mu.Unlock()
		return err
	}
	m.state, m.endReason = next, reason
	reporter := f.opt.Reporter
	f.mu.Unlock()

	if reporter != nil {
		return reporter.Ended(ctx, matchID, reason)
	}
	return nil
}

// State returns a match's state, and false for a match it does not know.
func (f *Fake) State(matchID string) (State, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.matches[matchID]
	if !ok {
		return "", false
	}
	f.expireLocked(m)
	return m.state, true
}

// EndReason is why a match ended, "" while it has not.
func (f *Fake) EndReason(matchID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m, ok := f.matches[matchID]; ok {
		f.expireLocked(m)
		return m.endReason
	}
	return ""
}

// Recorder is a Reporter that remembers what it was told, for tests.
type Recorder struct {
	mu      sync.Mutex
	Joins   []string // "match/player"
	Endings []string // "match/reason"
}

// Joined implements Reporter.
func (r *Recorder) Joined(_ context.Context, matchID, playerID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Joins = append(r.Joins, matchID+"/"+playerID)
	return nil
}

// Ended implements Reporter.
func (r *Recorder) Ended(_ context.Context, matchID, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Endings = append(r.Endings, matchID+"/"+reason)
	return nil
}

// The fake is a complete implementation of the contract's four roles, checked at build
// time so the interfaces cannot drift from the example.
var (
	_ Module   = (*Fake)(nil)
	_ Gate     = (*Fake)(nil)
	_ Issuer   = (*Fake)(nil)
	_ Reporter = (*Recorder)(nil)
)
