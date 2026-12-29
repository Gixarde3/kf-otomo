package api

import (
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/store"
)

// The fleet view (design/40-regions-and-topology.md §8): every region of this control plane with its
// nodes, each node's version, health, capacity and last heartbeat, and the warnings an operator should
// act on. It is operational data only. A console federating several jurisdictions asks each control
// plane for its own view through the environment relay; no control plane ever sees another's.

// Warning severities.
const (
	SeverityWarn  = "warn"
	SeverityError = "error"
)

// Warning is one thing in the view an operator should look at.
type Warning struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

// View is GET /api/admin/fleet's body.
type View struct {
	Jurisdiction JurisdictionView `json:"jurisdiction"`
	ControlPlane ControlPlaneView `json:"control_plane"`
	GeneratedAt  time.Time        `json:"generated_at"`
	Regions      []RegionView     `json:"regions"`
	Summary      Summary          `json:"summary"`
}

// JurisdictionView names the jurisdiction this control plane serves.
type JurisdictionView struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// ControlPlaneView is what the view says about the control plane itself.
type ControlPlaneView struct {
	Version string `json:"version"`
	// LocalRegion is the region the control plane's own stack serves gameplay for. A single-region
	// install has only this one, and no enrolled regions.
	LocalRegion string `json:"local_region"`
	LinkURL     string `json:"link_url"`
	CAPin       string `json:"ca_pin"`
}

// RegionView is one enrolled region.
type RegionView struct {
	ID        string     `json:"id"`
	Label     string     `json:"label"`
	State     string     `json:"state"` // pending (no node has enrolled), active, removed
	CreatedAt time.Time  `json:"created_at"`
	RemovedAt *time.Time `json:"removed_at"`
	Nodes     []NodeView `json:"nodes"`
	Warnings  []Warning  `json:"warnings"`
}

// NodeView is one node of a region.
type NodeView struct {
	ID                  string                `json:"id"`
	Version             string                `json:"version"`
	Health              string                `json:"health"`
	Status              string                `json:"status"` // online, stale, offline, revoked
	LastHeartbeat       time.Time             `json:"last_heartbeat"`
	HeartbeatAgeSeconds int64                 `json:"heartbeat_age_seconds"`
	ClockSkewMs         int64                 `json:"clock_skew_ms"`
	CertExpiresAt       *time.Time            `json:"cert_expires_at"`
	Capacity            map[string]int64      `json:"capacity"`
	Services            []store.ServiceStatus `json:"services"`
	// Proxies are the Gameplay Proxies registered with the region's Allocator at the last
	// heartbeat: id, public address, load and health (design/43 §5).
	Proxies  []store.ProxyStatus `json:"proxies"`
	Warnings []Warning           `json:"warnings"`
}

// Summary counts the view.
type Summary struct {
	Regions  int `json:"regions"`
	Nodes    int `json:"nodes"`
	Online   int `json:"online"`
	Warnings int `json:"warnings"`
}

// ViewOptions are the inputs BuildView needs besides the rows.
type ViewOptions struct {
	Jurisdiction, JurisdictionLabel, LocalRegion string
	Version, LinkURL, CAPin                      string
	Stale, Offline                               time.Duration
	Now                                          time.Time
}

const (
	clockSkewWarn  = 2 * time.Minute
	certExpiryWarn = 24 * time.Hour
)

// BuildView assembles the view from the store's rows. It is a pure function so every warning rule can
// be tested without a listener.
func BuildView(regions []store.Region, nodes []store.Node, o ViewOptions) View {
	v := View{
		Jurisdiction: JurisdictionView{ID: o.Jurisdiction, Label: o.JurisdictionLabel},
		ControlPlane: ControlPlaneView{Version: o.Version, LocalRegion: o.LocalRegion, LinkURL: o.LinkURL, CAPin: o.CAPin},
		GeneratedAt:  o.Now,
		Regions:      []RegionView{},
	}
	if v.Jurisdiction.Label == "" {
		v.Jurisdiction.Label = o.Jurisdiction
	}
	byRegion := map[string][]store.Node{}
	for _, n := range nodes {
		byRegion[n.Region] = append(byRegion[n.Region], n)
	}
	for _, r := range regions {
		rv := RegionView{ID: r.ID, Label: r.Label, CreatedAt: r.CreatedAt, RemovedAt: r.RemovedAt, Nodes: []NodeView{}, Warnings: []Warning{}}
		if rv.Label == "" {
			rv.Label = r.ID
		}
		online := 0
		for _, n := range byRegion[r.ID] {
			nv := nodeView(n, o)
			if nv.Status == "online" {
				online++
			}
			rv.Nodes = append(rv.Nodes, nv)
			v.Summary.Warnings += len(nv.Warnings)
		}
		switch {
		case !r.Active():
			rv.State = "removed"
		case len(rv.Nodes) == 0:
			rv.State = "pending"
			rv.Warnings = append(rv.Warnings, Warning{Code: "not_enrolled", Severity: SeverityWarn,
				Message: "no node of this region has enrolled yet: mint a token and run the region's agent with it"})
		default:
			rv.State = "active"
			if online == 0 {
				rv.Warnings = append(rv.Warnings, Warning{Code: "region_offline", Severity: SeverityError,
					Message: "no node of this region has sent a heartbeat recently: matches cannot be placed here"})
			}
		}
		if r.Active() {
			v.Summary.Regions++
			v.Summary.Nodes += len(rv.Nodes)
			v.Summary.Online += online
		}
		v.Summary.Warnings += len(rv.Warnings)
		v.Regions = append(v.Regions, rv)
	}
	return v
}

