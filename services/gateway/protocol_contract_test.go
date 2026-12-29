package main

// The protocol reference (docs/reference/protocol/openapi.yaml) against the code. The spec is
// what a team writing an SDK for another engine reads, so it must say what this gateway serves:
//
//   - every row of BuildRoutes is described, and every operation is served by the row it names,
//     with that row's upstream, class, rate-limit bucket, body cap and token;
//   - with the route tables the upstreams write (ci/scripts/protocol-contract.sh), every
//     upstream route that resolves through this gateway is an operation, and no operation names
//     a route its upstream does not have;
//   - every schema that names a Go type has that type's JSON field names;
//   - every error code an operation lists is in the catalogue, the catalogue's codes are in the
//     code, the user-facing error page names no code the catalogue lacks, and the generated
//     error page is current.
//
// PROTOCOL_UPDATE=1 go test -run TestProtocolErrorsPage regenerates docs/reference/protocol/errors.md.

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	"gateway/gateway/internal/config"
	"gateway/gateway/internal/router"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gatepolicy/classtest"
)

const (
	repoRoot       = "../.."
	specFile       = repoRoot + "/docs/reference/protocol/openapi.yaml"
	errorsPageFile = repoRoot + "/docs/reference/protocol/errors.md"
	userErrorsFile = repoRoot + "/docs/reference/errors.md"
	// protocolRoutesEnv names the directory the upstreams' player route tables are written to.
	protocolRoutesEnv = "PROTOCOL_ROUTES_DIR"
)

var specMethods = []string{"get", "put", "post", "delete", "patch", "head", "options"}

type specOp struct {
	method string // upper case
	path   string
	op     map[string]any
}

func (o specOp) String() string { return o.method + " " + o.path }

var (
	specOnce sync.Once
	specDoc  map[string]any
	specErr  error
)

