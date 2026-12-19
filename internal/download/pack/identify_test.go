package pack

import (
	"fmt"
	"maps"
	"slices"
	"testing"
)

func TestIdentifyUsesFilesNotPackClaims(t *testing.T) {
	files := []File{
		{Name: "Show S01E08-E12/S01E09.mkv", Size: 9},
		{Name: "Show S01E08-E12/Season 01/10.mp4", Size: 10},
		{Name: "Show S01E08-E12/S01/第11集.MKV", Size: 11},
		{Name: "Show S01E08-E12/Show.1x08.1080p.mkv", Size: 8},
		{Name: "Show S01E08-E12/video.mkv", Size: 12},
		{Name: "Show S01E08-E12/S01E12.srt", Size: 1},
		{Name: "Show S01E08-E12/Sample/S01E09.mkv", Size: 1},
		{Name: "Show S01E08-E12/S01E09.样片.mkv", Size: 1},
		{Name: "Show S01E08-E12/花絮/S01E10.mkv", Size: 1},
		{Name: "Show S01E08-E12/S02E11.mkv", Size: 11},
		{Name: "Show S01E08-E12/S02E12.mkv", Size: 12},
	}
	want := map[int]File{8: files[3], 9: files[0], 10: files[1], 11: files[2]}
	for i := 0; i < 2; i++ {
		got, rejected, err := Identify(1, files)
		if err != nil || !maps.Equal(got, want) || rejected[12] == "" || len(rejected) != 1 {
			t.Fatalf("got %v, rejected %v, err %v", got, rejected, err)
		}
		slices.Reverse(files)
	}
}

func TestIdentifyRejectsAmbiguousEpisodesOnly(t *testing.T) {
	for name, rejected := range map[string][]int{
		"Show/S01E08-E12.mkv":  {8, 9, 10, 11, 12},
		"S01E08-12.mkv":        {8, 12},
		"S01E08E09.mkv":        {8, 9},
		"S01E08E09E10.mkv":     {8, 9, 10},
		"S01E08.S01E09.mkv":    {8, 9},
		"S01E08+E09.mkv":       {8, 9},
		"S01E08~09.mkv":        {8, 9},
		"S01/第8-9集.mp4":        {8, 9},
		"Season 1/08-09.mp4":   {8, 9},
		"S01E08.Part1.mkv":     {8},
		"S01E08.CD2.mkv":       {8},
		"S01/08.part1.mkv":     {8},
		"S01/08.上.mkv":         {8},
		"S01/第8集（上）.mp4":       {8},
		"S01E08A.mkv":          {8},
		"S02/S01E08.mkv":       {8},
		"Show.S01.S02.E08.mkv": {8},
		"08.mkv":               {8},
		"Show/EP08.mp4":        {8},
		"Show/第8集.mkv":         {8},
	} {
		t.Run(name, func(t *testing.T) {
			good := File{Name: "Show.S01E01.1080p.mkv", Size: 10}
			got, why, err := Identify(1, []File{{Name: name, Size: 100}, good})
			if err != nil || !maps.Equal(got, map[int]File{1: good}) {
				t.Fatalf("got %v, %v, %v", got, why, err)
			}
			for _, ep := range rejected {
				if why[ep] == "" {
					t.Errorf("missing reason for %d in %v", ep, why)
				}
			}
		})
	}
}

func TestIdentifyRejectsJoinedEpisodes(t *testing.T) {
	for _, name := range []string{
		"S01E12–13.60fps.1080p.mkv", "S01E12–13.23.976FPS.mkv",
		"S01E12–13END.1080p.mkv", "S01E12–13final.mkv", "S01E12–13v2END.mkv",
		"S01E12–13.1080p.mkv", "S01E12—13.mkv", "S01E12−13.mkv",
		"S01E12－１３.mkv", "S01E12～ＥＰ１３.mkv", "S01E12，13.mkv",
		"S01E12, 13.mkv", "S01E12 13.mkv", "S01E12\u300013.mkv",
		"S01E12 to 13.mkv", "S01E12.and.13.mkv",
		"S01/12–E13.mkv", "S01/EP12—13.mkv", "1x12–1x13.mkv",
		"S01/第12–13集.mp4", "S01/第 12 集 和 13 集.mp4", "S01/第12集与13集.mp4",
		"S01E12–第13集.mkv", "S01E12 – S01E13.mkv",
	} {
		t.Run(name, func(t *testing.T) {
			good := File{Name: "S01E14.mkv", Size: 10}
			got, why, err := Identify(1, []File{{Name: name, Size: 20}, good})
			if err != nil || !maps.Equal(got, map[int]File{14: good}) ||
				!maps.Equal(why, map[int]string{12: "multi_episode_file", 13: "multi_episode_file"}) {
				t.Fatalf("got %v, rejected %v, err %v", got, why, err)
			}
		})
	}
}

