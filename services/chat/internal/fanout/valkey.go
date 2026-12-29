// Package fanout publishes a stored message on Valkey so every adapter can push it to its
// own socket.
//
// One message, one publish: the message is committed before this runs, so a publish that
// fails loses nothing (a reader's next read returns the row) and is logged rather than
// returned to the sender. Chat holds no state in Valkey — the topic is a notification, not a
// queue — so a flush or a restart costs at most the pushes in flight.
package fanout

import (
	"context"
	"fmt"

	"github.com/valkey-io/valkey-go"
)

// TopicPrefix is prepended to the channel id: chat.<channel id>. An adapter subscribes once
// per channel it has a socket listening on.
const TopicPrefix = "chat."

// Topic is the Valkey channel a message in channelID is published on.
func Topic(channelID string) string { return TopicPrefix + channelID }

// Valkey publishes on a Valkey client. Close it when the process ends.
type Valkey struct {
	client valkey.Client
}

// New returns a publisher connected to url. It does not ping: Valkey is a notification path,
// not a source of truth, so a deployment whose Valkey is briefly down should still start and
// still store messages. A publish that cannot reach it is logged by the caller.
func New(url string) (*Valkey, error) {
	opt, err := valkey.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parse CHAT_VALKEY_URL: %w", err)
	}
	// A URL with ?master_set= names Valkey Sentinels (its host and every &addr=), which share
	// the servers' credentials: the client asks them for the primary and follows a failover
	// (design/46 §5).
	if opt.Sentinel.MasterSet != "" && opt.Sentinel.Password == "" {
		opt.Sentinel.Username, opt.Sentinel.Password = opt.Username, opt.Password
	}
	// Client-side caching would have subscribers read stale values; nothing here uses GET,
	// but a cache in front of a publish connection is a surprise waiting for the first person
	// to add one.
	opt.DisableCache = true
	client, err := valkey.NewClient(opt)
	if err != nil {
		return nil, fmt.Errorf("open valkey: %w", err)
	}
	return &Valkey{client: client}, nil
}

// Publish sends payload on chat.<channelID>.
func (v *Valkey) Publish(ctx context.Context, channelID string, payload []byte) error {
	cmd := v.client.B().Publish().Channel(Topic(channelID)).Message(string(payload)).Build()
	if err := v.client.Do(ctx, cmd).Error(); err != nil {
		return fmt.Errorf("publish to %s: %w", Topic(channelID), err)
	}
	return nil
}

// Close releases the connection.
func (v *Valkey) Close() { v.client.Close() }

// publish sends message on an arbitrary topic; the typing notification uses it.
func (v *Valkey) publish(ctx context.Context, topic, message string) error {
	if err := v.client.Do(ctx, v.client.B().Publish().Channel(topic).Message(message).Build()).Error(); err != nil {
		return fmt.Errorf("publish to %s: %w", topic, err)
	}
	return nil
}
