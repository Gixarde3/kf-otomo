package ingest

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/telemetry/internal/schema"
)

const sid = "6f1c0c3e-8f0a-4a3a-9d54-0c1d2e3f4a5b"

func testSchema(t *testing.T) *schema.Schema {
	t.Helper()
	s, err := schema.Parse([]byte(`{"events":{"level_complete":{"props":{
		"mode":{"type":"enum","values":["casual","ranked"]},
		"seconds":{"type":"int","min":0,"max":86400}}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func envelope(events ...string) []byte {
	return []byte(fmt.Sprintf(`{"v":1,"session_id":%q,"events":[%s]}`, sid, strings.Join(events, ",")))
}

const (
	goodStart = `{"kind":"session_start","client_version":"1.4.2","release_id":"r-2026-11-01","os":"Windows 11","cpu":"AMD Ryzen 5 5600","gpu":"NVIDIA GeForce RTX 3060","vram_mb":12288,"ram_mb":16384,"resolution":"1920x1080","locale":"ja-JP"}`
	goodEnd   = `{"kind":"session_end","length_s":1834,"frame_ms":{"p50":6.9,"p95":11.2,"p99":24.0},"hitch_count":7,"load_ms":{"boot":4200,"patch":800,"match":3100},"rtt_ms":{"p50":31,"p95":88},"loss_pct":0.4}`
	goodEvent = `{"kind":"event","name":"level_complete","props":{"mode":"ranked","seconds":312,"smuggled":"x"}}`
)

func asError(t *testing.T, err error) *Error {
	t.Helper()
	var ie *Error
	if !errors.As(err, &ie) {
		t.Fatalf("want *ingest.Error, got %T %v", err, err)
	}
	return ie
}

func TestParseBatchAcceptsAWellFormedBatch(t *testing.T) {
	b, err := ParseBatch(envelope(goodStart, goodEvent, goodEnd), testSchema(t), 50)
	if err != nil {
		t.Fatal(err)
	}
	if b.SessionID != sid || b.Accepted != 3 || b.DroppedTotal() != 0 {
		t.Fatalf("accepted %d dropped %v", b.Accepted, b.Dropped)
	}
	if b.Start.ClientVersion != "1.4.2" || b.Start.GPUVendor() != "nvidia" || b.Start.OSBucket() != "windows 11" || b.Start.VRAMMB != 12288 {
		t.Errorf("start: %+v", b.Start)
	}
	if b.End.LengthS != 1834 || b.End.Frame.P95 != 11.2 || *b.End.MatchMS != 3100 || b.End.RTT.P95 != 88 || *b.End.LossPct != 0.4 {
		t.Errorf("end: %+v", b.End)
	}
	if len(b.Events) != 1 || len(b.Events[0].Props) != 2 {
		t.Errorf("the undeclared prop must be dropped and the declared ones kept: %+v", b.Events)
	}
	if b.Start.DeviceHash() == "" || b.Start.DeviceHash() != b.Start.DeviceHash() {
		t.Error("device hash must be stable")
	}
}

func TestParseBatchRefusesTheWholeBody(t *testing.T) {
	sch := testSchema(t)
	cases := map[string]struct {
		body []byte
		code string
	}{
		"not json":          {[]byte(`nope`), "invalid_json"},
		"a json array":      {[]byte(`[1]`), "invalid_json"},
		"empty":             {[]byte(``), "invalid_json"},
		"trailing data":     {append(envelope(), []byte(` {"x":1}`)...), "invalid_json"},
		"wrong version":     {[]byte(`{"v":2,"session_id":"` + sid + `","events":[]}`), "unsupported_version"},
		"no version":        {[]byte(`{"session_id":"` + sid + `","events":[]}`), "unsupported_version"},
		"bad session id":    {[]byte(`{"v":1,"session_id":"not-a-uuid","events":[]}`), "invalid_session_id"},
		"session id braces": {[]byte(`{"v":1,"session_id":"{` + sid + `}","events":[]}`), "invalid_session_id"},
		"events not array":  {[]byte(`{"v":1,"session_id":"` + sid + `","events":{}}`), "invalid_json"},
		"too deep":          {[]byte(`{"v":1,"session_id":"` + sid + `","events":[{"kind":"event","name":"x","props":{"a":{"b":{"c":{}}}}}]}`), "too_deep"},
	}
	for name, c := range cases {
		_, err := ParseBatch(c.body, sch, 50)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if got := asError(t, err); got.Code != c.code || got.Status != 400 {
			t.Errorf("%s: got %d %s, want 400 %s", name, got.Status, got.Code, c.code)
		}
	}
}

func TestParseBatchCapsTheEventCount(t *testing.T) {
	var ev []string
	for i := 0; i < 51; i++ {
		ev = append(ev, goodEvent)
	}
	if _, err := ParseBatch(envelope(ev...), testSchema(t), 50); err == nil || asError(t, err).Code != "too_many_events" {
		t.Fatalf("51 events: %v", err)
	}
	if _, err := ParseBatch(envelope(ev[:50]...), testSchema(t), 50); err != nil {
		t.Fatalf("50 events: %v", err)
	}
}

func TestDeepNestingIsRefusedBeforeDecoding(t *testing.T) {
	deep := `{"v":1,"session_id":"` + sid + `","events":[` + strings.Repeat(`[`, 100_000) + strings.Repeat(`]`, 100_000) + `]}`
	_, err := ParseBatch([]byte(deep), testSchema(t), 50)
	if err == nil || asError(t, err).Code != "too_deep" {
		t.Fatalf("got %v", err)
	}
	// Brackets inside strings do not count.
	if _, err := ParseBatch(envelope(`{"kind":"event","name":"level_complete","props":{"mode":"[[[[[[[[[[[[[[[[[[[["}}`), testSchema(t), 50); err != nil {
		t.Fatalf("brackets in a string were counted as depth: %v", err)
	}
}

func TestParseBatchDropsBadEventsAndKeepsGoodOnes(t *testing.T) {
	cases := map[string]struct{ event, reason string }{
		"unknown kind":         {`{"kind":"mystery"}`, DropUnknownKind},
		"no kind":              {`{}`, DropUnknownKind},
		"not an object":        {`"hello"`, DropInvalid},
		"start no version":     {`{"kind":"session_start"}`, DropInvalid},
		"start bad version":    {`{"kind":"session_start","client_version":"1 2"}`, DropInvalid},
		"start version attack": {`{"kind":"session_start","client_version":"1.0'; DROP TABLE crash_group;--"}`, DropInvalid},
		"start huge vram":      {`{"kind":"session_start","client_version":"1.0","vram_mb":99999999}`, DropInvalid},
		"start negative ram":   {`{"kind":"session_start","client_version":"1.0","ram_mb":-1}`, DropInvalid},
		"start bad resolution": {`{"kind":"session_start","client_version":"1.0","resolution":"big"}`, DropInvalid},
		"start bad locale":     {`{"kind":"session_start","client_version":"1.0","locale":"<script>"}`, DropInvalid},
		"start float vram":     {`{"kind":"session_start","client_version":"1.0","vram_mb":1.5}`, DropInvalid},
		"start control in os":  {`{"kind":"session_start","client_version":"1.0","os":"Win\u0000dows"}`, DropInvalid},
		"start newline in gpu": {`{"kind":"session_start","client_version":"1.0","gpu":"a\nb"}`, DropInvalid},
		"start long cpu":       {`{"kind":"session_start","client_version":"1.0","cpu":"` + strings.Repeat("x", 97) + `"}`, DropInvalid},
		"end no length":        {`{"kind":"session_end"}`, DropInvalid},
		"end huge length":      {`{"kind":"session_end","length_s":604801}`, DropInvalid},
		"end negative hitches": {`{"kind":"session_end","length_s":1,"hitch_count":-1}`, DropInvalid},
		"end partial frame":    {`{"kind":"session_end","length_s":1,"frame_ms":{"p50":1}}`, DropInvalid},
		"end frame too large":  {`{"kind":"session_end","length_s":1,"frame_ms":{"p50":1,"p95":2,"p99":60001}}`, DropInvalid},
		"end loss over 100":    {`{"kind":"session_end","length_s":1,"loss_pct":100.5}`, DropInvalid},
		"end negative loss":    {`{"kind":"session_end","length_s":1,"loss_pct":-0.1}`, DropInvalid},
		"end string length":    {`{"kind":"session_end","length_s":"12"}`, DropInvalid},
		"event no name":        {`{"kind":"event"}`, DropInvalid},
		"event bad name":       {`{"kind":"event","name":"Level Complete"}`, DropInvalid},
		"event name injection": {`{"kind":"event","name":"x'); DROP TABLE a;--"}`, DropInvalid},
		"event unknown":        {`{"kind":"event","name":"never_declared"}`, DropUnknownEvent},
		"event too many props": {`{"kind":"event","name":"level_complete","props":{` + manyProps(17) + `}}`, DropInvalid},
		"event props a string": {`{"kind":"event","name":"level_complete","props":"x"}`, DropInvalid},
	}
	for name, c := range cases {
		b, err := ParseBatch(envelope(c.event, goodEvent), testSchema(t), 50)
		if err != nil {
			t.Errorf("%s: the whole batch was refused: %v", name, err)
			continue
		}
		if b.Dropped[c.reason] != 1 || len(b.Events) != 1 || b.Start != nil || b.End != nil {
			t.Errorf("%s: dropped %v, events %d, want one %q and the good event kept", name, b.Dropped, len(b.Events), c.reason)
		}
	}
}

func manyProps(n int) string {
	var parts []string
	for i := 0; i < n; i++ {
		parts = append(parts, fmt.Sprintf(`"p%d":1`, i))
	}
	return strings.Join(parts, ",")
}

func TestParseBatchKeepsTheFirstStartAndEnd(t *testing.T) {
	b, err := ParseBatch(envelope(goodStart, goodStart, goodEnd, goodEnd), testSchema(t), 50)
	if err != nil {
		t.Fatal(err)
	}
	if b.Dropped[DropDuplicate] != 2 || b.Accepted != 2 {
		t.Errorf("dropped %v accepted %d", b.Dropped, b.Accepted)
	}
}

func TestParseBatchIgnoresUnknownFields(t *testing.T) {
	b, err := ParseBatch([]byte(`{"v":1,"session_id":"`+sid+`","future":{"x":1},"events":[
		{"kind":"session_start","client_version":"1.0","from_the_future":true}]}`), testSchema(t), 50)
	if err != nil || b.Accepted != 1 {
		t.Fatalf("a newer client's extra fields must be ignored: %v %+v", err, b)
	}
}

func TestStringsAreScrubbedBeforeTheyAreKept(t *testing.T) {
	b, err := ParseBatch(envelope(`{"kind":"session_start","client_version":"1.0","os":"Windows 11","gpu":"GPU at C:\\Users\\bob\\x","cpu":"mail bob@example.com"}`), testSchema(t), 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{b.Start.GPU, b.Start.CPU} {
		if strings.Contains(s, "bob") {
			t.Errorf("personal data survived: %q", s)
		}
	}
}

func TestOSBucketAndGPUVendorAreLowCardinality(t *testing.T) {
	os := map[string]string{
		"Windows 11": "windows 11", "Windows 10.0.19045": "windows 10", "Microsoft Windows NT 10.0.22621.0": "other",
		"macOS 14.2.1": "macos 14", "Darwin 23.1": "macos 23", "Linux": "linux", "Ubuntu 22.04 Linux": "linux",
		"Android 14": "android 14", "": "unknown", "FooOS 3": "other", "Windows 123456": "windows", "Windows 9zzz": "windows", "Windows 11abc": "windows", "Linux 5.15": "linux 5",
	}
	for in, want := range os {
		if got := OSBucket(in); got != want {
			t.Errorf("OSBucket(%q) = %q, want %q", in, got, want)
		}
	}
	gpu := map[string]string{
		"NVIDIA GeForce RTX 3060": "nvidia", "AMD Radeon RX 6700": "amd", "Intel(R) UHD Graphics 630": "intel",
		"Apple M2": "apple", "Adreno (TM) 740": "qualcomm", "llvmpipe": "software", "": "unknown", "Weird Card": "other",
	}
	for in, want := range gpu {
		if got := GPUVendor(in); got != want {
			t.Errorf("GPUVendor(%q) = %q, want %q", in, got, want)
		}
	}
}

// --- crash reports ------------------------------------------------------------------------------

func crashJSON(overrides map[string]any) []byte {
	m := map[string]any{
		"v": 1, "kind": "exception", "type": "System.NullReferenceException",
		"message":        "Object reference not set to an instance of an object.",
		"frames":         []string{"Game.Foo.Bar(Int32 x) in C:\\Users\\bob\\src\\Foo.cs:line 42", "Game.Baz.Qux()"},
		"client_version": "1.4.2", "release_id": "r-1", "os": "Windows 11", "gpu": "NVIDIA GeForce RTX 3060",
		"session_id": sid, "breadcrumbs": []string{"loaded menu", "queued match"},
	}
	for k, v := range overrides {
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	b, _ := json.Marshal(m)
	return b
}

func TestParseCrashScrubsEveryString(t *testing.T) {
	r, err := ParseCrash(crashJSON(map[string]any{
		"type":        `Boom at C:\Users\bob\x`,
		"message":     "failed for bob@example.com from 203.0.113.9 with token eyJhbGciOiJFZERTQSJ9.eyJzdWIiOiJhYmMifQ.c2lnbmF0dXJl\nsecond line /home/bob/y",
		"breadcrumbs": []string{"opened /Users/bob/save.dat", "mailed carol@example.org"},
		"os":          `Windows 11 (C:\Users\bob)`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(r)
	for _, leak := range []string{"bob", "203.0.113.9", "carol", "eyJhbGci", "example.com"} {
		if strings.Contains(string(b), leak) {
			t.Errorf("%q survived scrubbing in %s", leak, b)
		}
	}
	if !strings.Contains(r.Message, "second line") {
		t.Error("a newline in the message should be kept")
	}
}

func TestParseCrashRefusals(t *testing.T) {
	cases := map[string]struct {
		body []byte
		code string
	}{
		"not json":         {[]byte(`x`), "invalid_json"},
		"wrong version":    {crashJSON(map[string]any{"v": 3}), "unsupported_version"},
		"bad kind":         {crashJSON(map[string]any{"kind": "panic"}), "invalid_kind"},
		"no kind":          {crashJSON(map[string]any{"kind": nil}), "invalid_kind"},
		"no type":          {crashJSON(map[string]any{"type": nil}), "invalid_type"},
		"control in type":  {crashJSON(map[string]any{"type": "A\x00B"}), "invalid_type"},
		"newline in type":  {crashJSON(map[string]any{"type": "A\nB"}), "invalid_type"},
		"control in msg":   {crashJSON(map[string]any{"message": "a\x1b[31mb"}), "invalid_message"},
		"no version":       {crashJSON(map[string]any{"client_version": nil}), "invalid_client_version"},
		"bad version":      {crashJSON(map[string]any{"client_version": "1.0; DROP TABLE x"}), "invalid_client_version"},
		"bad session":      {crashJSON(map[string]any{"session_id": "x"}), "invalid_session_id"},
		"control in frame": {crashJSON(map[string]any{"frames": []string{"ok", "bad\x00"}}), "invalid_frame"},
		"newline in frame": {crashJSON(map[string]any{"frames": []string{"a\nb"}}), "invalid_frame"},
		"control in crumb": {crashJSON(map[string]any{"breadcrumbs": []string{"bad\x07"}}), "invalid_breadcrumb"},
		"control in os":    {crashJSON(map[string]any{"os": "a\x00"}), "invalid_os"},
		"too deep":         {[]byte(`{"v":1,"kind":"error","type":"t","client_version":"1","x":{"a":{"b":{"c":{"d":{}}}}}}`), "too_deep"},
		"frames not array": {[]byte(`{"v":1,"kind":"error","type":"t","client_version":"1","frames":"x"}`), "invalid_json"},
	}
	for name, c := range cases {
		_, err := ParseCrash(c.body)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if got := asError(t, err); got.Code != c.code {
			t.Errorf("%s: got %s, want %s", name, got.Code, c.code)
		}
	}
}

func TestParseCrashBoundsEveryArrayAndString(t *testing.T) {
	frames := make([]string, 5000)
	crumbs := make([]string, 5000)
	for i := range frames {
		frames[i] = fmt.Sprintf("Game.F%d(%s)", i, strings.Repeat("a", 400))
		crumbs[i] = fmt.Sprintf("crumb %d %s", i, strings.Repeat("b", 400))
	}
	r, err := ParseCrash(crashJSON(map[string]any{
		"type": strings.Repeat("T", 500), "message": strings.Repeat("m", 5000), "frames": frames, "breadcrumbs": crumbs,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Frames) != MaxFrames || len(r.Breadcrumbs) != MaxBreadcrumbs {
		t.Errorf("frames %d breadcrumbs %d", len(r.Frames), len(r.Breadcrumbs))
	}
	if len([]rune(r.Type)) > MaxTypeRunes || len([]rune(r.Message)) > MaxMessageRunes {
		t.Error("type or message not truncated")
	}
	for _, f := range r.Frames {
		if len([]rune(f)) > MaxFrameRunes {
			t.Fatalf("frame of %d runes", len([]rune(f)))
		}
	}
	if !strings.HasSuffix(r.Breadcrumbs[len(r.Breadcrumbs)-1], strings.Repeat("b", 10)) || !strings.Contains(r.Breadcrumbs[len(r.Breadcrumbs)-1], "4999") {
		t.Error("the newest breadcrumbs must be the ones kept")
	}
	out, err := r.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > MaxStoredBytes {
		t.Fatalf("stored form is %d bytes, over the %d cap", len(out), MaxStoredBytes)
	}
}

func TestMarshalFitsTheWorstCase(t *testing.T) {
	// Four-byte runes and escapable characters make the JSON larger than the rune counts suggest.
	wide := strings.Repeat("\U0001F600", MaxFrameRunes)
	frames := make([]string, MaxFrames)
	crumbs := make([]string, MaxBreadcrumbs)
	for i := range frames {
		frames[i] = wide
	}
	for i := range crumbs {
		crumbs[i] = strings.Repeat("\"", MaxCrumbRunes)
	}
	r := &CrashReport{Kind: "error", Type: strings.Repeat("\U0001F600", MaxTypeRunes), Message: strings.Repeat("\n", MaxMessageRunes),
		Frames: frames, Breadcrumbs: crumbs, ClientVersion: "1.0"}
	out, err := r.Marshal()
	if err != nil || len(out) > MaxStoredBytes {
		t.Fatalf("len %d err %v", len(out), err)
	}
}

func TestFingerprintComesFromTheScrubbedReport(t *testing.T) {
	a, _ := ParseCrash(crashJSON(nil))
	b, _ := ParseCrash(crashJSON(map[string]any{"frames": []string{"Game.Foo.Bar(Int32 x) in /home/alice/build/Foo.cs:line 99", "Game.Baz.Qux()"}}))
	if a.Fingerprint().Fingerprint != b.Fingerprint().Fingerprint {
		t.Error("the same bug from two machines must share a fingerprint")
	}
}

// Fields that are only descriptive must not cost the event when they are oddly spelled, and a timing of
// zero is "not measured", not a measurement.
func TestLenientOnDescriptiveFieldsAndZeroMeansNotMeasured(t *testing.T) {
	b, err := ParseBatch(envelope(`{"kind":"session_start","client_version":"1.0","release_id":"has a space"}`,
		`{"kind":"session_end","length_s":10,"frame_ms":{"p50":0,"p95":0,"p99":0},"load_ms":{"boot":0,"patch":0,"match":0},"rtt_ms":{"p50":0,"p95":0},"loss_pct":0}`),
		testSchema(t), 50)
	if err != nil || b.Start == nil || b.Start.ReleaseID != "" || b.End == nil {
		t.Fatalf("%v %+v", err, b)
	}
	if b.End.Frame != nil || b.End.BootMS != nil || b.End.PatchMS != nil || b.End.MatchMS != nil || b.End.RTT != nil {
		t.Errorf("zeros were kept as measurements: %+v", b.End)
	}
	if b.End.LossPct == nil || *b.End.LossPct != 0 {
		t.Error("0% loss is a real measurement and must be kept")
	}
	r, err := ParseCrash(crashJSON(map[string]any{"release_id": "a b"}))
	if err != nil || r.ReleaseID != "" {
		t.Errorf("%v %+v", err, r)
	}
}

// A token that straddles the truncation boundary must be scrubbed whole, not cut into a fragment too short
// for any rule to see.
func TestScrubbingHappensBeforeTruncation(t *testing.T) {
	token := "9f8e7d6c5b4a39281706f5e4d3c2b1a0ffeeddccbbaa"
	frame := strings.Repeat("a", MaxFrameRunes-10) + " " + token
	crumb := strings.Repeat("b", MaxCrumbRunes-12) + " " + token
	msg := strings.Repeat("m", MaxMessageRunes-12) + " " + token
	r, err := ParseCrash(crashJSON(map[string]any{"frames": []string{frame}, "breadcrumbs": []string{crumb}, "message": msg}))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{r.Frames[0], r.Breadcrumbs[0], r.Message} {
		if strings.Contains(s, "9f8e7d6c") || strings.Contains(s, "b1a0ffee") {
			t.Errorf("a fragment of the token survived the cut: %q", s[len(s)-30:])
		}
	}
	// And a home path cut at the boundary.
	r, _ = ParseCrash(crashJSON(map[string]any{"frames": []string{strings.Repeat("x", MaxFrameRunes-18) + ` C:\Users\John Smith\a.cs`}}))
	if strings.Contains(r.Frames[0], "John") || strings.Contains(r.Frames[0], "Smith") {
		t.Errorf("a name cut at the boundary survived: %q", r.Frames[0][len(r.Frames[0])-20:])
	}
}