func nodeView(n store.Node, o ViewOptions) NodeView {
	age := o.Now.Sub(n.ReceivedAt)
	if age < 0 {
		age = 0
	}
	nv := NodeView{
		ID: n.Node, Version: n.Version, Health: n.Health, LastHeartbeat: n.ReceivedAt,
		HeartbeatAgeSeconds: int64(age / time.Second), ClockSkewMs: n.ClockSkew.Milliseconds(),
		Capacity: n.Capacity, Services: n.Services, Proxies: n.Proxies, Warnings: []Warning{},
	}
	if nv.Proxies == nil {
		nv.Proxies = []store.ProxyStatus{}
	}
	if nv.Capacity == nil {
		nv.Capacity = map[string]int64{}
	}
	if nv.Services == nil {
		nv.Services = []store.ServiceStatus{}
	}
	if !n.CertNotAfter.IsZero() {
		t := n.CertNotAfter
		nv.CertExpiresAt = &t
	}
	switch {
	case n.RevokedAt != nil:
		nv.Status = "revoked"
		return nv // a revoked node's other warnings are noise: it is refused whatever it reports
	case age <= o.Stale:
		nv.Status = "online"
	case age <= o.Offline:
		nv.Status = "stale"
		nv.Warnings = append(nv.Warnings, Warning{Code: "heartbeat_stale", Severity: SeverityWarn,
			Message: fmt.Sprintf("the last heartbeat was %s ago", age.Round(time.Second))})
	default:
		nv.Status = "offline"
		nv.Warnings = append(nv.Warnings, Warning{Code: "offline", Severity: SeverityError,
			Message: fmt.Sprintf("no heartbeat for %s", age.Round(time.Second))})
	}
	switch n.Health {
	case "degraded":
		nv.Warnings = append(nv.Warnings, Warning{Code: "unhealthy", Severity: SeverityWarn, Message: "some of this node's services are not ready"})
	case "down":
		nv.Warnings = append(nv.Warnings, Warning{Code: "unhealthy", Severity: SeverityError, Message: "none of this node's services are ready"})
	}
	if s := n.ClockSkew; s > clockSkewWarn || s < -clockSkewWarn {
		nv.Warnings = append(nv.Warnings, Warning{Code: "clock_skew", Severity: SeverityWarn,
			Message: fmt.Sprintf("this node's clock is %s off the control plane's; past 5 minutes it cannot renew its certificate", s.Round(time.Second))})
	}
	if !n.CertNotAfter.IsZero() {
		left := n.CertNotAfter.Sub(o.Now)
		switch {
		case left <= 0:
			nv.Warnings = append(nv.Warnings, Warning{Code: "cert_expired", Severity: SeverityError,
				Message: "this node's certificate has expired: it must be enrolled again with a new token"})
		case left < certExpiryWarn:
			nv.Warnings = append(nv.Warnings, Warning{Code: "cert_expiring", Severity: SeverityWarn,
				Message: fmt.Sprintf("this node's certificate expires in %s and has not been renewed", left.Round(time.Minute))})
		}
	}
	if w := Drift(o.Version, n.Version, "the agent"); w != nil {
		nv.Warnings = append(nv.Warnings, *w)
	}
	for _, sv := range n.Services {
		if w := Drift(o.Version, sv.Version, sv.Name); w != nil {
			nv.Warnings = append(nv.Warnings, *w)
		}
	}
	return nv
}

var versionPattern = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)(?:[-+].*)?$`)

type semver struct{ major, minor, patch int }

func parseVersion(s string) (semver, bool) {
	m := versionPattern.FindStringSubmatch(s)
	if m == nil {
		return semver{}, false
	}
	a, _ := strconv.Atoi(m[1])
	b, _ := strconv.Atoi(m[2])
	c, _ := strconv.Atoi(m[3])
	return semver{a, b, c}, true
}

func (a semver) less(b semver) bool {
	if a.major != b.major {
		return a.major < b.major
	}
	if a.minor != b.minor {
		return a.minor < b.minor
	}
	return a.patch < b.patch
}

// Drift compares what a regional component runs with what the control plane runs, under the
// compatibility policy (docs/reference/compatibility.md) and the upgrade order of design/40 §6.5:
// the control plane is upgraded first and a region may lag it by one minor release.
//
//   - equal, or nothing reported: no warning;
//   - a different major release: an error, the link and the hand-off contracts may differ;
//   - newer than the control plane: a warning, the upgrade order was not followed;
//   - more than one minor release behind: an error, the control plane may have dropped what it needs;
//   - otherwise different (a patch or one minor behind, or a version that is not a release number):
//     a warning, so an upgrade in progress is visible until it finishes.
func Drift(control, got, who string) *Warning {
	if got == "" || control == "" || got == control {
		return nil
	}
	cv, ok1 := parseVersion(control)
	gv, ok2 := parseVersion(got)
	if !ok1 || !ok2 {
		return &Warning{Code: "version_drift", Severity: SeverityWarn,
			Message: fmt.Sprintf("%s runs %s, the control plane runs %s", who, got, control)}
	}
	switch {
	case gv.major != cv.major:
		return &Warning{Code: "version_major", Severity: SeverityError,
			Message: fmt.Sprintf("%s runs %s, a different major release from the control plane's %s", who, got, control)}
	case cv.less(gv):
		return &Warning{Code: "version_ahead", Severity: SeverityWarn,
			Message: fmt.Sprintf("%s runs %s, newer than the control plane's %s: upgrade the control plane first", who, got, control)}
	case cv.minor-gv.minor > 1:
		return &Warning{Code: "version_behind", Severity: SeverityError,
			Message: fmt.Sprintf("%s runs %s, more than one minor release behind the control plane's %s", who, got, control)}
	default:
		return &Warning{Code: "version_drift", Severity: SeverityWarn,
			Message: fmt.Sprintf("%s runs %s, the control plane runs %s", who, got, control)}
	}
}
