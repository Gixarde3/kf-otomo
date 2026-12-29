package fanout

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/valkey-io/valkey-go"
)

// TypingKeyPrefix is the Valkey key of a channel's typing set: chat:typing:<channel id>.
//
// This is the one piece of state chat keeps in Valkey, and it is ephemeral by construction: a
// sorted set of player ids scored by the millisecond their typing expires, with a TTL on the key
// itself, so a channel that goes quiet leaves nothing behind. Losing it (a flush, a restart,
// Valkey down) costs a "…" indicator and nothing else.
const TypingKeyPrefix = "chat:typing:"

// Typer is one player seen typing, until Expires.
type Typer struct {
	Player  string
	Expires time.Time
}

// Typing is the ephemeral who-is-typing state of a channel.
type Typing interface {
	// Set marks playerID as typing in channelID for ttl, or clears it. It announces a change of
	// the set (not a mere refresh) on the typing topic.
	Set(ctx context.Context, channelID, playerID string, typing bool, ttl time.Duration) error
	// Active returns the players whose typing has not expired, ordered by player id.
	Active(ctx context.Context, channelID string) ([]Typer, error)
}

// Set implements Typing on Valkey: purge the expired members, add or remove this one, refresh the
// key's TTL, and publish when the set changed.
func (v *Valkey) Set(ctx context.Context, channelID, playerID string, typing bool, ttl time.Duration) error {
	key := TypingKeyPrefix + channelID
	now := time.Now()
	nowMs := strconv.FormatInt(now.UnixMilli(), 10)
	b := v.client.B()

	var changed bool
	if typing {
		expires := float64(now.Add(ttl).UnixMilli())
		res := v.client.DoMulti(ctx,
			b.Zremrangebyscore().Key(key).Min("-inf").Max(nowMs).Build(),
			b.Zadd().Key(key).ScoreMember().ScoreMember(expires, playerID).Build(),
			// The key outlives its members by a second, and every refresh moves it: an idle
			// channel's set disappears on its own.
			b.Pexpire().Key(key).Milliseconds((ttl + time.Second).Milliseconds()).Build(),
		)
		for _, r := range res {
			if err := r.Error(); err != nil {
				return fmt.Errorf("set typing in %s: %w", channelID, err)
			}
		}
		// ZADD answers the number of members that were not there: 1 is a player who started
		// typing, 0 a refresh.
		added, err := res[1].AsInt64()
		if err != nil {
			return fmt.Errorf("set typing in %s: %w", channelID, err)
		}
		changed = added > 0
	} else {
		removed, err := v.client.Do(ctx, b.Zrem().Key(key).Member(playerID).Build()).AsInt64()
		if err != nil {
			return fmt.Errorf("clear typing in %s: %w", channelID, err)
		}
		changed = removed > 0
	}
	if changed {
		return v.publish(ctx, TypingTopic(channelID), "")
	}
	return nil
}

// Active implements Typing on Valkey.
func (v *Valkey) Active(ctx context.Context, channelID string) ([]Typer, error) {
	now := time.Now()
	cmd := v.client.B().Zrangebyscore().Key(TypingKeyPrefix + channelID).
		Min("(" + strconv.FormatInt(now.UnixMilli(), 10)).Max("+inf").Withscores().Build()
	entries, err := v.client.Do(ctx, cmd).AsZScores()
	if err != nil {
		return nil, fmt.Errorf("read typing in %s: %w", channelID, err)
	}
	out := make([]Typer, 0, len(entries))
	for _, e := range entries {
		out = append(out, Typer{Player: e.Member, Expires: time.UnixMilli(int64(e.Score))})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Player < out[j].Player })
	return out, nil
}

// Subscribe feeds hub from Valkey until ctx ends: one pattern subscription (chat.*) hears every
// message and typing notification, and each wakes the long polls on its channel. A dropped
// connection is retried; while it is down the long polls fall back to their own re-check, so a
// missed notification delays an answer and loses nothing.
func (v *Valkey) Subscribe(ctx context.Context, hub *Hub, onError func(error)) {
	for ctx.Err() == nil {
		err := v.client.Receive(ctx, v.client.B().Psubscribe().Pattern(TopicPrefix+"*").Build(), func(msg valkey.PubSubMessage) {
			if channelID, kind, ok := ChannelOfTopic(msg.Channel); ok {
				hub.notify(channelID, kind)
			}
		})
		if err != nil && ctx.Err() == nil && onError != nil {
			onError(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// Memory is Typing in process, with its notifications going straight to a hub: what a test uses
// where production uses Valkey.
type Memory struct {
	Hub *Hub
	Now func() time.Time

	mu   sync.Mutex
	sets map[string]map[string]time.Time
}

func (m *Memory) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// Set implements Typing.
func (m *Memory) Set(_ context.Context, channelID, playerID string, typing bool, ttl time.Duration) error {
	m.mu.Lock()
	if m.sets == nil {
		m.sets = map[string]map[string]time.Time{}
	}
	set := m.sets[channelID]
	if set == nil {
		set = map[string]time.Time{}
		m.sets[channelID] = set
	}
	now := m.now()
	for p, exp := range set {
		if !exp.After(now) {
			delete(set, p)
		}
	}
	_, was := set[playerID]
	changed := false
	if typing {
		set[playerID] = now.Add(ttl)
		changed = !was
	} else if was {
		delete(set, playerID)
		changed = true
	}
	m.mu.Unlock()
	if changed && m.Hub != nil {
		m.Hub.NotifyTyping(channelID)
	}
	return nil
}

// Active implements Typing.
func (m *Memory) Active(_ context.Context, channelID string) ([]Typer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	var out []Typer
	for p, exp := range m.sets[channelID] {
		if exp.After(now) {
			out = append(out, Typer{Player: p, Expires: exp})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Player < out[j].Player })
	return out, nil
}