func loadSpec(t *testing.T) map[string]any {
	t.Helper()
	specOnce.Do(func() {
		raw, err := os.ReadFile(specFile)
		if err != nil {
			specErr = err
			return
		}
		specErr = yaml.Unmarshal(raw, &specDoc)
	})
	if specErr != nil {
		t.Fatalf("%s: %v", specFile, specErr)
	}
	return specDoc
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func specOps(t *testing.T) []specOp {
	t.Helper()
	var ops []specOp
	for path, item := range asMap(loadSpec(t)["paths"]) {
		for _, m := range specMethods {
			if op := asMap(asMap(item)[m]); op != nil {
				ops = append(ops, specOp{method: strings.ToUpper(m), path: path, op: op})
			}
		}
	}
	sort.Slice(ops, func(i, j int) bool { return ops[i].String() < ops[j].String() })
	if len(ops) == 0 {
		t.Fatal("the spec has no operations")
	}
	return ops
}

// gatewayMux is the route table on a ServeMux, so a request resolves to the row the real
// gateway would pick.
func gatewayMux() (*http.ServeMux, map[string]router.Route) {
	mux := http.NewServeMux()
	rows := map[string]router.Route{}
	for _, r := range router.BuildRoutes() {
		mux.Handle(r.MuxPattern(), http.NotFoundHandler())
		rows[r.MuxPattern()] = r
	}
	mux.Handle("/", http.NotFoundHandler())
	return mux, rows
}

var pathParam = regexp.MustCompile(`\{[^}]+\}`)

// resolve returns the gateway row pattern a request for method and path (with {params})
// lands on.
func resolve(mux *http.ServeMux, method, path string) string {
	req := httptest.NewRequest(method, pathParam.ReplaceAllString(path, "p1"), nil)
	_, pattern := mux.Handler(req)
	return pattern
}

// bucketOf is the limiter registerRoutes gives a row.
func bucketOf(pattern string) string {
	switch {
	case providerPatterns[pattern]:
		return "provider"
	case loginPatterns[pattern]:
		return "login"
	case matchPatterns[pattern]:
		return "match"
	case telemetryPatterns[pattern]:
		return "telemetry"
	}
	return "general"
}

// defaultConfig is config.Load with only the required variables set, for the default limits.
func defaultConfig(t *testing.T) *config.Config {
	t.Helper()
	for k, v := range map[string]string{
		"GATEWAY_LISTEN_ADDR":     ":8080",
		"GATEWAY_METRICS_ADDR":    ":9090",
		"GATEWAY_PLAYER_JWKS_URL": "http://auth.invalid/.well-known/jwks.json",
		"GATEWAY_PLAYER_ISSUER":   "https://auth.invalid",
		"GATEWAY_PLAYER_AUDIENCE": "player",
		"GATEWAY_STAFF_JWKS_URL":  "http://staff.invalid/.well-known/jwks.json",
		"GATEWAY_STAFF_ISSUER":    "https://staff.invalid",
		"GATEWAY_STAFF_AUDIENCE":  "staff",
	} {
		t.Setenv(k, v)
	}
	for _, k := range []string{"RATE_LIMIT", "LOGIN_RATE_LIMIT", "PROVIDER_RATE_LIMIT", "MATCH_RATE_LIMIT", "TELEMETRY_RATE_LIMIT"} {
		t.Setenv("GATEWAY_"+k+"_RPS", "")
		t.Setenv("GATEWAY_"+k+"_BURST", "")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load with the required variables: %v", err)
	}
	return cfg
}

func gatewayGated(class string) bool {
	c := gatepolicy.Class(class)
	return !gatepolicy.NeverGated(c) && c != gatepolicy.ClassAuthRefresh
}

func securitySchemes(op map[string]any) []string {
	var names []string
	for _, req := range asList(op["security"]) {
		for name := range asMap(req) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func intOf(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		return int64(n), true
	}
	return 0, false
}

// TestProtocolSpecCoversRouteTable holds the spec to BuildRoutes in both directions.
func TestProtocolSpecCoversRouteTable(t *testing.T) {
	mux, rows := gatewayMux()
	cfg := defaultConfig(t)
	limits := map[string][2]int{
		"general":   {cfg.RateLimitRPS, cfg.RateLimitBurst},
		"login":     {cfg.LoginRateLimitRPS, cfg.LoginRateLimitBurst},
		"provider":  {cfg.ProviderRateLimitRPS, cfg.ProviderRateLimitBurst},
		"match":     {cfg.MatchRateLimitRPS, cfg.MatchRateLimitBurst},
		"telemetry": {cfg.TelemetryRateLimitRPS, cfg.TelemetryRateLimitBurst},
	}
	covered := map[string]int{}
	ids := map[string]string{}

	for _, o := range specOps(t) {
		op := o.op
		if id := asString(op["operationId"]); id == "" {
			t.Errorf("%s: no operationId", o)
		} else if prev, dup := ids[id]; dup {
			t.Errorf("%s: operationId %q is also %s", o, id, prev)
		} else {
			ids[id] = o.String()
		}

		named := asString(op["x-otomo-gateway-route"])
		row, ok := rows[named]
		if !ok {
			t.Errorf("%s: x-otomo-gateway-route %q is not a row of BuildRoutes", o, named)
			continue
		}
		if got := resolve(mux, o.method, o.path); got != named {
			t.Errorf("%s: names gateway row %q, but the gateway serves it with %q", o, named, got)
			continue
		}
		covered[named]++

		if got := asString(op["x-otomo-upstream"]); got != row.Upstream {
			t.Errorf("%s: x-otomo-upstream %q, the row's upstream is %q", o, got, row.Upstream)
		}
		if got := asString(op["x-otomo-class"]); got != row.Class {
			t.Errorf("%s: x-otomo-class %q, the row's class is %q", o, got, row.Class)
		}
		if row.Stream != (op["x-otomo-stream"] == true) {
			t.Errorf("%s: x-otomo-stream must be %v", o, row.Stream)
		}

		rl := asMap(op["x-otomo-rate-limit"])
		bucket := bucketOf(row.Pattern)
		if got := asString(rl["bucket"]); got != bucket {
			t.Errorf("%s: rate-limit bucket %q, the gateway uses %q", o, got, bucket)
		} else {
			rps, _ := intOf(rl["rps"])
			burst, _ := intOf(rl["burst"])
			if want := limits[bucket]; int(rps) != want[0] || int(burst) != want[1] {
				t.Errorf("%s: rate limit %d rps / burst %d, the %s default is %d / %d", o, rps, burst, bucket, want[0], want[1])
			}
		}

		if o.method != http.MethodGet && o.method != http.MethodHead {
			want := row.MaxBody
			if want == 0 {
				want = router.DefaultMaxBody
			}
			if got, ok := intOf(op["x-otomo-max-body"]); !ok || got != want {
				t.Errorf("%s: x-otomo-max-body %v, the gateway caps at %d", o, op["x-otomo-max-body"], want)
			}
		}

		token := asString(op["x-otomo-token"])
		checkedBy := asString(op["x-otomo-token-checked-by"])
		schemes := securitySchemes(op)
		switch row.Group {
		case router.GroupPlayer:
			if token != "player" || checkedBy != "gateway" || !slices.Equal(schemes, []string{"playerBearer"}) {
				t.Errorf("%s: a player row: want x-otomo-token player, checked by gateway, security playerBearer; got %q, %q, %v", o, token, checkedBy, schemes)
			}
		case router.GroupStaff:
			if token != "staff" || checkedBy != "gateway" || !slices.Equal(schemes, []string{"staffBearer"}) {
				t.Errorf("%s: a staff row: want x-otomo-token staff, checked by gateway, security staffBearer; got %q, %q, %v", o, token, checkedBy, schemes)
			}
		case router.GroupPublic:
			switch token {
			case "none":
				if len(schemes) != 0 || checkedBy != "" {
					t.Errorf("%s: a public route with x-otomo-token none has security %v, checked by %q", o, schemes, checkedBy)
				}
			case "player":
				if checkedBy != "upstream" || !slices.Equal(schemes, []string{"playerBearer"}) {
					t.Errorf("%s: public at the gateway, so the upstream checks its player token: want checked by upstream and playerBearer; got %q, %v", o, checkedBy, schemes)
				}
			default:
				t.Errorf("%s: a public row takes x-otomo-token none or player, not %q", o, token)
			}
		}

		responses := asMap(op["responses"])
		need := []string{"429", "502"}
		if checkedBy == "gateway" {
			need = append(need, "401")
		}
		if gatewayGated(row.Class) {
			need = append(need, "426", "503")
		}
		if o.method != http.MethodGet && o.method != http.MethodHead {
			need = append(need, "413")
		}
		hasSuccess := false
		for status := range responses {
			if strings.HasPrefix(status, "2") || strings.HasPrefix(status, "3") {
				hasSuccess = true
			}
		}
		if !hasSuccess {
			t.Errorf("%s: no 2xx or 3xx response", o)
		}
		for _, s := range need {
			if _, ok := responses[s]; !ok {
				t.Errorf("%s: the gateway can answer %s here and the spec lists no %s response", o, s, s)
			}
		}
		for _, e := range asList(op["x-otomo-errors"]) {
			status, _ := intOf(asMap(e)["status"])
			if _, ok := responses[strconv.FormatInt(status, 10)]; !ok {
				t.Errorf("%s: x-otomo-errors lists %d %s, and responses has no %d", o, status, asString(asMap(e)["code"]), status)
			}
		}
	}

	// A prefix row that forwards no route of its upstream is listed, with why it exists, in
	// x-otomo-unlisted-rows; every other row serves at least one operation.
	unlisted := asMap(loadSpec(t)["x-otomo-unlisted-rows"])
	for row := range unlisted {
		if _, ok := rows[row]; !ok {
			t.Errorf("x-otomo-unlisted-rows: %q is not a row of BuildRoutes", row)
		}
	}
	for _, r := range router.BuildRoutes() {
		_, isUnlisted := unlisted[r.MuxPattern()]
		switch {
		case isUnlisted && covered[r.MuxPattern()] > 0:
			t.Errorf("gateway row %q serves %d operations, so it is not unlisted", r.MuxPattern(), covered[r.MuxPattern()])
		case !isUnlisted && covered[r.MuxPattern()] == 0:
			t.Errorf("gateway row %q (upstream %s) has no operation in %s", r.MuxPattern(), r.Upstream, specFile)
		}
	}
}

// readPlayerTable reads one upstream's "METHOD PATH" lines, written by its protocol test.
func readPlayerTable(t *testing.T, dir, service string) [][2]string {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, service+".player.txt"))
	if err != nil {
		t.Fatalf("%v: was %s's protocol route test renamed?", err, service)
	}
	defer f.Close()
	var rows [][2]string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 2 {
			t.Fatalf("%s.player.txt: %q", service, sc.Text())
		}
		rows = append(rows, [2]string{fields[0], fields[1]})
	}
	if len(rows) == 0 {
		t.Fatalf("%s.player.txt is empty", service)
	}
	return rows
}

