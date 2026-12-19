package pan

import "testing"

func TestQualityForNote(t *testing.T) {
	cases := []struct {
		note string
		want string
	}{
		{"黑暗荣耀(两季合集)【4K.DV.HDR】【高码率】", Quality2160p},
		{"某剧 2160P WEB-DL", Quality2160p},
		{"某剧 UHD 蓝光原盘", Quality2160p},
		{"某剧 1080P 中字", Quality1080p},
		{"某剧 1080p.WEB-DL", Quality1080p},
		{"某剧 720P", Quality720p},
		{"某剧 480p 老片", Quality480p},
		{"综艺.20210801期", ""},
		{"某剧 720p AAC 64kbps", Quality720p},
		{"某剧.S01E1080", ""},
		{"某剧 第1080集", ""},
		{"某剧 BD1080P.HDR", Quality1080p},
		{"某剧 1920x1080 中文字幕", Quality1080p},
		{"黑暗荣耀 第1-2季", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := QualityForNote(tc.note); got != tc.want {
			t.Errorf("QualityForNote(%q) = %q, want %q", tc.note, got, tc.want)
		}
	}
}

func TestQualityForNotePicksHighestResolution(t *testing.T) {
	note := "某剧 1080p / 2160p 双版本"
	if got := QualityForNote(note); got != Quality2160p {
		t.Errorf("QualityForNote(%q) = %q, want 2160p", note, got)
	}
}

func TestPriorityForQuality(t *testing.T) {
	cases := map[string]int{
		Quality2160p: Priority2160p,
		Quality1080p: Priority1080p,
		Quality720p:  Priority720p,
		Quality480p:  Priority480p,
		"":           PriorityUnknown,
		"garbage":    PriorityUnknown,
	}
	for quality, want := range cases {
		if got := PriorityForQuality(quality); got != want {
			t.Errorf("PriorityForQuality(%q) = %d, want %d", quality, got, want)
		}
	}
	if !(Priority2160p > Priority1080p && Priority1080p > Priority720p &&
		Priority720p > PriorityUnknown && PriorityUnknown > Priority480p) {
		t.Fatal("priority order must be 2160p > 1080p > 720p > unknown > 480p")
	}
}
