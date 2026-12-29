package rules

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/economy/internal/hooks"
)

// NamespaceHooks is the optional document that binds the studio's own HTTPS services to the
// economy's hook points (design/44 §3, internal/hooks). Like every rules document it ships in a
// release, so a binding is versioned, promoted, rolled back and replayed with the rules it
// belongs to; switching one off in an incident is the kill switch, which needs no release.
const NamespaceHooks = "economy.hooks"

// Hook binding limits.
const (
	maxHooks           = 16
	maxHooksPerPoint   = 4
	maxHookMatch       = 64
	defaultHookTimeout = 500 * time.Millisecond
	maxHookTimeout     = 2 * time.Second
)

var (
	hookNamePattern   = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
	hookSecretPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
)

type hooksDocument struct {
	Hooks []hookDocument `json:"hooks"`
}

type hookDocument struct {
	Name      string   `json:"name"`
	Point     string   `json:"point"`
	URL       string   `json:"url"`
	Secret    string   `json:"secret"`
	TimeoutMS *int     `json:"timeout_ms"`
	OnError   string   `json:"on_error"`
	Match     []string `json:"match"`
}

// Hooks returns the bindings at one point, in document order.
func (s *Set) Hooks(p hooks.Point) []hooks.Binding {
	if s == nil {
		return nil
	}
	var out []hooks.Binding
	for _, b := range s.hookBindings {
		if b.Point == p {
			out = append(out, b)
		}
	}
	return out
}

// AllHooks returns every binding, in document order.
func (s *Set) AllHooks() []hooks.Binding {
	if s == nil {
		return nil
	}
	return append([]hooks.Binding(nil), s.hookBindings...)
}

// finishHooks validates the bindings once every other document is in, because a binding's match
// list names classes, offers or pools.
func (s *Set) finishHooks() []string {
	if s.pendingHooks == nil {
		return nil
	}
	doc := s.pendingHooks
	if len(doc.Hooks) > maxHooks {
		return []string{fmt.Sprintf("%s binds %d hooks; at most %d", NamespaceHooks, len(doc.Hooks), maxHooks)}
	}
	var problems []string
	names := map[string]bool{}
	perPoint := map[hooks.Point]int{}
	known := map[string]bool{}
	for _, p := range hooks.Points() {
		known[string(p)] = true
	}
	for i, h := range doc.Hooks {
		where := fmt.Sprintf("%s hooks[%d]", NamespaceHooks, i)
		if h.Name != "" {
			where = fmt.Sprintf("%s hook %q", NamespaceHooks, h.Name)
		}
		bad := false
		note := func(format string, a ...any) {
			problems = append(problems, where+" "+fmt.Sprintf(format, a...))
			bad = true
		}
		switch {
		case !hookNamePattern.MatchString(h.Name):
			note("has name %q; want 1-64 characters of [a-z0-9_.-] starting with a letter", h.Name)
		case names[h.Name]:
			note("is bound twice; a hook name is what the kill switch and the audit use, so it is unique")
		}
		names[h.Name] = true
		if !known[h.Point] {
			var all []string
			for _, p := range hooks.Points() {
				all = append(all, string(p))
			}
			note("has point %q; want one of %s", h.Point, strings.Join(all, ", "))
		} else {
			perPoint[hooks.Point(h.Point)]++
			if perPoint[hooks.Point(h.Point)] == maxHooksPerPoint+1 {
				note("is the %dth hook at %s; at most %d per point", maxHooksPerPoint+1, h.Point, maxHooksPerPoint)
			}
		}
		if problem := hookURLProblem(h.URL); problem != "" {
			note("%s", problem)
		}
		if !hookSecretPattern.MatchString(h.Secret) {
			note("has secret %q; name the secret (1-64 characters of [A-Za-z0-9_.-]), never the key itself", h.Secret)
		}
		timeout := defaultHookTimeout
		if h.TimeoutMS != nil {
			timeout = time.Duration(*h.TimeoutMS) * time.Millisecond
			if *h.TimeoutMS < 1 || timeout > maxHookTimeout {
				note("has timeout_ms %d; want 1-%d", *h.TimeoutMS, maxHookTimeout.Milliseconds())
			}
		}
		switch h.OnError {
		case hooks.FailOpen, hooks.FailClosed:
		default:
			note("has on_error %q; say what an error or a timeout does: \"allow\" (fail open) or \"block\" (fail closed)", h.OnError)
		}
		if len(h.Match) > maxHookMatch {
			note("matches %d subjects; at most %d", len(h.Match), maxHookMatch)
		}
		for _, m := range h.Match {
			if problem := s.hookMatchProblem(hooks.Point(h.Point), m); problem != "" {
				note("%s", problem)
			}
		}
		if bad {
			continue
		}
		s.hookBindings = append(s.hookBindings, hooks.Binding{
			Name: h.Name, Point: hooks.Point(h.Point), URL: h.URL, Secret: h.Secret,
			Timeout: timeout, OnError: h.OnError, Match: append([]string(nil), h.Match...),
		})
	}
	return problems
}

// hookURLProblem refuses anything but an absolute https URL with a host and no credentials.
func hookURLProblem(raw string) string {
	u, err := url.Parse(raw)
	switch {
	case raw == "" || err != nil:
		return fmt.Sprintf("has url %q, which is not a URL", raw)
	case u.Scheme != "https":
		return fmt.Sprintf("has url %q; a hook is called over https only", raw)
	case u.Host == "":
		return fmt.Sprintf("has url %q with no host", raw)
	case u.User != nil:
		return "has credentials in its url; the request is signed with the named secret instead"
	case u.Fragment != "":
		return fmt.Sprintf("has url %q with a fragment", raw)
	}
	return ""
}

// hookMatchProblem checks one match entry against what the point's subjects are.
func (s *Set) hookMatchProblem(p hooks.Point, name string) string {
	switch p {
	case hooks.BeforeGrant, hooks.AfterMatchResult:
		if _, ok := s.classes[name]; !ok {
			return fmt.Sprintf("matches %q, which is not a declared reward class", name)
		}
	case hooks.BeforePurchase:
		if id, ok := strings.CutPrefix(name, StoreHookPrefix); ok {
			if _, ok := s.StoreProducts().Product(id); !ok {
				return fmt.Sprintf("matches %q, which is not a product in %s", name, NamespaceStoreProducts)
			}
			return ""
		}
		if _, ok := s.offers[name]; !ok {
			return fmt.Sprintf("matches %q, which is not a shop offer", name)
		}
	case hooks.BeforeSpend:
		if _, ok := s.pools[name]; !ok {
			return fmt.Sprintf("matches %q, which is not a gacha pool", name)
		}
	}
	return ""
}
