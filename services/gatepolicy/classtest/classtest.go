// Package classtest is what each service's route-class guard test shares (02-ops-gates
// R26, R40): the registry check over a whole table, and the table written out for
// ci/scripts/route-classes.sh. A service's own test can only see its own table; the
// script reads them all, so it is where R40 (every bound class is served somewhere) and
// the gateway agreeing with each upstream are checked.
package classtest

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/gatepolicy"
)

// DirEnv names the directory the script collects the tables in. Unset, nothing is written.
const DirEnv = "ROUTE_CLASSES_DIR"

// Row is one route as a table states it. Method is "*" for a row that takes any method.
type Row struct {
	Method string
	Path   string
	Class  gatepolicy.Class
}

// Check fails t for every row the registry refuses, and writes the table to
// $ROUTE_CLASSES_DIR/<service>.txt when the script has set it.
func Check(t testing.TB, service string, rows []Row) {
	t.Helper()
	if len(rows) == 0 {
		t.Fatalf("%s: an empty table", service)
	}
	var b strings.Builder
	for _, r := range rows {
		if err := gatepolicy.CheckRoute(r.Method+" "+r.Path, r.Class); err != nil {
			t.Error(err)
		}
		b.WriteString(r.Method + " " + r.Path + " " + string(r.Class) + "\n")
	}
	dir := os.Getenv(DirEnv)
	if dir == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(dir, service+".txt"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Read returns the table another service's Check wrote, and skips t when the script is
// not running, because a service's own suite cannot see another module's table.
func Read(t testing.TB, service string) []Row {
	t.Helper()
	dir := os.Getenv(DirEnv)
	if dir == "" {
		t.Skipf("%s is unset: ci/scripts/route-classes.sh runs this", DirEnv)
	}
	f, err := os.Open(filepath.Join(dir, service+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var rows []Row
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 3 {
			t.Fatalf("%s.txt: %q", service, sc.Text())
		}
		rows = append(rows, Row{Method: fields[0], Path: fields[1], Class: gatepolicy.Class(fields[2])})
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatalf("%s.txt is empty", service)
	}
	return rows
}
