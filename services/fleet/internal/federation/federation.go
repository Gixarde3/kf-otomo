// Package federation is console federation's fleet half (design/48-console-federation-and-multi-host.md):
// other control planes, each a whole stack in its own jurisdiction, enrol with this control plane so
// that its console may show their operational views.
//
// It reuses the regional machinery rather than adding a second one: the same fleet CA, the same
// one-time token format (with its own prefix), the same pin check before a token is sent, and the
// same link listener for the enrolment call. What differs is the direction of the traffic after
// enrolment. A region dials its control plane; the console dials a member. So a member receives a
// *server* certificate for its federation listener, and the console gets a *client* certificate that
// the members trust, both from this control plane's CA.
//
// The fleet service does not carry staff requests itself. It writes what the console's gateway_dev
// needs into one directory (FLEET_FEDERATION_DIR, mounted read-only into gateway_dev):
//
//	members.json  every active member: id, label, listener URL, the serials of its valid certificates
//	console.key   the console's client key (0600), re-issued at two thirds of its life
//	console.crt   the console's client certificate (URI SAN urn:otomo:federation:console:<jurisdiction>)
//	ca.crt        the CA bundle a member's listener certificate must chain to
//
// and gateway_dev carries the requests, enforcing the data boundary (services/gateway_dev/internal/federation).
package federation

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Files in the console's directory (FLEET_FEDERATION_DIR; GATEWAY_DEV_FEDERATION_CONSOLE_DIR).
const (
	MembersFile    = "members.json"
	ClientKeyFile  = "console.key"
	ClientCertFile = "console.crt"
	CABundleFile   = "ca.crt"
)

// Files in a member's directory (written by `fleet federate`; GATEWAY_DEV_FEDERATION_MEMBER_DIR).
const (
	ServerKeyFile  = "server.key"
	ServerCertFile = "server.crt"
	ConsoleCAFile  = "console-ca.crt"
	ConsoleFile    = "console.json"
)

// EnrollPath is the link route a member enrols on. It is on the regional link listener because that
// listener already terminates TLS with the CA the token pins; it needs no client certificate.
const EnrollPath = "/v1/federation/enroll"

// MembersDoc is members.json.
type MembersDoc struct {
	// Console is this control plane's jurisdiction: the console's identity to its members.
	Console     string        `json:"console"`
	GeneratedAt time.Time     `json:"generated_at"`
	Members     []MemberEntry `json:"members"`
}

// MemberEntry is one active member in members.json.
type MemberEntry struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	URL   string `json:"url"`
	// Serials are the member's unrevoked, unexpired listener certificates. gateway_dev accepts a
	// member's listener only when it presents one of them, so removing the member, or enrolling it
	// again, takes effect at the next sync without a restart.
	Serials []string `json:"serials"`
}

// ConsoleDoc is console.json in a member's directory: which console this member trusts.
type ConsoleDoc struct {
	Console   string    `json:"console"`    // the console's jurisdiction
	ClientURI string    `json:"client_uri"` // the URI SAN its client certificate must carry
	Member    string    `json:"member"`     // this member's id, as the console knows it
	NotAfter  time.Time `json:"not_after"`  // the listener certificate's expiry
}

// EnrollRequest is POST /v1/federation/enroll's body.
type EnrollRequest struct {
	Token string `json:"token"`
	CSR   string `json:"csr"` // PEM; CN control-plane, one DNS SAN: the member id
}

// EnrollResponse answers an enrolment.
type EnrollResponse struct {
	Certificate string    `json:"certificate"` // PEM, the listener's leaf
	CABundle    string    `json:"ca_bundle"`   // PEM: what the console's client certificate chains to
	Console     string    `json:"console"`
	ClientURI   string    `json:"client_uri"`
	Member      string    `json:"member"`
	NotAfter    time.Time `json:"not_after"`
}

// ValidURL checks a member listener URL: https, a host and optionally a port, nothing else.
func ValidURL(raw string) error {
	if !strings.HasPrefix(raw, "https://") {
		return errors.New("the member's address must be https://host:port")
	}
	rest := strings.TrimPrefix(raw, "https://")
	if rest == "" || strings.ContainsAny(rest, "/?#@ ") {
		return errors.New("the member's address must be https://host:port, with no path, query or user")
	}
	return nil
}

// writeAtomic writes data to dir/name through a temporary file and a rename, so a reader never sees
// half a file.
func writeAtomic(dir, name string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(dir, "."+name+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(perm); err != nil && !isWindows() {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, name))
}

func isWindows() bool { return os.PathSeparator == '\\' }

// checkPrivateDir refuses a directory for keys that others can read into.
func checkPrivateDir(dir string) error {
	st, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if !isWindows() && st.Mode().Perm()&0o002 != 0 {
		return fmt.Errorf("%s is writable by everyone; a key written there could be replaced", dir)
	}
	return nil
}

func osMode(perm uint32) os.FileMode { return os.FileMode(perm) }
