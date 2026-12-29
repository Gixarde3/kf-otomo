package pool

import (
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/allocator/internal/transport"
)

// testRoomServer is a Photon-shaped record: a host and a port triple, and no internal_addr
// because the Gameplay Proxy is not in its path.
func testRoomServer() Registration {
	return Registration{
		ServerID:  "room-sg-1",
		Capacity:  8,
		Transport: transport.Photon,
		Endpoint: &transport.Target{
			Host:  "sg.rooms.example.com",
			Ports: transport.Ports{Master: 5055, Game: 5056, Name: 5058},
			Room:  "kf-8f21",
		},
	}
}

// TestValidateRegistrationAcceptsAPhotonRecord is the pairing the transport field exists
// for: a room server registers with no internal_addr, because nothing on otomo's side
// dials it, and is otherwise allocated exactly like a proxied server.
func TestValidateRegistrationAcceptsAPhotonRecord(t *testing.T) {
	if err := ValidateRegistration(testRoomServer()); err != nil {
		t.Fatalf("ValidateRegistration rejected a room server: %v", err)
	}
}

// TestValidateRegistrationRefusesABadPhotonRecord is the refusal at start-up the feature
// asks for: a record whose ports are missing or out of range never reaches the pool, so a
// player never discovers it at join time. Every problem is in one answer.
func TestValidateRegistrationRefusesABadPhotonRecord(t *testing.T) {
	cases := []struct {
		name string
		reg  Registration
		want []string
	}{
		{
			name: "no endpoint at all",
			reg:  Registration{ServerID: "room-sg-1", Capacity: 8, Transport: transport.Photon},
			want: []string{"endpoint is required"},
		},
		{
			name: "a port out of range",
			reg: func() Registration {
				reg := testRoomServer()
				reg.Endpoint.Ports.Game = 70000
				return reg
			}(),
			want: []string{"endpoint.ports.game 70000 must be between 1 and 65535"},
		},
		{
			name: "two problems at once",
			reg: func() Registration {
				reg := testRoomServer()
				reg.Endpoint.Host = ""
				reg.Endpoint.Ports.Name = 0
				return reg
			}(),
			want: []string{"endpoint.host is required", "endpoint.ports.name 0 must be between 1 and 65535"},
		},
		{
			name: "an otomo-udp record that names an endpoint",
			reg: Registration{
				ServerID:     "gs-1",
				InternalAddr: "10.0.0.1:27015",
				Capacity:     8,
				Endpoint:     testRoomServer().Endpoint,
			},
			want: []string{"endpoint is not a field of an otomo-udp record"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateRegistration(tc.reg)
			if err == nil {
				t.Fatal("ValidateRegistration accepted an invalid record")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error does not report %q: %v", want, err)
				}
			}
		})
	}
}

// TestValidateRegistrationRefusesAnUnknownTransport is the OPS_SERVICE_KEY_PATHS
// behaviour applied to transports: an unknown name is refused, and the message says which
// names the build accepts, so a typo is a one-line fix rather than a search.
func TestValidateRegistrationRefusesAnUnknownTransport(t *testing.T) {
	reg := testRoomServer()
	reg.Transport = "webrtc"

	err := ValidateRegistration(reg)
	if err == nil {
		t.Fatal("ValidateRegistration accepted an unknown transport")
	}
	want := `transport "webrtc" is not a transport this allocator serves (accepted: otomo-udp, photon)`
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error does not name the accepted transports:\ngot  %v\nwant %q", err, want)
	}
}

// TestValidateRegistrationKeepsItsUDPRules checks the prohibition on the other side: the
// otomo-udp path is unchanged, so a record with no internal_addr is still refused and the
// message still names the field.
func TestValidateRegistrationKeepsItsUDPRules(t *testing.T) {
	reg := Registration{ServerID: "gs-1", Capacity: 8}
	err := ValidateRegistration(reg)
	if err == nil {
		t.Fatal("ValidateRegistration accepted an otomo-udp record with no internal_addr")
	}
	if !strings.Contains(err.Error(), "internal_addr") {
		t.Errorf("error does not name internal_addr: %v", err)
	}
}
