// Package transport is the Allocator's set of transports: the ways a client can reach a
// placement, and the connection descriptor each one produces (design/22).
//
// The split this package exists for is design/22 §1: placement stays the Allocator's
// decision, and the transport only decides how a client arrives. A module therefore
// knows nothing about a party, a player, a pool or a ticket — it is handed a Placement
// and answers with a Descriptor, or refuses because the record it was given cannot
// describe a target.
//
// Two modules ship here: otomo-udp, where the Gameplay Proxy carries the traffic, and
// photon, where the client dials an external room server itself and no otomo process is
// on the wire. The second is why this is a package rather than a branch in a handler: a
// third transport must be an addition here, not an edit to the allocation path.
package transport

import (
	"fmt"
	"sort"
	"strings"
)

// The transport names. They are the wire contract twice over — a descriptor's
// "transport" field and a game-server record's "transport" field — so a client that has
// no module for a name must refuse the join rather than guess what the target means.
const (
	// UDP is otomo's own transport: the Gameplay Proxy carries the client's traffic,
	// and every placement is reached at the proxy's configured public address.
	UDP = "otomo-udp"

	// Photon is an external room server the client dials directly. Placement, the
	// claim and the ticket stay otomo's (design/22 §2.1); only the path is the room
	// server's.
	Photon = "photon"
)

// Port bounds for a room server's triple. A port outside them is unroutable, which is
// worse to discover at join time than at registration.
const (
	MinPort = 1
	MaxPort = 65535
)

// Ports is a room server's port triple. A room server listens on a separate port for
// each role, and a client needs all three: master to find or create a room, game for the
// room's own traffic, and name for the name service a client resolves against.
type Ports struct {
	Master int `json:"master"`
	Game   int `json:"game"`
	Name   int `json:"name"`
}

// Target is the transport-private half of a game-server record: what a server must say
// about itself for its transport to be able to describe it.
//
// otomo-udp has no target — every placement goes to the same proxy, whose address is
// this deployment's configuration — so only a record whose transport names its own
// target may carry one. Room is the room a client is admitted to when the deployment
// names one (a single-room or lobby-style server); it is opaque to otomo, like a
// descriptor's meta.
type Target struct {
	Host  string `json:"host"`
	Ports Ports  `json:"ports"`
	Room  string `json:"room,omitempty"`
}

// Address is an otomo-udp endpoint: the Gameplay Proxy's public host and UDP port.
//
// ProxyID names the proxy behind the address when the placement was bound to one from the
// proxy registry (design/39 §3). Every ticket for the placement carries the same id in its
// prx claim, and that proxy refuses a ticket naming another. It is absent for a placement
// made without the registry, which is reached at the deployment's configured address.
type Address struct {
	Address string `json:"address"`
	Port    int    `json:"port"`
	ProxyID string `json:"proxy_id,omitempty"`
}

// ProxyRef is the proxy a placement is bound to: its registry id, the public address and
// port players dial, and its region.
type ProxyRef struct {
	ID      string
	Address string
	Port    int
	Region  string
}

// endpoint returns the Address a client dials for this proxy.
func (p *ProxyRef) endpoint() *Address {
	return &Address{Address: p.Address, Port: p.Port, ProxyID: p.ID}
}

// Descriptor is what a client is told instead of an address and a port (design/22 §2.2).
//
// It describes one placement, so it is the same value for every player in it: the
// credential that admits an individual player is that player's claim, which the create
// response still carries per player in its tickets map. Endpoint is otomo-udp's shape and
// Host/Ports is a room server's, because the two targets genuinely differ; both are
// optional so a descriptor states only what its transport has.
type Descriptor struct {
	Transport string   `json:"transport"`
	Region    string   `json:"region,omitempty"`
	Endpoint  *Address `json:"endpoint,omitempty"`
	Host      string   `json:"host,omitempty"`
	Ports     *Ports   `json:"ports,omitempty"`
	Room      string   `json:"room,omitempty"`
	// HostPlayerID is the player chosen to host a p2p_host match (design 31 §2). Each
	// player compares it with its own id to learn its role; every other transport leaves
	// it out.
	HostPlayerID string            `json:"host_player_id,omitempty"`
	Proxied      bool              `json:"proxied"`
	Meta         map[string]string `json:"meta,omitempty"`
}

// Placement is what the Allocator knows about where a party landed: the placement target
// id (the claim's srv), the transport that serves it, and that transport's target from
// the server record.
type Placement struct {
	ServerID  string
	Transport string
	Target    *Target
	// HostPlayerID is the chosen host of a p2p_host room; empty for every other transport.
	HostPlayerID string
	// Proxy is the registered proxy the placement is bound to, or nil when it was made
	// without the registry. Only the proxied transports read it.
	Proxy *ProxyRef
}

