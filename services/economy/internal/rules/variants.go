package rules

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/otomo-live/otomo/services/economy/internal/experiment"
)

// Experiment variants of prices and rewards (design/37 §10.3).
//
// A price or a reward is money, so its variant is resolved here, on the server, from the
// player's assignment: never by a client, which could claim any variant it liked. One release
// carries every variant: an offer or a track names an experiment with "$experiment" and lists
// what each variant changes under "$variants". A player enrolled in one of those variants buys
// at that variant's price and is paid that variant's reward; every other player (not enrolled,
// the experiment not serving, a variant the point does not list) gets the values as written,
// which are the control's.
//
// What may vary is deliberately narrow:
//
//   - an offer's cost, grants and limit (economy.shop);
//   - the reward class each step of a track pays, with the same number of steps and the same
//     targets (economy.tasks), so a player's progress and claimed steps mean the same thing in
//     every variant and when the experiment ends.
//
// Gacha rates, the trust policy and the reward classes themselves are never varied (§8): a
// variant point anywhere in economy.gacha, economy.trust or under economy.rules /classes refuses
// the release, as Config refuses the draft. Neither are store products (design/47): a real-money
// purchase grants what its product says at the store's price, and a refund reverses exactly that.

// NamespaceExperiments is the experiment definitions, read from the same bundle so a release's
// prices and the experiments they name are always the same release's.
const NamespaceExperiments = experiment.Namespace

// OfferVariant is what one variant changes about an offer. An absent member keeps the offer's.
type OfferVariant struct {
	Cost   []Granted `json:"cost,omitempty"`
	Grants []Granted `json:"grants,omitempty"`
	Limit  *Limit    `json:"limit,omitempty"`
}

// TrackVariant is what one variant changes about a track: its steps, which must keep the
// track's targets and change only the reward class each pays.
type TrackVariant struct {
	Steps []Step `json:"steps"`
}

// loadExperiments reads the definitions. A missing document is no experiments. A document that
// cannot be read is a problem only when something names an experiment, which loadVariants
// reports; until then the economy does not need it.
func (s *Set) loadExperiments(docs map[string][]byte) {
	raw, ok := docs[NamespaceExperiments]
	if !ok || len(raw) == 0 {
		return
	}
	var doc experiment.Document
	if err := json.Unmarshal(raw, &doc); err != nil {
		s.experimentsErr = err
		return
	}
	s.experiments = doc
}

// forbiddenVariantPoints reports a variant point in a document that holds gacha rates or loot
// tables (design/37 §8).
func forbiddenVariantPoints(docs map[string][]byte) []string {
	var problems []string
	for _, ns := range []string{NamespaceGacha, NamespaceTrust, NamespaceRules, NamespaceStoreProducts} {
		raw, ok := docs[ns]
		if !ok {
			continue
		}
		var v any
		if json.Unmarshal(raw, &v) != nil {
			continue // the document's own parse reports it
		}
		for _, p := range experiment.Points(v) {
			if reason, bad := experiment.ForbiddenPoint(ns, p.Pointer); bad {
				problems = append(problems, fmt.Sprintf("%s: a variant point at %q is refused: %s", ns, p.Pointer, reason))
			}
		}
	}
	return problems
}

// checkPoint validates a variant point's experiment and variant ids against the definitions.
func (s *Set) checkPoint(where, exp string, variants []string) []string {
	if s.experimentsErr != nil {
		return []string{fmt.Sprintf("%s names experiment %q, but the %s document cannot be read: %v", where, exp, NamespaceExperiments, s.experimentsErr)}
	}
	d, ok := s.experiments.Find(exp)
	if !ok {
		return []string{fmt.Sprintf("%s names experiment %q, which the release does not define", where, exp)}
	}
	var problems []string
	for _, v := range variants {
		if !d.HasVariant(v) {
			problems = append(problems, fmt.Sprintf("%s lists variant %q, which experiment %q does not have", where, v, exp))
		}
	}
	if len(variants) == 0 {
		problems = append(problems, fmt.Sprintf("%s names experiment %q but lists no variant", where, exp))
	}
	return problems
}

// merged is o with variant v's members in place.
func (o Offer) merged(v OfferVariant) Offer {
	out := o
	out.Experiment, out.Variants = "", nil
	if v.Cost != nil {
		out.Cost = v.Cost
	}
	if v.Grants != nil {
		out.Grants = v.Grants
	}
	if v.Limit != nil {
		out.Limit = *v.Limit
	}
	return out
}

// Viewer is the player a price or a reward is resolved for, at a time. Enrolled answers the
// variant Session enrolled the player in for a conditional experiment (one with an eligibility
// expression, which only Session can evaluate); nil, or "", is not enrolled.
type Viewer struct {
	PlayerID string
	Now      time.Time
	Enrolled func(experiment string) string
}

