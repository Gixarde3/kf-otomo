package main

import (
	"os"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
)

// TestRoutePolicyDocListsEveryRoute keeps ROUTE-POLICY.md's "Routes as implemented" table
// and BuildRoutes in step in both directions: every route has a row naming its method,
// pattern, upstream, group and minimum role, and every row is a route. A row added to one
// and not the other, or stranded outside the table, fails here.
func TestRoutePolicyDocListsEveryRoute(t *testing.T) {
	raw, err := os.ReadFile("ROUTE-POLICY.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	start := strings.Index(doc, "## Routes as implemented")
	if start < 0 {
		t.Fatal("ROUTE-POLICY.md has no 'Routes as implemented' section")
	}
	// Anything table-shaped before the section heading is a row stranded outside it.
	if before := doc[:start]; strings.Contains(before, "| POST |") || strings.HasPrefix(strings.TrimSpace(before), "|") {
		t.Error("route rows appear above the 'Routes as implemented' section")
	}

	type row struct{ method, pattern, upstream, group, role string }
	var docRows []row
	// The section ends at the next heading; later sections hold their own tables.
	section := doc[start:]
	if end := strings.Index(section[len("## Routes as implemented"):], "\n## "); end >= 0 {
		section = section[:len("## Routes as implemented")+end]
	}
	for _, line := range strings.Split(section, "\n") {
		cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		if len(cells) < 5 || !strings.HasPrefix(strings.TrimSpace(cells[1]), "`") {
			continue
		}
		docRows = append(docRows, row{
			method:   strings.TrimSpace(cells[0]),
			pattern:  strings.Trim(strings.TrimSpace(cells[1]), "`"),
			upstream: strings.TrimSpace(cells[2]),
			group:    strings.ToLower(strings.TrimSpace(cells[3])),
			role:     strings.TrimSpace(cells[4]),
		})
	}

	var want []row
	for _, r := range router.BuildRoutes() {
		role := "-"
		if r.MinRole != 0 {
			role = r.MinRole.String()
		}
		want = append(want, row{r.Method, r.Pattern, r.Upstream, strings.ToLower(r.Group.String()), role})
	}

	if len(docRows) != len(want) {
		t.Errorf("doc has %d route rows, BuildRoutes has %d", len(docRows), len(want))
	}
	for i, w := range want {
		if i >= len(docRows) {
			break
		}
		if docRows[i] != w {
			t.Errorf("row %d: doc %+v, table %+v", i, docRows[i], w)
		}
	}
}

// docSectionRows reads the five-column route rows of one "## " section of ROUTE-POLICY.md.
func docSectionRows(t *testing.T, heading string) [][5]string {
	t.Helper()
	raw, err := os.ReadFile("ROUTE-POLICY.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := strings.ReplaceAll(string(raw), "\r\n", "\n")
	start := strings.Index(doc, "\n## "+heading+"\n")
	if start < 0 {
		t.Fatalf("ROUTE-POLICY.md has no %q section", heading)
	}
	section := doc[start+1:]
	if end := strings.Index(section[3:], "\n## "); end >= 0 {
		section = section[:3+end]
	}
	var rows [][5]string
	for _, line := range strings.Split(section, "\n") {
		cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		if len(cells) < 5 || !strings.HasPrefix(strings.TrimSpace(cells[1]), "`") {
			continue
		}
		rows = append(rows, [5]string{
			strings.TrimSpace(cells[0]), strings.Trim(strings.TrimSpace(cells[1]), "`"),
			strings.TrimSpace(cells[2]), strings.ToLower(strings.TrimSpace(cells[3])), strings.TrimSpace(cells[4]),
		})
	}
	return rows
}

// TestRoutePolicyDocListsSelfAndRelayRoutes holds the environment routes to the same
// standard as the main table: a row for each, in both directions.
func TestRoutePolicyDocListsSelfAndRelayRoutes(t *testing.T) {
	check := func(heading string, routes []router.Route, role func(router.Route) string) {
		t.Helper()
		rows := docSectionRows(t, heading)
		if len(rows) != len(routes) {
			t.Fatalf("%s: doc has %d rows, code has %d routes", heading, len(rows), len(routes))
		}
		for i, r := range routes {
			want := [5]string{r.Method, r.Pattern, r.Upstream, strings.ToLower(r.Group.String()), role(r)}
			if rows[i] != want {
				t.Errorf("%s row %d: doc %v, code %v", heading, i, rows[i], want)
			}
		}
	}
	check("Self-description routes", router.LocalRoutes(), func(r router.Route) string { return r.MinRole.String() })
	// A relay row has no role of its own: the far side decides, by the row the stripped
	// path matches. The doc says so in the role column.
	check("Environment relay routes", router.RelayRoutes(), func(router.Route) string { return "per upstream row" })
	check("Federation routes", router.FederationRoutes(), func(r router.Route) string {
		if r.Pattern == router.FederationRelayPattern {
			return "viewer, then a role in the member's jurisdiction"
		}
		return r.MinRole.String()
	})
}
