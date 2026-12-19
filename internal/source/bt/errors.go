// Package bt implements the BitTorrent source adapter: search releases on a
// Prowlarr indexer, pick one with a deterministic policy, hand it to
// qBittorrent, and materialize finished files into the media library.
//
// The package talks HTTP only. It never edits Prowlarr's or qBittorrent's
// configuration and never removes downloaded source files: qBittorrent keeps
// seeding from them.
package bt

import "errors"

var (
	// ErrUnauthorized means the upstream rejected the credentials. Callers get
	// an actionable message instead of a bare 401, because the key lives in an
	// environment variable that is easy to forget.
	ErrUnauthorized = errors.New("bt: unauthorized")

	// ErrTimeout means the request or the download wait exceeded its deadline.
	// The download itself keeps running in qBittorrent.
	ErrTimeout = errors.New("bt: timeout")

	// ErrTorrentNotFound means qBittorrent has no torrent with the given hash.
	// A finished download that was later removed lands here.
	ErrTorrentNotFound = errors.New("bt: torrent not found")

	// ErrNoUsableRelease means Select filtered every release out. It is not a
	// transport failure: the indexer answered, the policy rejected everything.
	ErrNoUsableRelease = errors.New("bt: no usable release")

	// ErrInvalidRelease means a release carried neither a magnet nor a
	// download URL, so it cannot be handed to a downloader.
	ErrInvalidRelease = errors.New("bt: release has no magnet or download URL")

	// ErrUnsafePath means a torrent file name would escape the download
	// directory. Such names come from hostile or broken torrents.
	ErrUnsafePath = errors.New("bt: unsafe torrent path")
)
