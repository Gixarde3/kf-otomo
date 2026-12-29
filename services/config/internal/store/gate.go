package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"
)

// HeadGate is a channel head as the update-gate rules see it (design/25-ops-gates.md):
// the release's gate, to compare a candidate with, and its content, so a gate-only
// republish (R14) can publish a new release whose versions and assets are the head's.
type HeadGate struct {
	ReleaseID        int64
	MinClientVersion string
	ClientUpdate     json.RawMessage // nil when the head has no gate
	Versions         []PublishVersion
	AssetSHA256      []string
}

// HeadGate reads the channel's head. An unknown channel is ErrChannelNotFound.
func (d *DB) HeadGate(ctx context.Context, channel string) (HeadGate, error) {
	var (
		g         HeadGate
		raw       []byte
		serverRaw *[]byte
	)
	err := d.Pool.QueryRow(ctx, `
		SELECT r.release_id, r.min_client_version, r.manifest, r.server_manifest
		FROM channel_head h JOIN release r ON r.release_id = h.release_id
		WHERE h.channel = $1`, channel).Scan(&g.ReleaseID, &g.MinClientVersion, &raw, &serverRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return HeadGate{}, ErrChannelNotFound
	}
	if err != nil {
		return HeadGate{}, fmt.Errorf("store: read channel head: %w", err)
	}
	var doc manifestDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return HeadGate{}, fmt.Errorf("store: decode head manifest: %w", err)
	}
	server, err := serverConfig(serverRaw)
	if err != nil {
		return HeadGate{}, fmt.Errorf("store: decode head server manifest: %w", err)
	}
	g.ClientUpdate = doc.ClientUpdate
	for _, configs := range []map[string]manifestConfig{doc.Config, server} {
		for ns, c := range configs {
			g.Versions = append(g.Versions, PublishVersion{Namespace: ns, Version: c.Version})
		}
	}
	sort.Slice(g.Versions, func(i, j int) bool { return g.Versions[i].Namespace < g.Versions[j].Namespace })
	assets := doc.assetList()
	g.AssetSHA256 = make([]string, 0, len(assets))
	for _, a := range assets {
		g.AssetSHA256 = append(g.AssetSHA256, a.SHA256)
	}
	return g, nil
}