// TestProtocolSpecMatchesUpstreamTables is the half of the check that needs the upstreams'
// own tables, which are in other modules: ci/scripts/protocol-contract.sh writes them first.
// A prefix row of this gateway (Session's, Auth's, Economy's, the Matchmaker's) forwards
// whatever is beneath it, so the spec's operations under it are held to the upstream's table.
func TestProtocolSpecMatchesUpstreamTables(t *testing.T) {
	dir := os.Getenv(protocolRoutesEnv)
	if dir == "" {
		t.Skipf("%s is unset: ci/scripts/protocol-contract.sh runs this", protocolRoutesEnv)
	}
	t.Setenv(classtest.DirEnv, dir)
	mux, rows := gatewayMux()

	tables := map[string][][2]string{}
	for _, svc := range []string{"session", "auth"} {
		for _, r := range classtest.Read(t, svc) {
			tables[svc] = append(tables[svc], [2]string{r.Method, r.Path})
		}
	}
	for _, svc := range []string{"economy", "matchmaker", "telemetry", "chat"} {
		tables[svc] = readPlayerTable(t, dir, svc)
	}

	inSpec := map[string]bool{}
	for _, o := range specOps(t) {
		inSpec[o.String()] = true
	}
	served := map[string]map[string]bool{}
	for svc, table := range tables {
		served[svc] = map[string]bool{}
		n := 0
		for _, r := range table {
			if r[0] == "*" {
				t.Errorf("%s: a route with no method, %s, cannot be checked", svc, r[1])
				continue
			}
			row, ok := rows[resolve(mux, r[0], r[1])]
			if !ok || row.Upstream != svc {
				continue // a staff, internal or JWKS route: not served through this gateway
			}
			n++
			key := r[0] + " " + r[1]
			served[svc][key] = true
			if !inSpec[key] {
				t.Errorf("%s serves %s through this gateway (row %q) and the spec does not describe it", svc, key, row.MuxPattern())
			}
		}
		if n == 0 {
			t.Errorf("no %s route resolved through this gateway", svc)
		}
	}
	for _, o := range specOps(t) {
		svc := asString(o.op["x-otomo-upstream"])
		if s, ok := served[svc]; ok && !s[o.String()] {
			t.Errorf("%s: the spec says %s serves it, and %s's route table has no such route", o, svc, svc)
		}
	}
}

