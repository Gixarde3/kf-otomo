package transport

import (
	"encoding/json"
	"strings"
	"testing"
)

// testRegistry is both modules wired the way main wires them, so a descriptor test reads
// the same path a running Allocator takes.
func testRegistry() *Registry {
	return NewRegistry("ap-southeast-1",
		NewUDP("play.example.com", 27000),
		NewPhoton(),
	)
}

// TestDescriptorPerTransport pins the JSON of both answers. The shapes are the contract a
// client's connector is written against, so they are asserted as text rather than as a
// struct: a field renamed or a tag dropped has to fail here.
func TestDescriptorPerTransport(t *testing.T) {
	cases := []struct {
		name      string
		placement Placement
		want      string
	}{
		{
			name:      "otomo-udp, the proxy's public endpoint",
			placement: Placement{ServerID: "gs-1"},
			want:      `{"transport":"otomo-udp","region":"ap-southeast-1","endpoint":{"address":"play.example.com","port":27000},"proxied":true}`,
		},
		{
			name: "photon, the room server dialled directly",
			placement: Placement{
				ServerID:  "room-sg-1",
				Transport: Photon,
				Target: &Target{
					Host:  "sg.rooms.example.com",
					Ports: Ports{Master: 5055, Game: 5056, Name: 5058},
					Room:  "kf-8f21",
				},
			},
			want: `{"transport":"photon","region":"ap-southeast-1","host":"sg.rooms.example.com","ports":{"master":5055,"game":5056,"name":5058},"room":"kf-8f21","proxied":false}`,
		},
		{
			name: "photon without a named room",
			placement: Placement{
				ServerID:  "room-sg-1",
				Transport: Photon,
				Target:    &Target{Host: "sg.rooms.example.com", Ports: Ports{Master: 5055, Game: 5056, Name: 5058}},
			},
			want: `{"transport":"photon","region":"ap-southeast-1","host":"sg.rooms.example.com","ports":{"master":5055,"game":5056,"name":5058},"proxied":false}`,
		},
	}

	r := testRegistry()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := r.Descriptor(tc.placement)
			if err != nil {
				t.Fatalf("Descriptor: %v", err)
			}
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("marshal descriptor: %v", err)
			}
			if string(raw) != tc.want {
				t.Errorf("descriptor =\n%s\nwant\n%s", raw, tc.want)
			}
		})
	}
}

// TestDescriptorWithoutRegion checks the one optional field: a registry with no region
// leaves the key out entirely, which is what "region missing = default" means to a client.
func TestDescriptorWithoutRegion(t *testing.T) {
	r := NewRegistry("", NewUDP("play.example.com", 27000), NewPhoton())
	got, err := r.Descriptor(Placement{ServerID: "gs-1"})
	if err != nil {
		t.Fatalf("Descriptor: %v", err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal descriptor: %v", err)
	}
	if strings.Contains(string(raw), "region") {
		t.Errorf("descriptor carries a region with none configured: %s", raw)
	}
}

// TestDescriptorRefusesAnUnservedTransport covers the wiring fault: a record naming a
// transport this build does not serve must be an error, not a descriptor that sends the
// client nowhere.
func TestDescriptorRefusesAnUnservedTransport(t *testing.T) {
	_, err := testRegistry().Descriptor(Placement{ServerID: "gs-1", Transport: "webrtc"})
	if err == nil {
		t.Fatal("Descriptor accepted an unserved transport")
	}
	if !strings.Contains(err.Error(), "webrtc") || !strings.Contains(err.Error(), UDP) || !strings.Contains(err.Error(), Photon) {
		t.Errorf("error does not name the transport and the served ones: %v", err)
	}
}

// TestDescriptorRefusesAPhotonPlacementWithNoTarget covers the record shape validation
// exists to prevent. It is reachable only from a row written by a build that did not
// validate, and answering it with a host-less descriptor would be worse than failing.
func TestDescriptorRefusesAPhotonPlacementWithNoTarget(t *testing.T) {
	_, err := testRegistry().Descriptor(Placement{ServerID: "room-sg-1", Transport: Photon})
	if err == nil {
		t.Fatal("Descriptor accepted a photon placement with no room server")
	}
	if !strings.Contains(err.Error(), "room-sg-1") {
		t.Errorf("error does not name the server: %v", err)
	}
}

// TestNewRegistryRefusesADuplicateName checks the one wiring mistake that would make the
// answer depend on argument order.
func TestNewRegistryRefusesADuplicateName(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("NewRegistry accepted two modules with one name")
		}
	}()
	NewRegistry("default", NewPhoton(), NewPhoton())
}

