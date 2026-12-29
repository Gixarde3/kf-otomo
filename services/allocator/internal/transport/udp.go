package transport

import "errors"

// udpModule is otomo's own transport: the Gameplay Proxy (design/22 §3.1). Every
// placement is reached at the same public address, which is deployment configuration, so
// the module holds that address and a game server's record names no target.
type udpModule struct {
	// address and port are the proxy's dialable endpoint, from ALLOCATOR_PUBLIC_ADDRESS
	// and ALLOCATOR_PUBLIC_PORT. Only Describe reads them: the zero value is what
	// Validate uses, and validation must not depend on configuration.
	address string
	port    int
}

// NewUDP returns the otomo-udp module for a proxy listening at address:port.
func NewUDP(address string, port int) Module { return udpModule{address: address, port: port} }

// Name is the transport's wire name.
func (udpModule) Name() string { return UDP }

// Proxied is true: the Gameplay Proxy is between a client and the game server.
func (udpModule) Proxied() bool { return true }

// ValidateTarget refuses a target on an otomo-udp record.
//
// The address a player is sent to is the proxy's, decided by this deployment, so a record
// that names its own would be a server believing it is its own transport — exactly the
// confusion this feature exists to remove. Registration is the only place that can be
// caught cheaply.
func (udpModule) ValidateTarget(t *Target) []string {
	if t == nil {
		return nil
	}
	return []string{"endpoint is not a field of an otomo-udp record: the gameplay proxy's address is this deployment's configuration"}
}

// Describe answers with the public endpoint of the proxy the placement is bound to, or,
// for a placement made without the proxy registry, the configured one.
func (m udpModule) Describe(p Placement) (Descriptor, error) {
	if p.Proxy != nil {
		return Descriptor{Endpoint: p.Proxy.endpoint()}, nil
	}
	if m.address == "" || m.port == 0 {
		return Descriptor{}, errors.New("otomo-udp is configured without a public address")
	}
	return Descriptor{Endpoint: &Address{Address: m.address, Port: m.port}}, nil
}