// --- Go types ---

type jsonField struct {
	name      string
	omitempty bool
}

type goPackage struct {
	types   map[string]*ast.StructType
	marshal map[string]bool // types with their own MarshalJSON
}

var (
	pkgMu    sync.Mutex
	pkgCache = map[string]*goPackage{}
)

func parsePackage(dir string) (*goPackage, error) {
	pkgMu.Lock()
	defer pkgMu.Unlock()
	if p, ok := pkgCache[dir]; ok {
		return p, nil
	}
	entries, err := os.ReadDir(filepath.Join(repoRoot, dir))
	if err != nil {
		return nil, err
	}
	p := &goPackage{types: map[string]*ast.StructType{}, marshal: map[string]bool{}}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(repoRoot, dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok {
						if st, ok := ts.Type.(*ast.StructType); ok {
							p.types[ts.Name.Name] = st
						}
					}
				}
			case *ast.FuncDecl:
				if d.Recv != nil && d.Name.Name == "MarshalJSON" && len(d.Recv.List) == 1 {
					p.marshal[receiverName(d.Recv.List[0].Type)] = true
				}
			}
		}
	}
	pkgCache[dir] = p
	return p, nil
}

func receiverName(e ast.Expr) string {
	if s, ok := e.(*ast.StarExpr); ok {
		e = s.X
	}
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// structFields is what encoding/json writes for the struct, for the cases the spec annotates:
// exported fields, json tags, and untagged embedded structs of the same package inlined.
func structFields(p *goPackage, typeName string, depth int) ([]jsonField, error) {
	if depth > 8 {
		return nil, fmt.Errorf("%s: embedding too deep", typeName)
	}
	st, ok := p.types[typeName]
	if !ok {
		return nil, fmt.Errorf("no struct type %s", typeName)
	}
	if p.marshal[typeName] {
		return nil, fmt.Errorf("%s has its own MarshalJSON", typeName)
	}
	var out []jsonField
	for _, f := range st.Fields.List {
		tag := ""
		if f.Tag != nil {
			raw, err := strconv.Unquote(f.Tag.Value)
			if err != nil {
				return nil, err
			}
			tag = reflect.StructTag(raw).Get("json")
		}
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		omit := slices.Contains(strings.Split(opts, ","), "omitempty") || slices.Contains(strings.Split(opts, ","), "omitzero")
		if len(f.Names) == 0 { // embedded
			if name != "" {
				out = append(out, jsonField{name, omit})
				continue
			}
			inner := receiverName(f.Type)
			if inner == "" {
				return nil, fmt.Errorf("%s embeds a type from another package", typeName)
			}
			if !ast.IsExported(inner) && f.Tag == nil {
				// unexported embedded struct: its exported fields are still promoted
			}
			sub, err := structFields(p, inner, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
			continue
		}
		for _, n := range f.Names {
			if !ast.IsExported(n.Name) {
				continue
			}
			jn := name
			if jn == "" {
				jn = n.Name
			}
			out = append(out, jsonField{jn, omit})
		}
	}
	return out, nil
}

// refsFrom collects the schema names v refers to, directly or nested.
func refsFrom(v any, into map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		if ref := asString(x["$ref"]); strings.HasPrefix(ref, "#/components/schemas/") {
			into[strings.TrimPrefix(ref, "#/components/schemas/")] = true
		}
		for _, c := range x {
			refsFrom(c, into)
		}
	case []any:
		for _, c := range x {
			refsFrom(c, into)
		}
	}
}

// successSchemas is every schema a 2xx response body reaches.
func successSchemas(t *testing.T) map[string]bool {
	schemas := asMap(asMap(loadSpec(t)["components"])["schemas"])
	seen := map[string]bool{}
	var queue []string
	for _, o := range specOps(t) {
		for status, resp := range asMap(o.op["responses"]) {
			if !strings.HasPrefix(status, "2") {
				continue
			}
			found := map[string]bool{}
			refsFrom(asMap(resp)["content"], found)
			for n := range found {
				queue = append(queue, n)
			}
		}
	}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		if seen[n] {
			continue
		}
		seen[n] = true
		found := map[string]bool{}
		refsFrom(schemas[n], found)
		for m := range found {
			queue = append(queue, m)
		}
	}
	return seen
}