// TestValidate pins every rule a registration can break, and the wording a game server's
// operator has to act on. The rules are what pool.ValidateRegistration applies, so this is
// also the refusal a Photon-shaped record gets at start-up.
func TestValidate(t *testing.T) {
	valid := Ports{Master: 5055, Game: 5056, Name: 5058}

	cases := []struct {
		name      string
		transport string
		target    *Target
		want      []string
	}{
		{
			name:      "otomo-udp names no target",
			transport: "",
			want:      nil,
		},
		{
			name:      "otomo-udp by name names no target",
			transport: UDP,
			want:      nil,
		},
		{
			name:      "a photon record with host and ports",
			transport: Photon,
			target:    &Target{Host: "sg.rooms.example.com", Ports: valid},
			want:      nil,
		},
		{
			name:      "an unknown transport",
			transport: "webrtc",
			want:      []string{`transport "webrtc" is not a transport this allocator serves (accepted: otomo-udp, photon)`},
		},
		{
			name:      "a photon record with no endpoint",
			transport: Photon,
			want: []string{
				`transport "photon": endpoint is required: a room server names its host and its ports {master, game, name}`,
			},
		},
		{
			name:      "a photon record with no ports",
			transport: Photon,
			target:    &Target{Host: "sg.rooms.example.com"},
			want: []string{
				`transport "photon": endpoint.ports is required: master, game and name`,
			},
		},
		{
			name:      "a photon record with one missing port",
			transport: Photon,
			target:    &Target{Host: "sg.rooms.example.com", Ports: Ports{Master: 5055, Name: 5058}},
			want: []string{
				`transport "photon": endpoint.ports.game 0 must be between 1 and 65535`,
			},
		},
		{
			name:      "a photon record with an out-of-range port",
			transport: Photon,
			target:    &Target{Host: "sg.rooms.example.com", Ports: Ports{Master: 5055, Game: 70000, Name: 5058}},
			want: []string{
				`transport "photon": endpoint.ports.game 70000 must be between 1 and 65535`,
			},
		},
		{
			name:      "a photon record with no host",
			transport: Photon,
			target:    &Target{Ports: valid},
			want: []string{
				`transport "photon": endpoint.host is required`,
			},
		},
		{
			name:      "a photon record whose host carries a port",
			transport: Photon,
			target:    &Target{Host: "sg.rooms.example.com:5055", Ports: valid},
			want: []string{
				`transport "photon": endpoint.host "sg.rooms.example.com:5055" must not include a port: the ports are endpoint.ports`,
			},
		},
		{
			name:      "a photon record whose host is a URL",
			transport: Photon,
			target:    &Target{Host: "udp://sg.rooms.example.com", Ports: valid},
			want: []string{
				`transport "photon": endpoint.host "udp://sg.rooms.example.com" must be a host name or an IP address, not a URL`,
			},
		},
		{
			name:      "a photon record with two roles on one port",
			transport: Photon,
			target:    &Target{Host: "sg.rooms.example.com", Ports: Ports{Master: 5055, Game: 5056, Name: 5055}},
			want: []string{
				`transport "photon": endpoint.ports.master and endpoint.ports.name are both 5055, but each role listens on its own port`,
			},
		},
		{
			name:      "an otomo-udp record that names a target",
			transport: UDP,
			target:    &Target{Host: "sg.rooms.example.com", Ports: valid},
			want: []string{
				`transport "otomo-udp": endpoint is not a field of an otomo-udp record: the gameplay proxy's address is this deployment's configuration`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(tc.transport, tc.target)
			if len(tc.want) == 0 {
				if err != nil {
					t.Fatalf("Validate(%q) rejected a valid record: %v", tc.transport, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate(%q) accepted an invalid record", tc.transport)
			}
			if got := err.Error(); got != tc.want[0] {
				t.Errorf("error =\n%s\nwant\n%s", got, tc.want[0])
			}
		})
	}
}

// TestValidateReportsEveryPortProblemAtOnce is the start-up promise: a record with three
// bad ports names all three, so one restart fixes them, in the style of
// OPS_SERVICE_KEY_PATHS.
func TestValidateReportsEveryPortProblemAtOnce(t *testing.T) {
	err := Validate(Photon, &Target{
		Host:  "sg.rooms.example.com",
		Ports: Ports{Master: 0, Game: 70000, Name: -1},
	})
	if err == nil {
		t.Fatal("Validate accepted three invalid ports")
	}
	for _, want := range []string{
		"endpoint.ports.master 0 must be between 1 and 65535",
		"endpoint.ports.game 70000 must be between 1 and 65535",
		"endpoint.ports.name -1 must be between 1 and 65535",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not report %q: %v", want, err)
		}
	}
}

// TestABoundPlacementIsDescribedWithItsProxy: otomo-udp and p2p_host describe a placement
// bound to a registered proxy with that proxy's endpoint, id and region; an unbound one
// keeps the configured endpoint and the Allocator's region.
func TestABoundPlacementIsDescribedWithItsProxy(t *testing.T) {
	r := NewRegistry("default", NewUDP("play.example.com", 27000), NewP2PHost("play.example.com", 27000), NewPhoton())
	ref := &ProxyRef{ID: "proxy-b", Address: "203.0.113.8", Port: 27002, Region: "eu-west"}

	d, err := r.Descriptor(Placement{ServerID: "gs-1", Transport: UDP, Proxy: ref})
	if err != nil {
		t.Fatal(err)
	}
	if d.Endpoint == nil || *d.Endpoint != (Address{Address: "203.0.113.8", Port: 27002, ProxyID: "proxy-b"}) || d.Region != "eu-west" {
		t.Errorf("otomo-udp descriptor = %+v endpoint %+v", d, d.Endpoint)
	}
	room := "room-0123456789abcdef0123456789abcdef"
	d, err = r.Descriptor(Placement{ServerID: room, Transport: P2PHost, HostPlayerID: "h", Proxy: ref})
	if err != nil {
		t.Fatal(err)
	}
	if d.Endpoint == nil || d.Endpoint.ProxyID != "proxy-b" || d.Endpoint.Port != 27002 || d.Room != room {
		t.Errorf("p2p_host descriptor = %+v endpoint %+v", d, d.Endpoint)
	}

	d, err = r.Descriptor(Placement{ServerID: "gs-1", Transport: UDP})
	if err != nil {
		t.Fatal(err)
	}
	if d.Endpoint == nil || *d.Endpoint != (Address{Address: "play.example.com", Port: 27000}) || d.Region != "default" {
		t.Errorf("unbound descriptor = %+v endpoint %+v", d, d.Endpoint)
	}
}
