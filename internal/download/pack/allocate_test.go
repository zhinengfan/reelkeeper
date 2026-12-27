package pack

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

func offer(key string, episodes ...int) Offer {
	o := Offer{Key: key, Files: map[int]File{}, TotalFiles: len(episodes)}
	for _, ep := range episodes {
		o.Files[ep] = File{Name: fmt.Sprintf("Show/S01E%02d.mkv", ep), Size: 10}
	}
	return o
}

func TestAllocateOverlappingPacks(t *testing.T) {
	a, b := offer("A", 8, 9, 10, 11, 12), offer("B", 12, 13, 14)
	b.Managed = true
	b.Seeders = 100
	needs := []int{8, 9, 10, 11, 12, 13, 14, 12, 15}
	want := map[int]string{8: "A", 9: "A", 10: "A", 11: "A", 12: "A", 13: "B", 14: "B"}
	for _, offers := range [][]Offer{{a, b}, {b, a, a}} {
		if got := Allocate(needs, offers); !maps.Equal(got, want) {
			t.Fatalf("allocation = %v", got)
		}
	}
	delete(a.Files, 12)
	want[12] = "B"
	if got := Allocate(needs, []Offer{a, b}); !maps.Equal(got, want) {
		t.Fatalf("after file exclusion = %v", got)
	}
	if got := Allocate([]int{12}, []Offer{a, b}); !maps.Equal(got, map[int]string{12: "B"}) {
		t.Fatalf("retry = %v", got)
	}
}

func TestAllocateOnlyNeededFiles(t *testing.T) {
	var torrent strings.Builder
	torrent.WriteString("d4:infod5:filesl")
	for ep := 14; ep >= 1; ep-- {
		fmt.Fprintf(&torrent, "d6:lengthi%de4:pathl6:%02d.mkvee", ep, ep)
	}
	torrent.WriteString("e4:name9:Season 0112:piece lengthi16384e6:pieces20:01234567890123456789ee")
	files, err := bt.TorrentManifest([]byte(torrent.String()))
	if err != nil {
		t.Fatal(err)
	}
	byEpisode, rejected, err := Identify(1, files)
	if err != nil || len(rejected) != 0 || byEpisode[10] != (File{Name: "Season 01/10.mkv", Size: 10}) {
		t.Fatalf("got %v, rejected %v, err %v", byEpisode, rejected, err)
	}
	season := Offer{Key: "season", Files: byEpisode, TotalFiles: len(files)}
	for subset := 0; subset < 1<<14; subset++ {
		var needs []int
		want := map[int]string{}
		for ep := 1; ep <= 14; ep++ {
			if subset&(1<<(ep-1)) != 0 {
				needs = append(needs, ep)
				want[ep] = "season"
			}
		}
		if got := Allocate(needs, []Offer{season}); !maps.Equal(got, want) {
			t.Fatalf("needs %v: got %v", needs, got)
		}
	}
}

func TestAllocateTieBreaks(t *testing.T) {
	for name, set := range map[string]func(a, b *Offer){
		"managed before seeders": func(a, b *Offer) { b.Managed = true; a.Seeders = 50 },
		"seeders before bytes":   func(a, b *Offer) { b.Seeders = 30; a.Files[1] = File{Name: "1.mkv", Size: 1} },
		"selected bytes before count": func(a, b *Offer) {
			b.Files[1] = File{Name: "1.mkv", Size: 9}
			b.Files[2] = File{Name: "2.mkv", Size: 1000}
			b.TotalFiles = 2
		},
		"count before key": func(a, b *Offer) { a.TotalFiles = 2 },
		"stable key":       func(a, b *Offer) { a.Key = "C" },
	} {
		t.Run(name, func(t *testing.T) {
			a, b := offer("A", 1), offer("B", 1)
			set(&a, &b)
			offers := []Offer{a, b}
			for i := 0; i < 2; i++ {
				if got := Allocate([]int{1}, offers); got[1] != "B" {
					t.Fatalf("got %v", got)
				}
				slices.Reverse(offers)
			}
		})
	}
}

func TestAllocateRecomputesRemainingCoverage(t *testing.T) {
	a, b, c := offer("A", 1, 2, 3, 4), offer("B", 1, 2, 5), offer("C", 5, 6)
	b.Managed = true
	want := map[int]string{1: "A", 2: "A", 3: "A", 4: "A", 5: "C", 6: "C"}
	if got := Allocate([]int{1, 2, 3, 4, 5, 6}, []Offer{b, c, a}); !maps.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestAllocateRejectsConflictingHash(t *testing.T) {
	key := strings.Repeat("a", 40)
	a, b := offer(key, 1, 2), offer("fallback", 2)
	for _, other := range []Offer{offer(key, 1), offer(strings.ToUpper(key), 1, 3), {Key: key, Files: a.Files, TotalFiles: 3}} {
		if got := Allocate([]int{1, 2, 3}, []Offer{a, other, b, a}); !maps.Equal(got, map[int]string{2: "fallback"}) {
			t.Errorf("conflict gave %v", got)
		}
	}
	if got := Allocate([]int{1, 2}, []Offer{{Key: key}, a, a, b}); !maps.Equal(got, map[int]string{1: key, 2: key}) {
		t.Errorf("missing manifest hid torrent: %v", got)
	}
}

func TestAllocateOnlyCountsBestQualityForEachEpisode(t *testing.T) {
	a, b, c := offer("A", 1, 2, 3), offer("B", 1), offer("C", 2, 3)
	a.Managed, a.Seeders = true, 99
	a.Priority = map[int]int{1: 2, 2: 3, 3: 0}
	b.Priority = map[int]int{1: 3}
	c.Priority = map[int]int{2: 3, 3: 2}
	want := map[int]string{1: "B", 2: "C", 3: "C"}
	for _, offers := range [][]Offer{{a, b, c}, {c, b, a}} {
		if got := Allocate([]int{1, 2, 3}, offers); !maps.Equal(got, want) {
			t.Fatalf("allocation=%v", got)
		}
	}
}