// TestProtocolSchemasMatchGoTypes compares each schema that names its Go type
// (x-otomo-go-type: "<package dir>#<Type>") with that type's JSON encoding.
func TestProtocolSchemasMatchGoTypes(t *testing.T) {
	schemas := asMap(asMap(loadSpec(t)["components"])["schemas"])
	success := successSchemas(t)
	checked := 0
	for name, s := range schemas {
		schema := asMap(s)
		goType := asString(schema["x-otomo-go-type"])
		if goType == "" {
			continue
		}
		dir, typeName, ok := strings.Cut(goType, "#")
		if !ok {
			t.Errorf("%s: x-otomo-go-type %q is not <package dir>#<Type>", name, goType)
			continue
		}
		pkg, err := parsePackage(dir)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		fields, err := structFields(pkg, typeName, 0)
		if err != nil {
			t.Errorf("%s: %s: %v", name, goType, err)
			continue
		}
		checked++
		props := asMap(schema["properties"])
		required := map[string]bool{}
		for _, r := range asList(schema["required"]) {
			required[asString(r)] = true
		}
		goNames := map[string]bool{}
		for _, f := range fields {
			goNames[f.name] = true
			if _, ok := props[f.name]; !ok {
				t.Errorf("%s: %s writes %q and the schema has no such property", name, goType, f.name)
				continue
			}
			if f.omitempty && required[f.name] {
				t.Errorf("%s: %q is omitempty in %s, so it cannot be required", name, f.name, goType)
			}
			if !f.omitempty && success[name] && !required[f.name] {
				t.Errorf("%s: %s always writes %q, so a response schema must list it as required", name, goType, f.name)
			}
		}
		for p := range props {
			if !goNames[p] {
				t.Errorf("%s: property %q is not a JSON field of %s", name, p, goType)
			}
		}
	}
	if checked < 10 {
		t.Errorf("only %d schemas name a Go type; the check is meant to cover the main response bodies", checked)
	}
}

// TestProtocolRefsResolve fails on a $ref to a component that does not exist.
func TestProtocolRefsResolve(t *testing.T) {
	doc := loadSpec(t)
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			if ref := asString(x["$ref"]); ref != "" {
				parts := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
				var cur any = doc
				for _, p := range parts {
					cur = asMap(cur)[p]
				}
				if !strings.HasPrefix(ref, "#/") || cur == nil {
					t.Errorf("%s: $ref %q does not resolve", path, ref)
				}
			}
			for k, c := range x {
				walk(path+"/"+k, c)
			}
		case []any:
			for i, c := range x {
				walk(path+"/"+strconv.Itoa(i), c)
			}
		}
	}
	walk("", doc)
}

