// Package rules is matchmaking.rules: the pools a party can queue in
// (design/19-milestone-2-plan.md). A pool is a rule set and not a group of servers.
//
// Team sizes, setting names and wait times are in no Go constant. They come from this
// document, so a game changes them with a Config release.
package rules

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Queue is how long a pool's parties wait.
type Queue struct {
	ExpandAfterSeconds int      `json:"expand_after_seconds"`
	MaxWaitSeconds     int      `json:"max_wait_seconds"`
	ExpandTo           []string `json:"expand_to"`
}

// Pool is one rule set.
type Pool struct {
	MatchSize    int                 `json:"match_size"`
	PartyMaxSize int                 `json:"party_max_size"`
	Lobby        map[string][]string `json:"lobby"`
	Transport    string              `json:"transport"`
	Meta         json.RawMessage     `json:"meta,omitempty"`
	Queue        Queue               `json:"queue"`
}

// ExpandAfter is how long the oldest party waits before expand_to applies (R16).
func (p Pool) ExpandAfter() time.Duration {
	return time.Duration(p.Queue.ExpandAfterSeconds) * time.Second
}

// MaxWait is how long a party waits before it is told the queue timed out (R15).
func (p Pool) MaxWait() time.Duration {
	return time.Duration(p.Queue.MaxWaitSeconds) * time.Second
}

// Accepts reports whether a party's canonical settings_key fits the pool's lobby filter
// (R8). Settings are a filter, not a hint: a setting the pool filters on must be present
// with one of its values. The key is store.SettingsKey's k=v pairs joined by '&', where
// neither half may hold '&' or '='; a pair without '=' is refused.
func (p Pool) Accepts(settingsKey string) bool {
	values := map[string]string{}
	if settingsKey != "" {
		for _, pair := range strings.Split(settingsKey, "&") {
			name, value, ok := strings.Cut(pair, "=")
			if !ok {
				return false
			}
			values[name] = value
		}
	}
	for name, allowed := range p.Lobby {
		if !slices.Contains(allowed, values[name]) {
			return false
		}
	}
	return true
}

// Rules is the whole document. It is immutable once loaded.
type Rules struct {
	DefaultPool string          `json:"default_pool"`
	Pools       map[string]Pool `json:"pools"`
}

// Parse reads a document and checks what the schema cannot say. lobby is session.rules'
// settings and their allowed values; a nil lobby skips only that check, for a release
// with no session.rules. Any problem refuses the whole document, and every problem is
// named at once.
func Parse(doc []byte, lobby map[string][]string) (*Rules, error) {
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.DisallowUnknownFields()
	var r Rules
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("matchmaking.rules: %w", err)
	}

	var problems []string
	check := func(ok bool, format string, args ...any) {
		if !ok {
			problems = append(problems, fmt.Sprintf(format, args...))
		}
	}
	if _, ok := r.Pools[r.DefaultPool]; !ok {
		problems = append(problems, fmt.Sprintf("default_pool %q is not a pool", r.DefaultPool))
	}
	check(len(r.Pools) > 0, "no pools")
	for _, id := range slices.Sorted(maps.Keys(r.Pools)) {
		p := r.Pools[id]
		check(p.MatchSize >= 1 && p.MatchSize <= 64, "pool %s: match_size %d is not 1 to 64", id, p.MatchSize)
		// R11: a party no match could hold would sit at the head of its lane for ever.
		check(p.PartyMaxSize >= 1 && p.PartyMaxSize <= p.MatchSize,
			"pool %s: party_max_size %d is not 1 to match_size %d", id, p.PartyMaxSize, p.MatchSize)
		check(p.Queue.MaxWaitSeconds >= 1, "pool %s: max_wait_seconds must be at least 1", id)
		check(p.Queue.ExpandAfterSeconds >= 0 && p.Queue.MaxWaitSeconds >= p.Queue.ExpandAfterSeconds,
			"pool %s: max_wait_seconds %d is under expand_after_seconds %d", id, p.Queue.MaxWaitSeconds, p.Queue.ExpandAfterSeconds)
		check(p.Transport != "", "pool %s: no transport", id)
		for _, to := range p.Queue.ExpandTo {
			_, ok := r.Pools[to]
			check(ok, "pool %s: expand_to names %q, which is not a pool", id, to)
			check(to != id, "pool %s: expand_to names itself", id)
		}
		if lobby == nil {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(p.Lobby)) {
			allowed, ok := lobby[name]
			check(ok, "pool %s: lobby setting %q is not in session.rules", id, name)
			for _, v := range p.Lobby[name] {
				check(!ok || slices.Contains(allowed, v), "pool %s: lobby %s value %q is not allowed by session.rules", id, name, v)
			}
		}
	}
	if cycle := expandCycle(r.Pools); cycle != "" {
		problems = append(problems, "expand_to loops: "+cycle)
	}
	if len(problems) > 0 {
		return nil, errors.New("matchmaking.rules: " + strings.Join(problems, "; "))
	}
	return &r, nil
}

// expandCycle returns a loop in the expand_to graph as "a -> b -> a", or "".
func expandCycle(pools map[string]Pool) string {
	const visiting, done = 1, 2
	state := map[string]int{}
	var walk func(id string, path []string) string
	walk = func(id string, path []string) string {
		path = append(path, id)
		switch state[id] {
		case visiting:
			return strings.Join(path[slices.Index(path, id):], " -> ")
		case done:
			return ""
		}
		state[id] = visiting
		for _, to := range pools[id].Queue.ExpandTo {
			if cycle := walk(to, path); cycle != "" {
				return cycle
			}
		}
		state[id] = done
		return ""
	}
	for _, id := range slices.Sorted(maps.Keys(pools)) {
		if cycle := walk(id, nil); cycle != "" {
			return cycle
		}
	}
	return ""
}

// lobbySettings reads session.rules' lobby settings as name to allowed values.
func lobbySettings(doc []byte) (map[string][]string, error) {
	var s struct {
		Lobby struct {
			Settings map[string]struct {
				Allowed []string `json:"allowed"`
			} `json:"settings"`
		} `json:"lobby"`
	}
	if err := json.Unmarshal(doc, &s); err != nil {
		return nil, fmt.Errorf("session.rules: %w", err)
	}
	out := make(map[string][]string, len(s.Lobby.Settings))
	for name, setting := range s.Lobby.Settings {
		out[name] = setting.Allowed
	}
	return out, nil
}
