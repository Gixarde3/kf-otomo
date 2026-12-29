// Package fingerprint groups crash reports: two reports of one bug from two machines get the
// same fingerprint, and two different bugs do not.
//
// The fingerprint is SHA-256 over the normalised exception type and the top five in-app stack
// frames. "In-app" means not the runtime's or the engine's own frames: a NullReferenceException
// thrown inside the base class library is the application's bug at the first application frame
// below it, and that is the frame that tells two bugs apart.
//
// Normalising is what makes the grouping stable. A frame carries things that differ on every
// machine and every build and mean nothing about the bug: the source file and line, an IL or native
// offset, a hex address, an argument list, the type arguments of a generic, the arity suffix, and
// the numbering the compiler puts on closures and state machines. All of them are removed, and
// the compiler-generated names are mapped back onto the method they came from, so an async method's
// state machine still names its method.
package fingerprint

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

// TopFrames is how many in-app frames contribute to the fingerprint.
const TopFrames = 5

// runtimePrefixes are the namespaces of the runtime and the engine. A frame starting with one is
// not the application's. The list is closed on purpose: a prefix that is not here is treated as
// application code, which errs towards two groups rather than one hiding another.
var runtimePrefixes = []string{
	"System.", "Microsoft.", "Mono.", "Godot.", "GodotSharp", "Internal.", "Interop.",
	"ntdll", "kernel32", "kernelbase", "libc.", "libc-", "libsystem", "libpthread", "libcoreclr", "libmonosgen",
}

var (
	reAt       = regexp.MustCompile(`^\s*at\s+`)
	reIn       = regexp.MustCompile(`\s+in\s+\S.*$`)
	reGodotAt  = regexp.MustCompile(`\s*\(at\s+[^)]*\)\s*$`)
	reOffset   = regexp.MustCompile(`\+0x[0-9a-fA-F]+|\[0x[0-9a-fA-F]+\]|\b0x[0-9a-fA-F]+\b|\s*\[IL[^\]]*\]`)
	reArgs     = regexp.MustCompile(`\([^()]*\)`)
	reLambda   = regexp.MustCompile(`<([A-Za-z_][A-Za-z0-9_]*)>b__[0-9]+(?:_[0-9]+)?`)
	reState    = regexp.MustCompile(`<([A-Za-z_][A-Za-z0-9_]*)>d__[0-9]+`)
	reLocalFn  = regexp.MustCompile(`<([A-Za-z_][A-Za-z0-9_]*)>g__([A-Za-z_][A-Za-z0-9_]*)\|[0-9]+_[0-9]+`)
	reClosure  = regexp.MustCompile(`<>c__DisplayClass[0-9]+(?:_[0-9]+)?`)
	reCacheCls = regexp.MustCompile(`<>c\b`)
	reArity    = regexp.MustCompile("`[0-9]+")
	reSpace    = regexp.MustCompile(`\s+`)
	reDigitSfx = regexp.MustCompile(`\b([A-Za-z_]+)__[0-9]+(?:_[0-9]+)?\b`)
)

// NormalizeFrame reduces one stack frame to the part that identifies code.
func NormalizeFrame(frame string) string {
	s := frame
	s = reAt.ReplaceAllString(s, "")
	s = reGodotAt.ReplaceAllString(s, "")
	s = reIn.ReplaceAllString(s, "")
	s = reOffset.ReplaceAllString(s, "")
	s = reLocalFn.ReplaceAllString(s, "$1.$2")
	s = reLambda.ReplaceAllString(s, "$1.lambda")
	s = reState.ReplaceAllString(s, "$1")
	s = reClosure.ReplaceAllString(s, "DisplayClass")
	s = reCacheCls.ReplaceAllString(s, "c")
	s = reArity.ReplaceAllString(s, "")
	// Arguments before generics: a generic argument list may sit inside the parentheses.
	for i := 0; i < 4; i++ {
		next := reArgs.ReplaceAllString(s, "")
		if next == s {
			break
		}
		s = next
	}
	s = collapseGenerics(s)
	s = reDigitSfx.ReplaceAllString(s, "$1__")
	s = reSpace.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

// NormalizeType reduces an exception type name the same way as a frame, minus the parts that only
// frames carry.
func NormalizeType(t string) string {
	s := collapseGenerics(reArity.ReplaceAllString(t, ""))
	return strings.TrimSpace(reSpace.ReplaceAllString(s, " "))
}

// collapseGenerics replaces every top-level <...> group, however deeply it nests, with <>. An
// unbalanced group is cut at the end of the string.
func collapseGenerics(s string) string {
	var b strings.Builder
	depth := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '<':
			if depth == 0 {
				b.WriteString("<>")
			}
			depth++
		case c == '>' && depth > 0:
			depth--
		case depth == 0:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// InApp reports whether a normalised frame is the application's rather than the runtime's.
func InApp(normalised string) bool {
	if normalised == "" {
		return false
	}
	for _, p := range runtimePrefixes {
		if strings.HasPrefix(normalised, p) {
			return false
		}
	}
	return true
}

// Result is a fingerprint and the frames that produced it, which the caller stores so a staff
// member can see what the group is made of.
type Result struct {
	Fingerprint string   // 64 hex characters
	Frames      []string // the normalised frames used, at most TopFrames
}

// Of computes the fingerprint of an exception type and its frames (innermost first).
func Of(typ string, frames []string) Result {
	norm := make([]string, 0, len(frames))
	for _, f := range frames {
		if n := NormalizeFrame(f); n != "" {
			norm = append(norm, n)
		}
	}
	var picked []string
	for _, n := range norm {
		if InApp(n) {
			picked = append(picked, n)
			if len(picked) == TopFrames {
				break
			}
		}
	}
	if len(picked) == 0 {
		// Nothing of the application's is on the stack (a native crash, a bare dirty-shutdown
		// marker): fall back to whatever frames there are, so two native crashes still differ.
		picked = norm
		if len(picked) > TopFrames {
			picked = picked[:TopFrames]
		}
	}
	h := sha256.New()
	h.Write([]byte(NormalizeType(typ)))
	h.Write([]byte{'\n'})
	h.Write([]byte(strings.Join(picked, "\n")))
	return Result{Fingerprint: hex.EncodeToString(h.Sum(nil)), Frames: picked}
}