// TestProtocolSpecHasNoNullValues fails on a key whose value is null. The spec never states a
// null on purpose (a nullable field is `type: [..., 'null']`), so a null is a wrapped line that
// YAML read as a key of its own: a description continued at its key's indent.
func TestProtocolSpecHasNoNullValues(t *testing.T) {
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, c := range x {
				if c == nil {
					t.Errorf("%s: key %q has no value; is it the continuation of the line before?", path, k)
				}
				walk(path+"/"+k, c)
			}
		case []any:
			for i, c := range x {
				walk(path+"/"+strconv.Itoa(i), c)
			}
		}
	}
	walk("", loadSpec(t))
}

// --- errors ---

type catalogueEntry struct {
	code     string
	statuses []int
	sources  []string
	relayed  []string // services whose answer a source passes on unchanged
	meaning  string
}

func errorCatalogue(t *testing.T) []catalogueEntry {
	t.Helper()
	var out []catalogueEntry
	for code, v := range asMap(loadSpec(t)["x-otomo-error-catalogue"]) {
		e := catalogueEntry{code: code, meaning: strings.TrimSpace(asString(asMap(v)["meaning"]))}
		for _, s := range asList(asMap(v)["statuses"]) {
			n, _ := intOf(s)
			e.statuses = append(e.statuses, int(n))
		}
		for _, s := range asList(asMap(v)["sources"]) {
			e.sources = append(e.sources, asString(s))
		}
		for _, s := range asList(asMap(v)["relayed_from"]) {
			e.relayed = append(e.relayed, asString(s))
		}
		sort.Ints(e.statuses)
		sort.Strings(e.sources)
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].code < out[j].code })
	if len(out) == 0 {
		t.Fatal("the spec has no x-otomo-error-catalogue")
	}
	return out
}

var (
	srcMu    sync.Mutex
	srcCache = map[string]string{}
)

// serviceSource is the non-test Go source of services/<name>, concatenated.
func serviceSource(t *testing.T, name string) string {
	t.Helper()
	srcMu.Lock()
	defer srcMu.Unlock()
	if s, ok := srcCache[name]; ok {
		return s
	}
	var b strings.Builder
	root := filepath.Join(repoRoot, "services", name)
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == "testdata") {
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
			raw, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			b.Write(raw)
			b.WriteByte('\n')
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	srcCache[name] = b.String()
	return srcCache[name]
}

// TestProtocolErrorCatalogue: the operations' errors and the catalogue agree, every catalogued
// code is written by the code of a service the catalogue names, and the user-facing error
// page names no server code the catalogue lacks.
func TestProtocolErrorCatalogue(t *testing.T) {
	cat := map[string]catalogueEntry{}
	for _, e := range errorCatalogue(t) {
		cat[e.code] = e
		if e.meaning == "" {
			t.Errorf("catalogue: %s has no meaning", e.code)
		}
	}

	used := map[string]map[int]bool{}
	for _, o := range specOps(t) {
		for _, raw := range asList(o.op["x-otomo-errors"]) {
			e := asMap(raw)
			code := asString(e["code"])
			status, _ := intOf(e["status"])
			source := asString(e["source"])
			c, ok := cat[code]
			switch {
			case !ok:
				t.Errorf("%s: error %s is not in the catalogue", o, code)
				continue
			case !slices.Contains(c.statuses, int(status)):
				t.Errorf("%s: %d %s, and the catalogue gives %s only %v", o, status, code, code, c.statuses)
			case !slices.Contains(c.sources, source):
				t.Errorf("%s: %s from %q, and the catalogue gives %s only %v", o, code, source, code, c.sources)
			}
			if used[code] == nil {
				used[code] = map[int]bool{}
			}
			used[code][int(status)] = true
		}
	}
	// The gateway's own catch-alls are answered on paths no operation names.
	catchAll := map[string]int{"not_found": http.StatusNotFound, "internal_error": http.StatusInternalServerError}
	for code, e := range cat {
		for _, s := range e.statuses {
			if !used[code][s] && catchAll[code] != s {
				t.Errorf("catalogue: %d %s is listed by no operation", s, code)
			}
		}
		// Each source must write the code: the service itself, the shared gate package every
		// enforcing service uses, or a service whose refusal the source passes on.
		writers := append([]string{"gatepolicy"}, e.relayed...)
		for _, src := range e.sources {
			quoted := strconv.Quote(code)
			found := false
			for _, w := range append([]string{src}, writers...) {
				if strings.Contains(serviceSource(t, w), quoted) {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("catalogue: %s is attributed to %s, and services/%s never writes %s", code, src, src, quoted)
			}
		}
	}

	// docs/reference/errors.md: every server code in a table row whose first cell is an HTTP
	// status must be one a player route can answer.
	raw, err := os.ReadFile(userErrorsFile)
	if err != nil {
		t.Fatal(err)
	}
	statusCell := regexp.MustCompile(`^\|\s*([1-5]\d\d)\b`)
	codeSpan := regexp.MustCompile("`([a-z][a-z0-9_]+)`")
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if !statusCell.MatchString(line) {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) < 3 {
			continue
		}
		for _, m := range codeSpan.FindAllStringSubmatch(cells[2], -1) {
			if _, ok := cat[m[1]]; !ok {
				t.Errorf("docs/reference/errors.md lists %s, which no player route in the spec answers", m[1])
			}
		}
	}
}

