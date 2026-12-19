package store

import (
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestAssessEpisodeLocalDay(t *testing.T) {
	now := time.Date(2026, 1, 2, 0, 1, 0, 0, time.FixedZone("UTC+8", 8*3600))
	for _, tc := range []struct {
		date                string
		artifact, withdrawn bool
		want                string
		unknown             bool
	}{
		{"20260102", false, false, "missing", false},
		{"20260103", false, false, "unaired", false},
		{"20260230", false, false, "missing", true},
		{"20260102", true, false, "registered", false},
		{"20260102", true, true, "withdrawn", false},
		{"20260102", false, true, "withdrawn", false},
	} {
		got := AssessEpisode(registry.Episode{AirDate: &tc.date}, tc.artifact, tc.withdrawn, now)
		if got.Availability != tc.want || got.AirDateUnknown != tc.unknown {
			t.Errorf("%+v got %+v", tc, got)
		}
	}
}
