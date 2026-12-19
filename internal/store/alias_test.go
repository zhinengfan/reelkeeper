package store_test

import (
	"context"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestListTitlesMatchingSkipsDiscoveryKeys(t *testing.T) {
	s, ctx := newStore(t)
	seedTitle(t, s, ctx)
	for _, alias := range []string{"discover:douban:10", "Crash Landing on You"} {
		if err := s.PutAlias(ctx, alias, 85552, ""); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]int{"discover:douban:10": 0, "crash landing on you": 1, "cloy": 1} {
		got, err := s.ListTitlesMatching(ctx, []string{name}, 2019)
		if err != nil || len(got) != want {
			t.Errorf("lookup %q returned %d titles, %v; want %d", name, len(got), err, want)
		}
	}
}

// TestListAliasesByTitle pins the "trusted alias" source used by the BT English
// query and, just as important, the provenance of every row. The alias table has
// three writers with different trust levels, and a caller that treats them all
// as "a human confirmed this title" would be wrong:
//
//   - automatic match accept (note "tmdb score=…") / corrections rule hit
//     (note "correction …");
//   - a human/rk match confirm (other notes);
//   - discovery's dedupe keys ("discover:douban:…", written with a negative
//     temporary TMDB ID) — identifiers, not titles.
func TestListAliasesByTitle(t *testing.T) {
	s, ctx := newStore(t)

	for _, entry := range []struct {
		raw    string
		tmdbID int64
		note   string
		want   store.AliasKind
	}{
		{"The Untamed", 12345, "confirmed from decision_queue #7", store.AliasKindConfirmed},
		{"旧自动匹配", 12345, "tmdb_auto score=1.000", store.AliasKindAccepted},
		{"陈情令", 12345, "tmdb score=0.930", store.AliasKindAccepted},
		{"陈情令.2019", 12345, "correction ^陈情令$", store.AliasKindAccepted},
		{"discover:douban:37042229", 12345, "discover douban", store.AliasKindExternal},
		{"Some Other Show", 999, "fixture", store.AliasKindConfirmed},
	} {
		if err := s.PutAlias(ctx, entry.raw, entry.tmdbID, entry.note); err != nil {
			t.Fatalf("PutAlias(%q): %v", entry.raw, err)
		}
	}
	// Discovery also records aliases against its negative temporary IDs.
	if err := s.PutAlias(ctx, "discover:douban:999999", -424242, "discover douban"); err != nil {
		t.Fatalf("PutAlias(temp id): %v", err)
	}

	aliases, err := s.ListAliasesByTitle(context.Background(), 12345)
	if err != nil {
		t.Fatalf("ListAliasesByTitle: %v", err)
	}
	kinds := make(map[string]store.AliasKind, len(aliases))
	for _, alias := range aliases {
		kinds[alias.Raw] = alias.Kind
	}
	for raw, want := range map[string]store.AliasKind{
		"旧自动匹配":                    store.AliasKindAccepted,
		"陈情令":                      store.AliasKindAccepted,
		"陈情令.2019":                 store.AliasKindAccepted,
		"The Untamed":              store.AliasKindConfirmed,
		"discover:douban:37042229": store.AliasKindExternal,
	} {
		if kinds[raw] != want {
			t.Errorf("alias %q kind = %q, want %q", raw, kinds[raw], want)
		}
	}
	if len(aliases) != 5 {
		t.Fatalf("aliases = %v, want the 5 rows of tmdb_id=12345", aliases)
	}
	// ORDER BY raw is byte order: ASCII names first, then the discover key,
	// then CJK.
	if aliases[0].Raw != "The Untamed" || aliases[1].Raw != "discover:douban:37042229" {
		t.Fatalf("aliases = %v, want them ordered by raw", aliases)
	}

	tempRows, err := s.ListAliasesByTitle(ctx, -424242)
	if err != nil {
		t.Fatalf("ListAliasesByTitle(temp id): %v", err)
	}
	if len(tempRows) != 1 || tempRows[0].Kind != store.AliasKindExternal {
		t.Fatalf("rows of the temporary id = %v, want one external key", tempRows)
	}

	empty, err := s.ListAliasesByTitle(ctx, 424242)
	if err != nil {
		t.Fatalf("ListAliasesByTitle(unknown): %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("aliases for an unknown title = %v, want none", empty)
	}
}