// renderErrorsPage is docs/reference/protocol/errors.md, generated from the catalogue.
func renderErrorsPage(entries []catalogueEntry) string {
	var b strings.Builder
	b.WriteString(`# Error catalogue

<!-- Generated from x-otomo-error-catalogue in openapi.yaml by services/gateway/protocol_contract_test.go.
     Do not edit by hand: change the spec and run PROTOCOL_UPDATE=1 go test -run TestProtocolErrorsPage
     in services/gateway. -->

Every error code a player route can answer, with the HTTP statuses it comes with and the
service that answers it (` + "`gateway`" + ` is the player gateway itself). Every error body has the
same shape:

` + "```json" + `
{"error": {"code": "not_in_party", "message": "the caller is not in a party", "request_id": "0192f3a4-7c1e-7b3f-9a2d-4e5f6a7b8c9d"}}
` + "```" + `

Branch on ` + "`code`" + `, never on ` + "`message`" + `. A code's ` + "`details`" + ` object, where it has one, and
which operation answers which code are in the [OpenAPI document](openapi.yaml)
(` + "`x-otomo-errors`" + ` on each operation). The player-facing advice for the common codes, and the
codes the Godot SDK makes up on the client, are on [Error codes](../errors.md).

| Code | HTTP status | Answered by | Meaning |
|---|---|---|---|
`)
	for _, e := range entries {
		statuses := make([]string, len(e.statuses))
		for i, s := range e.statuses {
			statuses[i] = strconv.Itoa(s)
		}
		meaning := strings.Join(strings.Fields(strings.ReplaceAll(e.meaning, "|", `\|`)), " ")
		fmt.Fprintf(&b, "| `%s` | %s | %s | %s |\n", e.code, strings.Join(statuses, ", "), strings.Join(e.sources, ", "), meaning)
	}
	return b.String()
}

// TestProtocolErrorsPage keeps the generated page current.
func TestProtocolErrorsPage(t *testing.T) {
	want := renderErrorsPage(errorCatalogue(t))
	if os.Getenv("PROTOCOL_UPDATE") == "1" {
		if err := os.WriteFile(errorsPageFile, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(errorsPageFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ReplaceAll(string(got), "\r\n", "\n") != want {
		t.Errorf("%s is out of date: run PROTOCOL_UPDATE=1 go test -run TestProtocolErrorsPage in services/gateway", errorsPageFile)
	}
}

// --- events ---

const sessionEventsFile = repoRoot + "/services/session/internal/events/events.go"

// TestProtocolEventTypes holds the spec's event catalogue to Session's event type constants:
// x-otomo-event-types and the SessionEvent discriminator both list exactly the Type* strings.
func TestProtocolEventTypes(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, sessionEventsFile, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	code := map[string]bool{}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, n := range vs.Names {
				if !strings.HasPrefix(n.Name, "Type") || i >= len(vs.Values) {
					continue
				}
				if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					s, _ := strconv.Unquote(lit.Value)
					code[s] = true
				}
			}
		}
	}
	if len(code) == 0 {
		t.Fatalf("no Type* constants in %s", sessionEventsFile)
	}

	doc := loadSpec(t)
	schemas := asMap(asMap(doc["components"])["schemas"])
	listed := asMap(doc["x-otomo-event-types"])
	mapping := asMap(asMap(asMap(schemas["SessionEvent"])["discriminator"])["mapping"])
	for name, set := range map[string]map[string]any{"x-otomo-event-types": listed, "the SessionEvent discriminator": mapping} {
		for typ := range code {
			if _, ok := set[typ]; !ok {
				t.Errorf("Session defines event type %q and %s does not list it", typ, name)
			}
		}
		for typ := range set {
			if !code[typ] {
				t.Errorf("%s lists event type %q, which Session does not define", name, typ)
			}
		}
	}
	for typ, s := range listed {
		if schemas[asString(s)] == nil {
			t.Errorf("x-otomo-event-types: %s names schema %v, which does not exist", typ, s)
		}
	}
}