// variantOf is the viewer's variant in experiment exp, "" when not enrolled. An unconditional
// experiment's is computed here from the bucket; a conditional one's is Session's.
func (s *Set) variantOf(exp string, v Viewer) string {
	if s == nil || exp == "" {
		return ""
	}
	d, ok := s.experiments.Find(exp)
	if !ok || !d.Serving(v.Now) {
		return ""
	}
	if d.Conditional() {
		if v.Enrolled == nil {
			return ""
		}
		if got := v.Enrolled(exp); d.HasVariant(got) {
			return got
		}
		return ""
	}
	return experiment.Assign(d, v.PlayerID)
}

// Conditional reports whether any offer or track names a conditional experiment, so a caller
// knows whether it needs to ask Session at all.
func (s *Set) Conditional(exp string) bool {
	if s == nil {
		return false
	}
	d, ok := s.experiments.Find(exp)
	return ok && d.Conditional()
}

// OfferFor is offer id as the viewer sees it: the player's variant's cost, grants and limit
// when the offer is a variant point the player is enrolled in, the offer as written otherwise.
// variant names the variant applied, "" for the offer as written.
func (s *Set) OfferFor(id string, viewer Viewer) (o Offer, variant string, ok bool) {
	o, ok = s.Offer(id)
	if !ok || o.Experiment == "" {
		return o, "", ok
	}
	v := s.variantOf(o.Experiment, viewer)
	if resolved, listed := s.offerVariants[id][v]; listed {
		return resolved, v, true
	}
	return o.merged(OfferVariant{}), "", true
}

// PlayerOffers lists the shop as the viewer sees it, sorted by id.
func (s *Set) PlayerOffers(viewer Viewer) []Offer {
	if s == nil {
		return nil
	}
	out := make([]Offer, 0, len(s.offerIDs))
	for _, id := range s.offerIDs {
		o, _, _ := s.OfferFor(id, viewer)
		out = append(out, o)
	}
	return out
}

// ResolveTrack is t as playerID sees it at now: the player's variant's step rewards when the
// track is a variant point the player is enrolled in, the track as written otherwise. Every path
// that pays a step resolves the track first, so the player is paid their variant's reward.
func (s *Set) ResolveTrack(t Track, viewer Viewer) Track {
	if s == nil || t.Experiment == "" {
		return t
	}
	v := s.variantOf(t.Experiment, viewer)
	out := t
	out.Experiment, out.Variants = "", nil
	if tv, listed := s.trackVariants[t.ID][v]; listed {
		out.Steps = tv.Steps
	}
	return out
}

// TrackFor is track id as the viewer sees it (ResolveTrack).
func (s *Set) TrackFor(id string, viewer Viewer) (Track, bool) {
	t, ok := s.Track(id)
	if !ok {
		return t, false
	}
	return s.ResolveTrack(t, viewer), true
}

// PlayerTracks lists the tracks as the viewer sees them, sorted by id.
func (s *Set) PlayerTracks(viewer Viewer) []Track {
	if s == nil {
		return nil
	}
	out := make([]Track, 0, len(s.trackIDs))
	for _, id := range s.trackIDs {
		out = append(out, s.ResolveTrack(s.tracks[id], viewer))
	}
	return out
}

// checkTrackVariants validates a track's variant point: known experiment and variants, and
// every variant's steps the same targets as the track's with a declared reward class each.
func (s *Set) checkTrackVariants(t Track) ([]string, map[string]TrackVariant) {
	if t.Experiment == "" {
		if len(t.Variants) > 0 {
			return []string{fmt.Sprintf("track %q lists $variants without $experiment", t.ID)}, nil
		}
		return nil, nil
	}
	ids := make([]string, 0, len(t.Variants))
	for v := range t.Variants {
		ids = append(ids, v)
	}
	sort.Strings(ids)
	problems := s.checkPoint(fmt.Sprintf("track %q", t.ID), t.Experiment, ids)
	out := map[string]TrackVariant{}
	for _, v := range ids {
		tv := t.Variants[v]
		if len(tv.Steps) != len(t.Steps) {
			problems = append(problems, fmt.Sprintf("track %q variant %q has %d steps; a variant keeps the track's %d and changes only what each pays", t.ID, v, len(tv.Steps), len(t.Steps)))
			continue
		}
		for i, step := range tv.Steps {
			if step.Target != t.Steps[i].Target {
				problems = append(problems, fmt.Sprintf("track %q variant %q step %d has target %d; a variant keeps the track's target %d", t.ID, v, i, step.Target, t.Steps[i].Target))
			}
			if _, ok := s.classes[step.Class]; !ok {
				problems = append(problems, fmt.Sprintf("track %q variant %q step %d pays unknown reward class %q", t.ID, v, i, step.Class))
			}
		}
		out[v] = tv
	}
	return problems, out
}
