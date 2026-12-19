package match

import "testing"

// TestNormalize covers: simplified/traditional, punctuation,
// width, year suffixes and season suffixes. These six+ cases are the contract
// for every downstream scoring comparison.
func TestNormalize(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"simplified", "爱的迫降", "爱的迫降"},
		{"traditional", "愛的迫降", "爱的迫降"},
		{"bracketed year", "爱的迫降 (2019)", "爱的迫降"},
		{"season short", "CLOY S01", "cloy"},
		{"surrounding spaces", "  信号  ", "信号"},
		{"punct and season cn", "Signal：第2季", "signal"},
		{"traditional + season cn", "頂樓 第一季", "顶楼"},
		{"full width", "ＡＢＣ！", "abc"},
		{"latin punctuation + year", "Spider-Man (2002)", "spiderman"},
		{"season episode", "Crash Landing on You S01E01", "crashlandingonyou"},
		{"mixed separators", " 爱的迫降·第1季 ", "爱的迫降"},
		{"season inside title", "The Season 2 Story", "theseason2story"},
		{"year inside title", "Show (1999) Revisited", "show1999revisited"},
		{"filename suffix", "Signal_S01E02", "signal"},
		{"stacked suffixes", "Signal S01 (2016)", "signal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Normalize(tc.raw); got != tc.want {
				t.Errorf("Normalize(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestNormalizeEmpty(t *testing.T) {
	if got := Normalize("   "); got != "" {
		t.Errorf("Normalize(blank) = %q, want empty", got)
	}
}