// Module is one transport: the in-process half of design/22 §3.1. The joined/ended
// reporting in that contract is deliberately absent — nothing in otomo reports them for
// a transport yet, and a module that pretended to would be worse than one that does not.
type Module interface {
	// Name is the value a record and a descriptor carry.
	Name() string

	// Proxied reports whether otomo carries the traffic. It is in the descriptor so a
	// client can tell "connect to this address, otomo is in the path" from "connect to
	// this address yourself" without knowing every transport by name.
	Proxied() bool

	// ValidateTarget returns every problem with a record's target, in the order a
	// person would fix them.
	//
	// It must not read the module's configuration: Validate applies the same rules to a
	// registration before any module is configured, and it applies them with a
	// zero-value module.
	ValidateTarget(t *Target) []string

	// Describe fills the transport-specific part of the descriptor. The Registry sets
	// transport, region and proxied, so a module cannot disagree with itself about
	// which transport it is.
	Describe(p Placement) (Descriptor, error)
}

// Registry is the modules this Allocator serves, by name. It is built once at start-up
// from configuration and is read-only afterwards, so the allocation path may use one
// value from any goroutine.
type Registry struct {
	region  string
	modules map[string]Module
	names   []string
}

// NewRegistry returns a registry for modules, stamping region on every descriptor it
// builds.
//
// A duplicate module name is a wiring bug — two modules claiming one wire name would
// make which one answers depend on argument order — so it panics rather than being
// resolved silently at start-up.
// Region is the region the registry stamps on every descriptor: the Allocator's own
// (ALLOCATOR_REGION), the only one it places matches in (design/43 §3).
func (r *Registry) Region() string { return r.region }

func NewRegistry(region string, modules ...Module) *Registry {
	r := &Registry{
		region:  region,
		modules: make(map[string]Module, len(modules)),
		names:   make([]string, 0, len(modules)),
	}
	for _, m := range modules {
		if _, dup := r.modules[m.Name()]; dup {
			panic("transport: two modules are named " + m.Name())
		}
		r.modules[m.Name()] = m
		r.names = append(r.names, m.Name())
	}
	sort.Strings(r.names)
	return r
}

// Lookup returns the module a record's transport selects, defaulting an empty name to
// otomo-udp: a game server that registered before this package existed carries no
// transport on its record, and the proxy is what serves it.
func (r *Registry) Lookup(name string) (Module, bool) {
	if name == "" {
		name = UDP
	}
	m, ok := r.modules[name]
	return m, ok
}

// Descriptor answers with the connection descriptor for a placement.
//
// An unserved transport is an error rather than a fallback: a descriptor built from the
// wrong module would send a client somewhere that cannot admit it, and the failure is a
// deployment that dropped a module while servers of that transport are still registered.
func (r *Registry) Descriptor(p Placement) (Descriptor, error) {
	m, ok := r.Lookup(p.Transport)
	if !ok {
		return Descriptor{}, fmt.Errorf("transport %q is not one this allocator serves (serves: %s)", p.Transport, r.NameList())
	}
	d, err := m.Describe(p)
	if err != nil {
		return Descriptor{}, err
	}
	d.Transport = m.Name()
	d.Proxied = m.Proxied()
	if r.region != "" {
		d.Region = r.region
	}
	// A placement bound to a registered proxy is played in that proxy's region.
	if p.Proxy != nil && p.Proxy.Region != "" && m.Proxied() {
		d.Region = p.Proxy.Region
	}
	return d, nil
}

// Names returns the module names in sorted order, for a start-up log line.
func (r *Registry) Names() []string { return append([]string(nil), r.names...) }

// NameList renders Names as "otomo-udp, photon", for an error message.
func (r *Registry) NameList() string { return strings.Join(r.names, ", ") }

// Validate checks the transport half of a game-server registration: that the name is one
// this build serves, and that the module's rules for the record's target hold.
//
// Every problem is reported at once, the way OPS_SERVICE_KEY_PATHS reports an unknown
// role: a start-up that names all of them is one restart, not one per fix. The rules are
// a property of the transport's name and not of this deployment's configuration, which is
// why this needs no configured registry — that is what lets the pool validate a record
// it is about to write without being handed one.
func Validate(name string, t *Target) error {
	if name == P2PHost {
		// Not a builtin: a room is never registered, so its module's one rule is the refusal.
		return fmt.Errorf("transport %q: %s", P2PHost, p2pModule{}.ValidateTarget(t)[0])
	}
	m, ok := builtin(name)
	if !ok {
		return fmt.Errorf("transport %q is not a transport this allocator serves (accepted: %s)", name, BuiltinNames())
	}
	problems := m.ValidateTarget(t)
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("transport %q: %s", m.Name(), strings.Join(problems, ", "))
}

// BuiltinNames lists the transports this build serves, for an error a person reads.
func BuiltinNames() string { return UDP + ", " + Photon }

// builtin returns the module a name selects, from the build's own set rather than from a
// configured registry: a record's rules are a property of its transport, not of what this
// deployment happened to wire, and Validate must give the same answer in a unit test as
// in a running service.
func builtin(name string) (Module, bool) {
	switch name {
	case "", UDP:
		return udpModule{}, true
	case Photon:
		return photonModule{}, true
	}
	return nil, false
}
