package federation

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/pki"
	"github.com/otomo-live/otomo/services/fleet/internal/store"
	"github.com/otomo-live/otomo/services/fleet/internal/token"
)

// SyncInterval is how often the console's directory is rewritten from the store, so a change made
// through another copy of the fleet service reaches this copy's gateway_dev too.
const SyncInterval = 30 * time.Second

// Console is the console side: it enrols members and keeps FLEET_FEDERATION_DIR current.
type Console struct {
	Store        store.FederationStore
	CA           *pki.CA
	Jurisdiction string
	// Dir is FLEET_FEDERATION_DIR. Empty: enrolment still works, nothing is written.
	Dir          string
	CertLifetime time.Duration
	Now          func() time.Time
	Log          *slog.Logger

	mu sync.Mutex
}

func (c *Console) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Console) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

// Run syncs the directory at once and then every SyncInterval until ctx ends.
func (c *Console) Run(ctx context.Context) {
	t := time.NewTicker(SyncInterval)
	defer t.Stop()
	for {
		if err := c.Sync(ctx); err != nil {
			c.log().Warn("federation: cannot write the console directory", slog.Any("error", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Sync writes members.json and the CA bundle, and issues the console's client certificate when it
// is missing, not from this CA, or past two thirds of its life.
func (c *Console) Sync(ctx context.Context) error {
	if c.Dir == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := checkPrivateDir(c.Dir); err != nil {
		return err
	}
	doc, err := c.Members(ctx)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := writeAtomic(c.Dir, CABundleFile, c.CA.BundlePEM(), 0o644); err != nil {
		return err
	}
	if err := writeAtomic(c.Dir, MembersFile, append(raw, '\n'), 0o644); err != nil {
		return err
	}
	return c.ensureClientCert()
}

// Members is the members.json document: active members with their valid certificate serials.
func (c *Console) Members(ctx context.Context) (MembersDoc, error) {
	members, err := c.Store.ListMembers(ctx)
	if err != nil {
		return MembersDoc{}, err
	}
	certs, err := c.Store.ListMemberCerts(ctx)
	if err != nil {
		return MembersDoc{}, err
	}
	now := c.now()
	serials := map[string][]string{}
	for _, ct := range certs {
		if ct.RevokedAt == nil && now.Before(ct.NotAfter) {
			serials[ct.Member] = append(serials[ct.Member], ct.Serial)
		}
	}
	doc := MembersDoc{Console: c.Jurisdiction, GeneratedAt: now, Members: []MemberEntry{}}
	for _, m := range members {
		if !m.Active() {
			continue
		}
		s := serials[m.ID]
		sort.Strings(s)
		if s == nil {
			s = []string{}
		}
		doc.Members = append(doc.Members, MemberEntry{ID: m.ID, Label: m.Label, URL: m.URL, Serials: s})
	}
	return doc, nil
}

func (c *Console) ensureClientCert() error {
	now := c.now()
	if raw, err := os.ReadFile(filepath.Join(c.Dir, ClientCertFile)); err == nil {
		if certs, err := pki.ParseCertificates(raw); err == nil {
			leaf := certs[0]
			_, verr := leaf.Verify(x509.VerifyOptions{Roots: c.CA.Pool(), CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
			j, cerr := pki.ConsoleOf(leaf)
			if verr == nil && cerr == nil && j == c.Jurisdiction && now.Before(pki.RenewAt(leaf)) {
				if _, kerr := os.Stat(filepath.Join(c.Dir, ClientKeyFile)); kerr == nil {
					return nil
				}
			}
		}
	}
	key, cert, err := c.CA.IssueConsoleClient(c.Jurisdiction, pki.ConsoleClientLifetime, now)
	if err != nil {
		return err
	}
	keyPEM, err := pki.EncodePrivateKey(key)
	if err != nil {
		return err
	}
	// The key first: a reader that sees the new certificate finds its key already in place. A reader
	// that sees the new key with the old certificate fails to pair them and keeps what it had.
	if err := writeAtomic(c.Dir, ClientKeyFile, keyPEM, 0o600); err != nil {
		return err
	}
	if err := writeAtomic(c.Dir, ClientCertFile, pki.EncodeCertificate(cert), 0o644); err != nil {
		return err
	}
	c.log().Info("federation: console client certificate issued", slog.String("serial", pki.SerialHex(cert)), slog.Time("not_after", cert.NotAfter))
	return nil
}

// EnrollHandler is POST /v1/federation/enroll on the link listener: a federation token and a CSR in,
// the member's listener certificate and the CA bundle out. Every token refusal has the same answer,
// as on the regional route.
func (c *Console) EnrollHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body EnrollRequest
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid_request", "the body is not the expected JSON")
			return
		}
		resp, code, err := c.Enroll(r.Context(), body)
		if err != nil {
			c.log().Warn("federation enrolment refused", slog.String("reason", code), slog.Any("error", err))
			switch code {
			case "invalid_token":
				writeErr(w, http.StatusUnauthorized, code, "the federation token is not valid here")
			case "invalid_csr":
				writeErr(w, http.StatusBadRequest, code, err.Error())
			default:
				writeErr(w, http.StatusInternalServerError, "internal_error", "internal server error")
			}
			return
		}
		c.log().Info("federation: member enrolled", slog.String("member", resp.Member), slog.Time("not_after", resp.NotAfter))
		// At once, not at the next periodic sync: the console can reach the member from now on.
		if err := c.Sync(r.Context()); err != nil {
			c.log().Warn("federation: cannot write the console directory", slog.Any("error", err))
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(resp)
	})
}

// Enroll checks a federation token and a CSR and issues the listener certificate. It returns the
// refusal code ("invalid_token", "invalid_csr") with the error.
func (c *Console) Enroll(ctx context.Context, body EnrollRequest) (EnrollResponse, string, error) {
	tok, err := token.ParseFederation(body.Token)
	if err != nil {
		return EnrollResponse{}, "invalid_token", err
	}
	if tok.Jurisdiction != c.Jurisdiction || tok.Pin != c.CA.Pin() {
		return EnrollResponse{}, "invalid_token", errors.New("the token was minted by another control plane")
	}
	csr, err := pki.ValidateCSR([]byte(body.CSR), pki.Identity{Jurisdiction: c.Jurisdiction, Region: tok.Region, Node: pki.MemberNode})
	if err != nil {
		return EnrollResponse{}, "invalid_csr", err
	}
	lifetime := c.CertLifetime
	if lifetime <= 0 {
		lifetime = pki.DefaultMemberLifetime
	}
	now := c.now()
	var leaf *x509.Certificate
	rec, err := c.Store.EnrolMember(ctx, tok.ID, tok.Secret, now, func(m store.Member) (store.MemberCert, error) {
		if m.ID != tok.Region {
			return store.MemberCert{}, store.ErrTokenUnknown
		}
		cert, err := c.CA.IssueMemberServer(csr, c.Jurisdiction, m.ID, lifetime, now)
		if err != nil {
			return store.MemberCert{}, err
		}
		leaf = cert
		return store.MemberCert{Serial: pki.SerialHex(cert), Member: m.ID, IssuedAt: now, NotBefore: cert.NotBefore, NotAfter: cert.NotAfter}, nil
	})
	switch {
	case errors.Is(err, store.ErrTokenUnknown), errors.Is(err, store.ErrTokenUsed), errors.Is(err, store.ErrTokenExpired), errors.Is(err, store.ErrRemoved):
		return EnrollResponse{}, "invalid_token", err
	case err != nil:
		return EnrollResponse{}, "internal", fmt.Errorf("record the member certificate: %w", err)
	}
	return EnrollResponse{
		Certificate: string(pki.EncodeCertificate(leaf)),
		CABundle:    string(c.CA.BundlePEM()),
		Console:     c.Jurisdiction,
		ClientURI:   pki.ConsoleURI(c.Jurisdiction),
		Member:      rec.Member,
		NotAfter:    rec.NotAfter,
	}, "", nil
}

func writeErr(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": message}})
}

// WithEnroll serves EnrollPath with c and everything else with link, the regional link's own handler.
func WithEnroll(c *Console, link http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("POST "+EnrollPath, c.EnrollHandler())
	mux.Handle("/", link)
	return mux
}
