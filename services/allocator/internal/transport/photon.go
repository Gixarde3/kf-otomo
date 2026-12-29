package transport

import (
	"fmt"
	"net"
	"strings"
)

// photonModule is the transport for a game whose clients join an external room server.
//
// otomo places the party and mints the claim exactly as it does for otomo-udp; the
// difference is the answer. The client is given the room server's host and port triple
// and dials it itself, so no otomo process is on the wire and Proxied is false. The room
// server owns the room, otomo owns the placement.
//
// The module is stateless: everything it needs is in the server record, which is what
// lets one Allocator serve room servers and proxied servers in the same pool.
type photonModule struct{}

// NewPhoton returns the photon module.
func NewPhoton() Module { return photonModule{} }

// Name is the transport's wire name.
func (photonModule) Name() string { return Photon }

// Proxied is false: the client dials the room server directly.
func (photonModule) Proxied() bool { return false }

// ValidateTarget checks everything a room server must say about itself and returns all
// of it: a start-up is one restart, so it must not take three of them to learn three
// things.
func (photonModule) ValidateTarget(t *Target) []string {
	if t == nil {
		return []string{"endpoint is required: a room server names its host and its ports {master, game, name}"}
	}
	problems := validateHost(t.Host)
	if (t.Ports == Ports{}) {
		return append(problems, "endpoint.ports is required: master, game and name")
	}
	for _, p := range []struct {
		name string
		port int
	}{
		{"master", t.Ports.Master},
		{"game", t.Ports.Game},
		{"name", t.Ports.Name},
	} {
		if p.port < MinPort || p.port > MaxPort {
			problems = append(problems, fmt.Sprintf("endpoint.ports.%s %d must be between %d and %d", p.name, p.port, MinPort, MaxPort))
		}
	}
	return append(problems, duplicatePorts(t.Ports)...)
}

// Describe answers with the room server the placement landed on. A record without a
// target cannot describe one, which is a registration that bypassed validation rather
// than something a client can act on.
func (photonModule) Describe(p Placement) (Descriptor, error) {
	if p.Target == nil {
		return Descriptor{}, fmt.Errorf("photon placement %q has a record with no room server endpoint", p.ServerID)
	}
	return Descriptor{
		Host:  p.Target.Host,
		Ports: &Ports{Master: p.Target.Ports.Master, Game: p.Target.Ports.Game, Name: p.Target.Ports.Name},
		Room:  p.Target.Room,
	}, nil
}

// validateHost checks the room host: it must be present, must be a host and not a host
// and port (the ports are the triple), and must not be a URL. A host:port pair would
// otherwise be published to the client as a host with a trailing port in it, which fails
// at join time with a DNS error nobody can trace back to the registration.
func validateHost(host string) []string {
	switch {
	case host == "":
		return []string{"endpoint.host is required"}
	case strings.ContainsAny(host, " \t/"):
		return []string{fmt.Sprintf("endpoint.host %q must be a host name or an IP address, not a URL", host)}
	}
	if _, _, err := net.SplitHostPort(host); err == nil {
		return []string{fmt.Sprintf("endpoint.host %q must not include a port: the ports are endpoint.ports", host)}
	}
	return nil
}

// duplicatePorts reports two roles sharing a port. A room server listens on a different
// port per role, so a repeated value is a misconfigured record; it is caught here because
// a client cannot discover it at join time without trying all three.
func duplicatePorts(p Ports) []string {
	var problems []string
	for _, pair := range []struct {
		first, second         string
		firstPort, secondPort int
	}{
		{"master", "game", p.Master, p.Game},
		{"master", "name", p.Master, p.Name},
		{"game", "name", p.Game, p.Name},
	} {
		if pair.firstPort != 0 && pair.firstPort == pair.secondPort {
			problems = append(problems, fmt.Sprintf("endpoint.ports.%s and endpoint.ports.%s are both %d, but each role listens on its own port",
				pair.first, pair.second, pair.firstPort))
		}
	}
	return problems
}
