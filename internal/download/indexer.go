package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"sync"

	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

type ReleaseClient interface {
	SearchQueries(context.Context, []string, []int, func(string, int, error)) ([]bt.Release, []error)
	Download(context.Context, string) ([]byte, error)
}

type ReleaseIndex struct {
	ID     string
	Client ReleaseClient
}

type Indexers []ReleaseIndex

func (indexes Indexers) Search(ctx context.Context, query SearchQuery) ([]Candidate, error) {
	type result struct {
		offers []Candidate
		err    error
	}
	results := make([]result, len(indexes))
	var group sync.WaitGroup
	var mu sync.Mutex
	if observe := query.Observe; observe != nil {
		query.Observe = func(text string, count int, err error) {
			mu.Lock()
			defer mu.Unlock()
			observe(text, count, err)
		}
	}
	slots := make(chan struct{}, 4)
	for i, index := range indexes {
		group.Add(1)
		go func() {
			defer group.Done()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				results[i].err = ctx.Err()
				return
			}
			results[i].offers, results[i].err = index.Search(ctx, query)
		}()
	}
	group.Wait()
	var offers []Candidate
	var failures []error
	for _, r := range results {
		offers = append(offers, r.offers...)
		if r.err != nil {
			failures = append(failures, r.err)
		}
	}
	if len(offers) == 0 && len(failures) > 0 {
		return nil, errors.Join(failures...)
	}
	return offers, nil
}

func (indexes Indexers) Hydrate(ctx context.Context, c *Candidate) error {
	for _, index := range indexes {
		if c != nil && c.Provider == index.ID {
			return index.Hydrate(ctx, c)
		}
	}
	return errors.New("download: unknown release provider")
}

func (a ReleaseIndex) Search(ctx context.Context, query SearchQuery) ([]Candidate, error) {
	queries := make([]string, 0, len(query.Titles)*2)
	offset := 0
	if query.BySeason && query.Attempt > 0 && len(query.Titles) > 0 {
		offset = query.Attempt % len(query.Titles)
	}
	for i := range query.Titles {
		title := strings.TrimSpace(query.Titles[(i+offset)%len(query.Titles)])
		if title == "" {
			continue
		}
		if query.BySeason {
			queries = append(queries, fmt.Sprintf("%s S%02d", title, query.Season), title)
			if i == 0 && query.Attempt > 0 {
				queries = append(queries, fmt.Sprintf("%s S%02dE%02d", title, query.Season, query.Episode))
			}
		} else {
			queries = append(queries, fmt.Sprintf("%s S%02dE%02d", title, query.Season, query.Episode), title)
		}
	}
	categories := []int{5000}
	if query.MediaType == "movie" {
		categories = []int{2000}
	}
	releases, failures := a.Client.SearchQueries(ctx, queries, categories, query.Observe)
	if len(releases) == 0 && len(failures) > 0 {
		return nil, errors.Join(failures...)
	}
	out := make([]Candidate, 0, len(releases))
	for _, release := range releases {
		kind := "torrent"
		if release.DownloadURL == "" {
			kind = "magnet"
		}
		attrs := bt.Attributes(release)
		if release.MagnetURL != "" {
			attrs["magnet_url"] = release.MagnetURL
		}
		if release.DownloadURL != "" {
			attrs["download_url"] = release.DownloadURL
		}
		out = append(out, Candidate{
			Provider: a.ID, Title: release.Title, Indexer: release.Indexer, GUID: release.GUID,
			MediaType: release.MediaType, Quality: bt.ReleaseResolution(release.Title),
			Size: release.Size, Seeders: release.Seeders, PayloadKind: kind,
			Attributes: attrs,
		})
	}
	return out, nil
}

var v1HashPattern = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

func (a ReleaseIndex) Hydrate(ctx context.Context, candidate *Candidate) error {
	if candidate == nil {
		return errors.New("download: hydrate nil candidate")
	}
	var err error
	if len(candidate.Payload) > 0 {
		if candidate.ExternalID == "" {
			switch candidate.PayloadKind {
			case "magnet":
				candidate.ExternalID, err = bt.MagnetInfoHash(string(candidate.Payload))
			case "torrent":
				candidate.ExternalID, err = bt.InfoHashV1(candidate.Payload)
			default:
				err = errors.New("unknown payload kind")
			}
		}
	} else {
		switch candidate.PayloadKind {
		case "magnet":
			candidate.Payload = []byte(candidate.Attributes["magnet_url"])
			candidate.ExternalID, err = bt.MagnetInfoHash(string(candidate.Payload))
		case "torrent":
			candidate.Payload, err = a.Client.Download(ctx, candidate.Attributes["download_url"])
			if err == nil {
				candidate.ExternalID, err = bt.InfoHashV1(candidate.Payload)
			}
		default:
			err = errors.New("candidate has no magnet or torrent payload")
		}
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnknownHash, err)
	}
	if candidate.PayloadKind == "torrent" && candidate.Attributes["magnet_url"] != "" {
		expected, err := bt.MagnetInfoHash(candidate.Attributes["magnet_url"])
		if err != nil || !strings.EqualFold(expected, candidate.ExternalID) {
			return fmt.Errorf("%w: magnet and torrent identity disagree", ErrUnknownHash)
		}
	}
	if !v1HashPattern.MatchString(candidate.ExternalID) {
		return fmt.Errorf("%w: infohash is not v1", ErrUnknownHash)
	}
	candidate.ExternalID = strings.ToLower(candidate.ExternalID)
	sum := sha256.Sum256(candidate.Payload)
	candidate.PayloadSHA256 = hex.EncodeToString(sum[:])
	return nil
}
