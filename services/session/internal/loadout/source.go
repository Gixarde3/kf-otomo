package loadout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ErrRulesUnavailable: the loadout rules could not be read just now, so nothing can be
// checked and nothing may be stored. The player should try again; the client keeps their
// edit. Session does not fall back to rules it read earlier: a save is accepted only
// against rules that were confirmed current a moment ago.
var ErrRulesUnavailable = errors.New("loadout: the loadout rules are unavailable; try again")

// ErrNotEnabled: the live release publishes no loadout rules, so this game has no loadout
// and Session stores none. A game that does not use loadouts needs to do nothing.
var ErrNotEnabled = errors.New("loadout: this game has no loadout rules published")

// RulesSource gives the Validator the rules in force.
type RulesSource interface {
	// Rules returns the current rules, or ErrNotEnabled, or an error wrapping
	// ErrRulesUnavailable.
	Rules(ctx context.Context) (*Rules, error)
}

// FreshFor is how long a successful check of the rules is trusted before the next save
// asks Patch again. A check is one conditional request that Patch usually answers 304, so
// this only bounds how often Session asks, it is not a staleness allowance.
const FreshFor = 5 * time.Second

// checkTimeout bounds one check of the rules, since a player's save is waiting on it.
const checkTimeout = 3 * time.Second

// maxResponseBytes caps what Session reads from Patch for one request.
const maxResponseBytes = 1 << 20

// PatchConfig is what NewPatchSource needs. Key is the text of patch_session.key, the same
// service key the session.rules loader uses.
type PatchConfig struct {
	PatchURL string
	Channel  string
	Key      string
	FreshFor time.Duration // 0 means the FreshFor constant
	Client   *http.Client
	Log      *slog.Logger
}

// PatchSource reads the loadout rules from the Config document Patch serves for the
// channel's live release (Patch's internal listener, as the session.rules loader does:
// manifest first, then the document by its hash). Build it with NewPatchSource.
//
// It asks on demand, from the save that needs the rules, and not on a timer. Each check is
// a conditional request on the manifest, so it costs a round trip and, unless the release
// changed, nothing else.
type PatchSource struct {
	baseURL  string
	channel  string
	key      string
	client   *http.Client
	freshFor time.Duration
	log      *slog.Logger
	now      func() time.Time

	mu        sync.Mutex // one check at a time; concurrent saves share its answer
	etag      string     // the manifest last dealt with, for If-None-Match
	sha       string     // sha256 of the document behind rules
	rules     *Rules     // the last rules that parsed; nil if none has yet
	absent    bool       // the live release publishes no loadout rules
	checkedAt time.Time  // when the last successful check ended
}

// NewPatchSource returns a PatchSource that has read nothing yet.
func NewPatchSource(cfg PatchConfig) *PatchSource {
	client := cfg.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	fresh := cfg.FreshFor
	if fresh == 0 {
		fresh = FreshFor
	}
	return &PatchSource{
		baseURL:  strings.TrimRight(cfg.PatchURL, "/"),
		channel:  cfg.Channel,
		key:      cfg.Key,
		client:   client,
		freshFor: fresh,
		log:      log,
		now:      time.Now,
	}
}

// manifestDoc is the part of the server manifest this source reads.
type manifestDoc struct {
	Config map[string]struct {
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	} `json:"config"`
}

// Rules returns the rules in force. Within FreshFor of a successful check it answers from
// memory; otherwise it asks Patch first, and if Patch cannot be asked it returns an error
// wrapping ErrRulesUnavailable, even when it holds rules from an earlier check.
//
// A published document that does not parse is treated as if it had not been published: the
// last rules that did parse stay in force, and if there are none the answer is
// ErrRulesUnavailable. A bad release therefore cannot be used to bypass checking.
func (s *PatchSource) Rules(ctx context.Context) (*Rules, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.known() && s.now().Sub(s.checkedAt) < s.freshFor {
		return s.answer()
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	if err := s.check(ctx); err != nil {
		s.log.Warn("loadout rules could not be read from Patch", slog.Any("error", err))
		return nil, fmt.Errorf("%w (%v)", ErrRulesUnavailable, err)
	}
	return s.answer()
}

// known reports whether a check has produced an answer to give.
func (s *PatchSource) known() bool { return s.rules != nil || s.absent }

func (s *PatchSource) answer() (*Rules, error) {
	switch {
	case s.absent:
		return nil, ErrNotEnabled
	case s.rules == nil:
		return nil, ErrRulesUnavailable
	}
	return s.rules, nil
}

// check asks Patch whether the rules changed and takes in any change. It returns an error
// only when Patch could not be asked or answered with something unusable; a document that
// arrives but does not parse is logged and set aside instead.
func (s *PatchSource) check(ctx context.Context) error {
	body, hdr, status, err := s.get(ctx, "/internal/patch/server-manifest/"+s.channel, s.etag)
	if err != nil {
		return err
	}
	if status == http.StatusNotModified {
		s.checkedAt = s.now()
		return nil
	}

	var m manifestDoc
	if err := json.Unmarshal(body, &m); err != nil {
		return fmt.Errorf("server manifest: %w", err) // not remembered: ask again next time
	}
	etag := hdr.Get("ETag")

	entry, ok := m.Config[Namespace]
	if !ok {
		s.absent, s.rules, s.sha = true, nil, ""
		s.etag, s.checkedAt = etag, s.now()
		return nil
	}
	if entry.SHA256 == s.sha && s.rules != nil {
		s.absent = false
		s.etag, s.checkedAt = etag, s.now()
		return nil
	}

	doc, _, _, err := s.get(ctx, "/internal/patch/blob/"+entry.SHA256, "")
	if err != nil {
		return err
	}
	sum := sha256.Sum256(doc)
	if got := hex.EncodeToString(sum[:]); !strings.EqualFold(got, entry.SHA256) {
		return fmt.Errorf("blob %s hashes to %s", entry.SHA256, got) // a torn read may come right
	}

	s.absent = false
	s.etag, s.checkedAt = etag, s.now()
	r, err := ParseRules(doc)
	if err != nil {
		s.log.Warn("loadout rules rejected; keeping the last rules that parsed",
			slog.String("sha256", entry.SHA256), slog.Any("error", err))
		return nil
	}
	s.rules, s.sha = r, entry.SHA256
	s.log.Info("loadout rules in force",
		slog.String("sha256", entry.SHA256), slog.Int("active_version", r.Active()))
	return nil
}

// get fetches path from Patch's internal listener with the service key. A 200 or 304 is
// returned with its body and headers; any other status is an error.
func (s *PatchSource) get(ctx context.Context, path, ifNoneMatch string) ([]byte, http.Header, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+path, nil)
	if err != nil {
		return nil, nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+s.key)
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, nil, 0, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotModified:
		return nil, resp.Header, resp.StatusCode, nil
	case http.StatusOK:
	default:
		return nil, nil, resp.StatusCode, fmt.Errorf("GET %s: status %d", path, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, nil, 0, err
	}
	if len(body) > maxResponseBytes {
		return nil, nil, 0, fmt.Errorf("GET %s: response larger than %d bytes", path, maxResponseBytes)
	}
	return body, resp.Header, resp.StatusCode, nil
}
