// Package agent is the region's end of the regional link
// (design/40-regions-and-topology.md §6): it enrols once with a one-time token, then
// keeps an outbound mutual-TLS connection to its control plane, sends a heartbeat with
// the region's versions, health and capacity, renews its certificate at two thirds of
// its life, and keeps the player key set a regional gateway verifies tokens with.
//
// It opens no port. Everything it does is a request it makes.
package agent

import (
	"crypto"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/otomo-live/otomo/services/fleet/internal/pki"
)

// The files an enrolled node keeps in its state directory.
const (
	keyFile      = "node.key"
	certFile     = "node.crt"
	caFile       = "ca.crt"
	identityFile = "identity.json"
)

// ErrNotEnrolled is returned by LoadState for a state directory with no enrolment.
var ErrNotEnrolled = errors.New("this node is not enrolled")

// State is an enrolled node's identity and credentials.
type State struct {
	Identity   pki.Identity
	ControlURL string
	Key        crypto.Signer
	Cert       *x509.Certificate
	CA         []*x509.Certificate
}

type identityDoc struct {
	pki.Identity
	ControlURL string `json:"control_url"`
}

// Pool is the CA set the node verifies its control plane against.
func (s *State) Pool() *x509.CertPool {
	p := x509.NewCertPool()
	for _, c := range s.CA {
		p.AddCert(c)
	}
	return p
}

// LoadState reads dir. A directory with none of the files is ErrNotEnrolled; one with
// some but not all, or files that do not belong together, is an error naming the
// problem, never a silent re-enrolment.
func LoadState(dir string) (*State, error) {
	if _, err := os.Stat(filepath.Join(dir, identityFile)); errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotEnrolled
	}
	raw, err := os.ReadFile(filepath.Join(dir, identityFile))
	if err != nil {
		return nil, err
	}
	var doc identityDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", identityFile, err)
	}
	if err := doc.Identity.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", identityFile, err)
	}
	keyPath := filepath.Join(dir, keyFile)
	info, err := os.Stat(keyPath)
	if err != nil {
		return nil, err
	}
	if perm := info.Mode().Perm(); runtime.GOOS != "windows" && perm&0o077 != 0 {
		return nil, fmt.Errorf("%s: mode %04o is readable by group or other, want 0600", keyPath, perm)
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, err
	}
	key, err := pki.ParsePrivateKey(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", keyFile, err)
	}
	certPEM, err := os.ReadFile(filepath.Join(dir, certFile))
	if err != nil {
		return nil, err
	}
	certs, err := pki.ParseCertificates(certPEM)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", certFile, err)
	}
	caPEM, err := os.ReadFile(filepath.Join(dir, caFile))
	if err != nil {
		return nil, err
	}
	ca, err := pki.ParseCertificates(caPEM)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", caFile, err)
	}
	st := &State{Identity: doc.Identity, ControlURL: doc.ControlURL, Key: key, Cert: certs[0], CA: ca}
	if err := st.check(); err != nil {
		return nil, err
	}
	return st, nil
}

// check holds the pieces together: the key is the certificate's, and the certificate
// names this identity.
func (s *State) check() error {
	type equaler interface{ Equal(crypto.PublicKey) bool }
	if e, ok := s.Key.Public().(equaler); !ok || !e.Equal(s.Cert.PublicKey) {
		return errors.New("the node key is not the key of the node certificate")
	}
	id, err := pki.IdentityOf(s.Cert)
	if err != nil {
		return err
	}
	if id != s.Identity {
		return fmt.Errorf("the certificate names %s, the state says %s", id, s.Identity)
	}
	return nil
}

// Save writes the state atomically, file by file: each is written beside its final
// name and renamed over it, so a crash leaves the old file or the new one, never half
// of either. The key is written 0600; the rest 0644. The certificate is renamed after
// the key, and a reader checks they match, so a crash between the two is caught.
func (s *State) Save(dir string) error {
	if err := s.check(); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	keyPEM, err := pki.EncodePrivateKey(s.Key)
	if err != nil {
		return err
	}
	var caPEM []byte
	for _, c := range s.CA {
		caPEM = append(caPEM, pki.EncodeCertificate(c)...)
	}
	doc, err := json.MarshalIndent(identityDoc{Identity: s.Identity, ControlURL: s.ControlURL}, "", "  ")
	if err != nil {
		return err
	}
	for _, f := range []struct {
		name string
		data []byte
		perm fs.FileMode
	}{
		{caFile, caPEM, 0o644},
		{keyFile, keyPEM, 0o600},
		{certFile, pki.EncodeCertificate(s.Cert), 0o644},
		{identityFile, append(doc, '\n'), 0o644},
	} {
		if err := writeAtomic(filepath.Join(dir, f.name), f.data, f.perm); err != nil {
			return err
		}
	}
	return nil
}

func writeAtomic(path string, data []byte, perm fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err := tmp.Chmod(perm); err != nil && runtime.GOOS != "windows" {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}
