package reconciler_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/otomo-live/otomo/services/economy/internal/metrics"
)

// The alert rules and their promtool cases name series by string. This keeps those
// strings honest: every economy_* series the otomo-economy rules or their test cases mention must
// be one the service registers, so a renamed collector cannot leave an alert watching nothing.
func TestEconomyAlertsNameOnlySeriesTheServiceExports(t *testing.T) {
	exported := map[string]bool{}
	descs := make(chan *prometheus.Desc, 64)
	go func() {
		for _, c := range metrics.New().Collectors() {
			c.Describe(descs)
		}
		close(descs)
	}()
	nameRE := regexp.MustCompile(`fqName: "([a-z_]+)"`)
	for d := range descs {
		if m := nameRE.FindStringSubmatch(d.String()); m != nil {
			exported[m[1]] = true
		}
	}
	if !exported["economy_ledger_imbalance"] {
		t.Fatalf("could not read the collectors' names: %v", exported)
	}
	// The HTTP request counter is the server's, not the metrics package's (the webhook alerts
	// read it). Its name is checked in the server's source instead, so a rename still fails here.
	serverSrc, err := os.ReadFile(filepath.Join("..", "server", "server.go"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serverSrc), `Name: "economy_http_requests_total"`) {
		exported["economy_http_requests_total"] = true
	}

	dir := filepath.Join("..", "..", "..", "..", "deploy", "observability")
	seriesRE := regexp.MustCompile(`\beconomy_[a-z_]+`)
	rulesSeen := 0
	for _, file := range []string{"alerts.yml", "alerts_test.yml"} {
		raw, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		text := strings.ReplaceAll(string(raw), "\r\n", "\n")
		if file == "alerts.yml" {
			start := strings.Index(text, "- name: otomo-economy")
			if start < 0 {
				t.Fatal("alerts.yml has no otomo-economy group")
			}
			text = text[start:]
			if next := strings.Index(text[1:], "\n  - name: "); next >= 0 {
				text = text[:next+1]
			}
		}
		for _, name := range seriesRE.FindAllString(text, -1) {
			rulesSeen++
			if !exported[name] {
				t.Errorf("%s names %s, which the economy service does not export", file, name)
			}
		}
	}
	if rulesSeen < 10 {
		t.Errorf("only %d economy_* mentions found in the alert files; the group moved?", rulesSeen)
	}
}
