package fanout

import (
	"strings"
	"sync"
)

// TypingTopicPrefix is prepended to the channel id for the typing notification:
// chat.typing.<channel id>. It sits under TopicPrefix on purpose, so one pattern subscription
// (chat.*) hears both the messages and the typing of every channel.
const TypingTopicPrefix = TopicPrefix + "typing."

// TypingTopic is the Valkey channel a change of channelID's typing set is announced on.
func TypingTopic(channelID string) string { return TypingTopicPrefix + channelID }

// Wake says what changed on a channel: its messages (a send, a translation settling) or who is
// typing. A waiter that only hears Typing need not re-read its messages.
type Wake uint8

const (
	WakeMessages Wake = 1 << iota
	WakeTyping
)

// ChannelOfTopic names the channel a notification on topic is about, what kind of change it
// announces, and whether the topic is one chat publishes at all.
func ChannelOfTopic(topic string) (string, Wake, bool) {
	if rest, ok := strings.CutPrefix(topic, TypingTopicPrefix); ok && rest != "" {
		return rest, WakeTyping, true
	}
	if rest, ok := strings.CutPrefix(topic, TopicPrefix); ok && rest != "" && !strings.HasPrefix(rest, "typing.") {
		return rest, WakeMessages, true
	}
	return "", 0, false
}

// Hub is the in-process side of the subscription: Valkey's pattern subscription (or a test) calls
// Notify, and every long poll waiting on that channel is woken.
//
// A wake carries no payload. It means "something about this channel changed, read it again",
// which is what makes a lost or duplicated notification harmless: the waiter's next read is the
// truth, and the notification only decides when it happens.
type Hub struct {
	mu      sync.Mutex
	waiters map[string]map[*waiter]struct{}
}

type waiter struct{ ch chan Wake }

// NewHub returns an empty hub.
func NewHub() *Hub { return &Hub{waiters: map[string]map[*waiter]struct{}{}} }

// Watch registers interest in channelID. The returned channel receives (at most one pending) wake
// each time the channel changes, with the kinds of change since it was last read merged; cancel
// must be called to release the registration.
//
// Register before reading, so a change between the read and the wait is not missed.
func (h *Hub) Watch(channelID string) (<-chan Wake, func()) {
	w := &waiter{ch: make(chan Wake, 1)}
	h.mu.Lock()
	set := h.waiters[channelID]
	if set == nil {
		set = map[*waiter]struct{}{}
		h.waiters[channelID] = set
	}
	set[w] = struct{}{}
	h.mu.Unlock()
	return w.ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if set := h.waiters[channelID]; set != nil {
			delete(set, w)
			if len(set) == 0 {
				delete(h.waiters, channelID)
			}
		}
	}
}

// Notify wakes every waiter on channelID because its messages changed.
func (h *Hub) Notify(channelID string) { h.notify(channelID, WakeMessages) }

// NotifyTyping wakes every waiter on channelID because who is typing changed.
func (h *Hub) NotifyTyping(channelID string) { h.notify(channelID, WakeTyping) }

func (h *Hub) notify(channelID string, kind Wake) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for w := range h.waiters[channelID] {
		k := kind
		select {
		case old := <-w.ch: // a wake is already pending: merge, so a message wake is never lost
			k |= old
		default:
		}
		w.ch <- k // every producer holds the hub's lock and the buffer is one, so this cannot block
	}
}

// Waiters reports how many registrations a channel has; tests use it to know a poll is parked.
func (h *Hub) Waiters(channelID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.waiters[channelID])
}
