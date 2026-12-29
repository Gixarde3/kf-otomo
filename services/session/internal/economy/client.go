// Package economy is Session's client for the one read it makes of economy's internal API:
// a catalogue entry, and whether a player holds it.
//
// It exists because a display slot has to be checked against the thing it points at — the item
// must be in the catalogue, it must be displayable in that slot, and the player must own it — and
// those three facts are economy's. The check happens once, when the slot is set; nothing here runs
// on a read (see internal/store/display.go for why).
//
// Every call presents economy_session.key (D4). Economy has no route for this on the gateway:
// Session reaches it on otomo-net only.
package economy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// CallTimeout bounds one call. The read is two indexed lookups behind one service; five seconds is
// the same budget Session gives the Allocator, and long enough that a slow-but-alive economy does
// not turn a player's tap into an error.
const CallTimeout = 5 * time.Second

// The answers this client distinguishes. A refusal it does not know is ErrUnexpectedAnswer, which
// the API layer turns into a 500: an answer Session cannot read is Session's problem to fix, not
// something to report to a player as their mistake.
var (
	// ErrItemUnknown: economy's rules do not declare this item.
	ErrItemUnknown = errors.New("economy: the item is not in the catalogue (item_unknown)")
	// ErrNotConfigured: no URL or key, so there is nothing to call.
	ErrNotConfigured = errors.New("economy: no URL or key configured")
	// ErrUnavailable: economy could not be reached at all (not deployed: its compose profile is
	// off, or it is down). Nothing was answered, so nothing is known about the item.
	ErrUnavailable = errors.New("economy: unreachable")
	// ErrUnexpectedAnswer: a status or body this client does not understand.
	ErrUnexpectedAnswer = errors.New("economy: unexpected answer")
)

// Item is one catalogue entry. Owned is empty when the caller asked about no player, and false
// when the player asked about holds none of it — the two are different answers and the pointer is
// what keeps them apart.
type Item struct {
	Item        string          `json:"item"`
	Stackable   bool            `json:"stackable"`
	MaxStack    int64           `json:"max_stack"`
	DisplaySlot string          `json:"display_slot"`
	Attrs       json.RawMessage `json:"attrs"`
	Owned       *bool           `json:"owned"`
}

// Owns reports whether the player the read named holds the item. A read that named nobody answers
// false, because "nobody was asked" is not evidence of ownership.
func (i Item) Owns() bool { return i.Owned != nil && *i.Owned }

// Displayable reports whether the item can fill slot: it must declare a display slot, and it must
// be this one. An item with no display slot is not displayable anywhere, and an item that declares
// a different slot belongs somewhere else on the card.
func (i Item) Displayable(slot string) bool { return i.DisplaySlot != "" && i.DisplaySlot == slot }

// Client calls economy. The zero value is not usable; build it with New.
type Client struct {
	base string
	key  string
	http *http.Client
}

// New returns a client for economy at baseURL, presenting key.
func New(baseURL, key string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &Client{base: strings.TrimRight(baseURL, "/"), key: key, http: httpClient}
}

// Item reads the catalogue entry called itemID, and whether playerID holds it.
func (c *Client) Item(ctx context.Context, itemID, playerID string) (*Item, error) {
	if c == nil || c.base == "" || c.key == "" {
		return nil, ErrNotConfigured
	}
	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()

	path := "/internal/economy/items/" + url.PathEscape(itemID)
	if playerID != "" {
		path += "?player_id=" + url.QueryEscape(playerID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: GET %s: %w", ErrUnavailable, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("economy: read GET %s: %w", path, err)
	}

	if resp.StatusCode == http.StatusOK {
		var out Item
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, fmt.Errorf("%w: GET %s: %v", ErrUnexpectedAnswer, path, err)
		}
		return &out, nil
	}

	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &e)
	if e.Error.Code == "item_unknown" {
		return nil, ErrItemUnknown
	}
	return nil, fmt.Errorf("%w: GET %s: status %d code %q", ErrUnexpectedAnswer, path, resp.StatusCode, e.Error.Code)
}