func TestIdentifyKeepsSingleEpisodeWithQuality(t *testing.T) {
	for _, name := range []string{
		"S01E12.60fps.1080p.mkv", "S01E12 23.976FPS.mkv", "S01E12.29.97fps.mkv", "S01E12.59.94 fps.mkv",
		"S01E12–720p.mkv", "S01E12 1080p WEB-DL.mkv", "S01E12—2160p.mkv",
		"S01E12v2 4K HDR10.mkv", "S01/第 12 集 480p.mp4", "S01/EP12 10bit x265.mkv",
		"S01E12 10-bit HEVC.mkv", "S01E12.10-bit.1080p.mkv", "S01E12-10-bit.mkv",
	} {
		file := File{Name: name, Size: 10}
		got, why, err := Identify(1, []File{file})
		if err != nil || !maps.Equal(got, map[int]File{12: file}) || len(why) != 0 {
			t.Errorf("%s: got %v, rejected %v, err %v", name, got, why, err)
		}
	}
}

func TestIdentifyRejectsMixedEpisodeNumbers(t *testing.T) {
	for name, episode := range map[string]int{
		"S01E12和第十三集.mkv": 12, "S01/第十二集–第13集.mkv": 13, "S01E12３.mkv": 12,
	} {
		got, why, err := Identify(1, []File{{Name: name, Size: 10}})
		if err != nil || len(got) != 0 || len(why) != 1 || why[episode] != "ambiguous_numbering" {
			t.Errorf("%s: got %v, rejected %v, err %v", name, got, why, err)
		}
	}
}

func TestIdentifyDoesNotGuessVersions(t *testing.T) {
	good := File{Name: "天下.S01E02.mkv", Size: 2}
	files := []File{
		{Name: "S01E01.1080p.mkv", Size: 5}, {Name: "S01E01.2160p.mp4", Size: 20},
		{Name: "S01.E01bad.mkv", Size: 10}, {Name: "S01E01.WEB.mkv", Size: 13}, good,
	}
	for i := 0; i < 2; i++ {
		got, why, err := Identify(1, files)
		if err != nil || !maps.Equal(got, map[int]File{2: good}) || why[1] != "duplicate_episode" {
			t.Errorf("got %v, %v, %v", got, why, err)
		}
		slices.Reverse(files)
	}
}

func TestIdentifySeasonRelativeNumbers(t *testing.T) {
	good := File{Name: "Show/S02E05.mkv", Size: 5}
	for _, prefix := range []string{"", "EP", "E"} {
		files := []File{good}
		for i := 13; i <= 24; i++ {
			files = append(files, File{Name: fmt.Sprintf("Show/Season 02/%s%02d.mkv", prefix, i), Size: int64(i)})
		}
		got, why, err := Identify(2, files)
		if err != nil || !maps.Equal(got, map[int]File{5: good}) || len(why) != 12 {
			t.Errorf("%q: got %v, %v, %v", prefix, got, why, err)
		}
	}
	files := []File{{Name: "Show/S02/02.mkv", Size: 2}, {Name: "Show/S02/01.mkv", Size: 1}, good}
	got, why, err := Identify(2, files)
	if err != nil || !maps.Equal(got, map[int]File{1: files[1], 2: files[0], 5: good}) || len(why) != 0 {
		t.Fatalf("got %v, %v, %v", got, why, err)
	}
	for _, bad := range []File{{Name: "Show/S02/2.mp4", Size: 2}, {Name: "Show/S02/17.mkv", Size: 17}} {
		got, why, err = Identify(2, append(files, bad))
		if err != nil || !maps.Equal(got, map[int]File{5: good}) || why[1] == "" || why[2] == "" {
			t.Errorf("ambiguous numbering: %v, %v, %v", got, why, err)
		}
	}
}

func TestIdentifySeasonWordIsNotAnEpisode(t *testing.T) {
	files := []File{
		{Name: "Show.Season.01.E08.1080p.mkv", Size: 10},
		{Name: "Show.2024-01-02.S01E09.mkv", Size: 20},
		{Name: "Show第1季第10集.mp4", Size: 30},
	}
	got, why, err := Identify(1, files)
	if err != nil || !maps.Equal(got, map[int]File{8: files[0], 9: files[1], 10: files[2]}) || len(why) != 0 {
		t.Fatalf("got %v, %v, %v", got, why, err)
	}
}

func TestIdentifyRejectsUnsafeManifest(t *testing.T) {
	good := File{Name: "S01E01.mkv", Size: 10}
	for _, bad := range []File{
		good, {Name: "s01e01.MKV", Size: 10}, {Name: "S01E01.mkv/x", Size: 1}, {Name: "../sample.txt", Size: 1}, {Name: "dir/../bad.txt", Size: 1},
		{Name: "/dir/x", Size: 1}, {Name: "C:/dir/x", Size: 1}, {Name: "a\\b", Size: 1}, {Name: "a\x00b", Size: 1}, {Name: "dir//x", Size: 1}, {Name: "dir/./x", Size: 1}, {Name: "empty.mkv", Size: 0},
	} {
		if got, _, err := Identify(1, []File{good, bad}); err == nil || len(got) != 0 {
			t.Errorf("accepted %q: %v, %v", bad.Name, got, err)
		}
	}
}
