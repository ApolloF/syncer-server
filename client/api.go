package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/ApolloF/syncer-server/protocol"
)

func gamePath(game, rest string) string { return "/games/" + url.PathEscape(game) + rest }

// Server is GET /server: what the server is and accepts. It needs no token.
func (c *Client) Server(ctx context.Context) (protocol.ServerInfo, error) {
	var info protocol.ServerInfo
	err := c.exchange(ctx, request{method: http.MethodGet, path: "/server", anonymous: true}, &info)
	return info, err
}

// Library is GET /library: the user, quota, retention and PCs.
func (c *Client) Library(ctx context.Context) (protocol.Library, error) {
	var lib protocol.Library
	err := c.call(ctx, http.MethodGet, "/library", nil, &lib)
	return lib, err
}

// Games is GET /games: every game with every PC's head.
func (c *Client) Games(ctx context.Context) ([]protocol.Game, error) {
	var list protocol.GameList
	if err := c.call(ctx, http.MethodGet, "/games", nil, &list); err != nil {
		return nil, err
	}
	return list.Games, nil
}

// Checkin tells the server each game's current tree on this PC and returns
// the ids of the games whose head here differs or is missing, which need a
// commit. The games it does not return get their head marked as checked.
func (c *Client) Checkin(ctx context.Context, games []protocol.GameTree) (stale []string, err error) {
	var res protocol.CheckinResult
	if err := c.call(ctx, http.MethodPost, "/checkin", protocol.Checkin{Games: games}, &res); err != nil {
		return nil, err
	}
	return res.Stale, nil
}

// Missing returns the hashes (of those asked) that the library lacks; a blob
// the server marked corrupt counts as missing. Any number of hashes may be
// asked: they go out in requests of protocol.MaxCheckHashes.
func (c *Client) Missing(ctx context.Context, hashes []string) ([]string, error) {
	var missing []string
	seen := make(map[string]bool, len(hashes))
	var batch []string
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		var res protocol.BlobCheckResult
		if err := c.call(ctx, http.MethodPost, "/blobs/check", protocol.BlobCheck{Hashes: batch}, &res); err != nil {
			return err
		}
		missing = append(missing, res.Missing...)
		batch = nil
		return nil
	}
	for _, h := range hashes {
		if !protocol.ValidHash(h) {
			return nil, fmt.Errorf("client: %q is not a SHA-256 in lowercase hex", h)
		}
		if seen[h] {
			continue
		}
		seen[h] = true
		batch = append(batch, h)
		if len(batch) == protocol.MaxCheckHashes {
			if err := flush(); err != nil {
				return nil, err
			}
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return missing, nil
}

// Commit stores m as a restore point of m.Game. clientRef is random per
// commit and kept by the caller until Commit returns without an error: a
// repeated call with the same clientRef, after a lost answer, returns the
// first result. A commit of missing files fails with a *protocol.Error of
// code missing_blobs whose Missing lists them; nothing is stored then.
func (c *Client) Commit(ctx context.Context, m protocol.Manifest, clientRef string) (protocol.Snapshot, error) {
	var snap protocol.Snapshot
	if clientRef == "" {
		return snap, errors.New("client: a commit needs a clientRef")
	}
	m.ClientRef = clientRef
	data, err := protocol.MarshalManifest(&m)
	if err != nil {
		return snap, fmt.Errorf("client: the manifest is not valid: %w", err)
	}
	err = c.exchange(ctx, request{method: http.MethodPost, path: gamePath(m.Game, "/snapshots"),
		body: bytesBody(data), length: int64(len(data)), json: true}, &snap)
	return snap, err
}

// Snapshots lists a game's restore points of all PCs, newest first, limit at
// a time (0: the server's default). The page's Next, when set, is the before
// of the next call; before "" starts at the newest.
func (c *Client) Snapshots(ctx context.Context, game, before string, limit int) (protocol.SnapshotPage, error) {
	q := url.Values{}
	if before != "" {
		q.Set("before", before)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var page protocol.SnapshotPage
	err := c.exchange(ctx, request{method: http.MethodGet, path: gamePath(game, "/snapshots"), query: q}, &page)
	return page, err
}

// Manifest returns one restore point's manifest, checked with
// protocol.Manifest.Validate: a server cannot feed a client a manifest
// whose tree or paths are wrong.
func (c *Client) Manifest(ctx context.Context, snapshotID string) (*protocol.Manifest, error) {
	var m *protocol.Manifest
	err := c.retry(ctx, false, func() error {
		resp, err := c.send(ctx, request{method: http.MethodGet, path: "/snapshots/" + url.PathEscape(snapshotID)})
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		m, err = protocol.DecodeManifest(resp.Body)
		if err != nil {
			return fmt.Errorf("client: the server's manifest: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return m, nil
}

// SetLabel renames a game.
func (c *Client) SetLabel(ctx context.Context, game, label string) error {
	return c.call(ctx, http.MethodPatch, gamePath(game, ""), protocol.GameLabel{Label: label}, nil)
}

// Trash asks to move a game to the trash. When another PC still backs it up
// the answer has Trashed false and KeptBy naming those PCs; only this PC's
// head was dropped then.
func (c *Client) Trash(ctx context.Context, game string) (protocol.TrashResult, error) {
	var res protocol.TrashResult
	err := c.call(ctx, http.MethodPost, gamePath(game, "/trash"), nil, &res)
	return res, err
}

// Copy adds every restore point of game from to game to by reference (the
// game is created when it does not exist). It makes no head.
func (c *Client) Copy(ctx context.Context, from, to string) (protocol.CopyResult, error) {
	var res protocol.CopyResult
	err := c.call(ctx, http.MethodPost, gamePath(from, "/copy"), protocol.CopyRequest{To: to}, &res)
	return res, err
}

// Pin pins a restore point so retention keeps it. Only the web UI unpins.
func (c *Client) Pin(ctx context.Context, snapshotID string) error {
	return c.call(ctx, http.MethodPost, "/snapshots/"+url.PathEscape(snapshotID)+"/pin", nil, nil)
}

// UpdateDevice renames this PC or sets its Syncthing id and app version;
// a field left nil is unchanged.
func (c *Client) UpdateDevice(ctx context.Context, u protocol.DeviceUpdate) error {
	return c.call(ctx, http.MethodPatch, "/device", u, nil)
}

// Unpair removes this PC from the server. Its restore points stay.
func (c *Client) Unpair(ctx context.Context) error {
	return c.call(ctx, http.MethodDelete, "/device", nil, nil)
}
