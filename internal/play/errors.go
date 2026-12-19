package play

import "errors"

// Sentinels returned by this package. Callers use errors.Is; the HTTP handler
// maps them to 400/502 without leaking upstream HTML to the player.
var (
	// ErrBadPlaylist means the upstream body is not a usable HLS playlist.
	ErrBadPlaylist = errors.New("play: invalid playlist")
	// ErrBadKey means an AES-128 key was not 16 raw bytes (or 32 hex chars).
	ErrBadKey = errors.New("play: invalid AES-128 key")
	// ErrBadIV means an EXT-X-KEY IV was not valid hex or was too long.
	ErrBadIV = errors.New("play: invalid AES-128 IV")
	// ErrUpstream means fetching the playlist/segment/key failed.
	ErrUpstream = errors.New("play: upstream request failed")
	// ErrHTMLManifest means a playlist URL answered HTML instead of HLS.
	ErrHTMLManifest = errors.New("play: manifest response is HTML")
	// ErrInvalidContentRange means a first-segment 206 did not prove a complete
	// zero-based prefix of the segment.
	ErrInvalidContentRange = errors.New("play: invalid first-segment Content-Range")
	// ErrNotMedia means the sampled body cannot be a media segment (an HTML/JSON
	// error page, image/document, or an unrecognized body below the sample floor).
	// A recognized but truncated media container is sample_failed instead.
	ErrNotMedia = errors.New("play: response is not a media segment")
	// ErrTooLarge means an upstream body exceeded the configured limit.
	ErrTooLarge = errors.New("play: upstream response too large")
	// ErrPlaylistNotMedia means the address answered with a *valid* HLS playlist
	// that carries no media segment: a master playlist (variant selecton belongs
	// to the playback entry, not to a verification pass) or an empty media
	// playlist. It is not a broken manifest.
	ErrPlaylistNotMedia = errors.New("play: playlist is valid but has no media segment")
	// ErrSegmentUnproven means the first segment's bytes arrived but match no
	// container this build recognizes (AES-128 ciphertext, an unknown format). The
	// network path is proven; the media is not. It is deliberately distinct from
	// ErrNotMedia, which means the bytes are provably not media.
	ErrSegmentUnproven = errors.New("play: segment bytes are not a recognized media container")
	// ErrEpisodeOutOfRange means the requested 1-based episode number is
	// larger than every line of the CMS item. It is a client error (400), not
	// an upstream failure.
	ErrEpisodeOutOfRange = errors.New("play: episode out of range")
)

// the two failures the stable /hls?tmdb= entry must tell apart.
var (
	// ErrTitleNotFound means the requested TMDB id is not in the registry.
	// `rk serve` maps store.ErrNotFound onto it; the handler answers 404.
	ErrTitleNotFound = errors.New("play: title not found")
	// ErrRegistryUnavailable means the registry could not be read at all
	// (missing database, permissions). It is not the caller's mistake: the
	// handler answers 503. /seg.ts keeps working because it never reads the
	// registry.
	ErrRegistryUnavailable = errors.New("play: registry unavailable")
)