// notPlayerCodes are the codes each service writes (as an http.Status..., "code" pair) that no
// operation in the spec answers: codes of its staff, internal-key and health routes, and of its
// own catch-all for a path no operation names. A new pair in a service's code must be either an
// operation's error in the spec or listed here, so a code a player can meet is not left out of
// the catalogue unnoticed.
var notPlayerCodes = map[string][]string{
	"gateway":    {"federated_token"},
	"auth":       {"forbidden", "not_implemented", "not_ready", "unauthorized"},
	"session":    {"ext_too_large", "forbidden", "invalid_delta", "invalid_ext", "invalid_key", "invalid_player_ids", "invalid_request", "missing_ext", "missing_key", "not_found", "not_implemented", "party_not_found", "reason_required", "stale_party", "state_conflict", "unauthorized", "unknown_outcome", "unknown_type"},
	"patch":      {"forbidden", "no_release", "recording_not_found", "rule_too_expensive", "unauthorized"},
	"chat":       {"unauthorized", "validation_failed"},
	"matchmaker": {"invalid_allocation_id", "invalid_match", "invalid_match_id", "invalid_player_id", "invalid_reason", "match_not_found", "missing_source", "no_players", "roster_conflict", "unauthorized", "validation_failed"},
	"economy":    {"attrs_above_max", "available_at_out_of_range", "campaign_cancelled", "campaign_ended", "campaign_not_found", "class_not_allowed", "class_unknown", "counter_mode_mismatch", "early_claim_not_offered", "entitlement_cap", "entitlement_claimed", "forbidden", "grant_route_closed", "identity_unavailable", "insufficient_role", "invalid_ended_at", "invalid_fact_field", "invalid_host", "invalid_match_id", "invalid_origin", "invalid_player_id", "item_not_held", "item_unknown", "kind_not_gift", "kind_unknown", "match_not_observed", "mint_limited", "missing_fact_field", "missing_idempotency_key", "missing_reason", "missing_source", "no_players", "origin_not_supported", "player_not_found", "reward_budget_exceeded", "unknown_counter", "unknown_currency", "unknown_fact", "unknown_fact_field", "unknown_players", "validation_failed"},
	"telemetry":  {"insufficient_role", "invalid_days", "invalid_id", "invalid_limit", "invalid_offset", "invalid_order", "invalid_sort", "invalid_status", "invalid_version", "not_found", "scope_denied", "unauthorized", "validation_failed"},
}

// TestProtocolServiceCodesAreCatalogued is the catalogue from the code's side: every literal
// status and code pair a player-facing service writes is in the catalogue for that service, or
// is one of its notPlayerCodes. Codes built at run time (a refusal passed on from another
// service, a code held in a variable) are not seen here; the catalogue's own check covers the
// codes the spec does list.
func TestProtocolServiceCodesAreCatalogued(t *testing.T) {
	cat := map[string]catalogueEntry{}
	for _, e := range errorCatalogue(t) {
		cat[e.code] = e
	}
	pair := regexp.MustCompile(`http\.Status\w+,\s*"([a-z][a-z0-9_]+)"`)
	for svc, excluded := range notPlayerCodes {
		found := map[string]bool{}
		for _, m := range pair.FindAllStringSubmatch(serviceSource(t, svc), -1) {
			found[m[1]] = true
		}
		for code := range found {
			e, ok := cat[code]
			listed := ok && (slices.Contains(e.sources, svc) || slices.Contains(e.relayed, svc))
			switch {
			case listed && slices.Contains(excluded, code):
				t.Errorf("%s: %s is in the catalogue for %s, so it is not one of notPlayerCodes", svc, code, svc)
			case !listed && !slices.Contains(excluded, code):
				t.Errorf("services/%s writes %q, which is neither in the catalogue for %s nor in notPlayerCodes: list it on the operations that answer it, or here if no player route does", svc, code, svc)
			}
		}
		for _, code := range excluded {
			if !found[code] {
				t.Errorf("notPlayerCodes[%s] lists %s, which services/%s no longer writes", svc, code, svc)
			}
		}
	}
}
