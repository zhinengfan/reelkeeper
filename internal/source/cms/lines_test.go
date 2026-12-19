package cms

import "testing"

func TestParseLinesTwoLinesTwoEpisodes(t *testing.T) {
	const (
		from = "lineweb$$$linehls"
		play = "第01集$https://a/1.m3u8#第02集$https://a/2.m3u8$$$第01集$https://b/1.m3u8#第02集$https://b/2.m3u8"
	)

	lines := ParseLines(from, play)
	if len(lines) != 2 {
		t.Fatalf("len(lines) = %d, want 2", len(lines))
	}

	wantNames := []string{"lineweb", "linehls"}
	wantURLs := [][]string{
		{"https://a/1.m3u8", "https://a/2.m3u8"},
		{"https://b/1.m3u8", "https://b/2.m3u8"},
	}
	for i, line := range lines {
		if line.Name != wantNames[i] {
			t.Errorf("line[%d].Name = %q, want %q", i, line.Name, wantNames[i])
		}
		if len(line.Episodes) != 2 {
			t.Fatalf("line[%d] has %d episodes, want 2", i, len(line.Episodes))
		}
		for j, ep := range line.Episodes {
			wantName := []string{"第01集", "第02集"}[j]
			if ep.Name != wantName {
				t.Errorf("line[%d].Episodes[%d].Name = %q, want %q", i, j, ep.Name, wantName)
			}
			if ep.URL != wantURLs[i][j] {
				t.Errorf("line[%d].Episodes[%d].URL = %q, want %q", i, j, ep.URL, wantURLs[i][j])
			}
		}
	}
}

func TestParseLinesCommaFallbackForPlayFrom(t *testing.T) {
	// The comma path is a compatibility fallback for vod_play_from.
	lines := ParseLines("m3u8,磁力", "第01集$https://a/1.m3u8$$$magnet:?xt=urn:btih:abc")
	if len(lines) != 2 {
		t.Fatalf("len(lines) = %d, want 2", len(lines))
	}
	if lines[0].Name != "m3u8" || lines[1].Name != "磁力" {
		t.Fatalf("names = [%q %q], want [m3u8 磁力]", lines[0].Name, lines[1].Name)
	}
}

func TestParseLinesWithoutNameDelimiter(t *testing.T) {
	lines := ParseLines("m3u8", "https://a/1.m3u8#https://a/2.m3u8")
	if len(lines) != 1 {
		t.Fatalf("len(lines) = %d, want 1", len(lines))
	}
	if lines[0].Name != "m3u8" {
		t.Fatalf("Name = %q, want m3u8", lines[0].Name)
	}
	if len(lines[0].Episodes) != 2 {
		t.Fatalf("episodes = %d, want 2", len(lines[0].Episodes))
	}
	for i, ep := range lines[0].Episodes {
		if ep.Name != "" {
			t.Errorf("episodes[%d].Name = %q, want empty when no $", i, ep.Name)
		}
		want := []string{"https://a/1.m3u8", "https://a/2.m3u8"}[i]
		if ep.URL != want {
			t.Errorf("episodes[%d].URL = %q, want %q", i, ep.URL, want)
		}
	}
}

func TestParseLinesInsufficientPlayFrom(t *testing.T) {
	lines := ParseLines("m3u8", "第01集$https://a/1.m3u8$$$第01集$https://b/1.m3u8")
	if len(lines) != 2 {
		t.Fatalf("len(lines) = %d, want 2 (must not panic or drop a line)", len(lines))
	}
	if lines[0].Name != "m3u8" {
		t.Errorf("line[0].Name = %q, want m3u8", lines[0].Name)
	}
	if lines[1].Name != "线路2" {
		t.Errorf("line[1].Name = %q, want 线路2", lines[1].Name)
	}
}

func TestParseLinesEmptyInputs(t *testing.T) {
	cases := []struct {
		name string
		from string
		play string
	}{
		{"both empty", "", ""},
		{"blank play url", "m3u8", "   "},
		{"only separators", "$$$", "$$$###$$$"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if lines := ParseLines(tc.from, tc.play); len(lines) != 0 {
				t.Fatalf("lines = %#v, want none", lines)
			}
		})
	}
}

func TestParseLinesSkipsEmptyLinesAndEpisodes(t *testing.T) {
	// Empty line at index 0 must not shift the name of the line at index 1.
	const (
		from = "a$$$b$$$c"
		play = "$$$第01集$https://b/1#第02集$https://b/2$$$"
	)
	lines := ParseLines(from, play)
	if len(lines) != 1 {
		t.Fatalf("len(lines) = %d, want 1", len(lines))
	}
	if lines[0].Name != "b" {
		t.Errorf("Name = %q, want b (index-aligned with playFrom)", lines[0].Name)
	}
	if len(lines[0].Episodes) != 2 {
		t.Fatalf("episodes = %d, want 2", len(lines[0].Episodes))
	}

	// "第01集$" has no address; skip it instead of emitting an unplayable entry.
	lines = ParseLines("m3u8", "第01集$#第02集$https://a/2.m3u8")
	if len(lines) != 1 || len(lines[0].Episodes) != 1 {
		t.Fatalf("lines = %#v, want one line with one address", lines)
	}
	if lines[0].Episodes[0].Name != "第02集" {
		t.Errorf("episode name = %q, want 第02集", lines[0].Episodes[0].Name)
	}
}

func TestParseLinesMalformedInputDoesNotPanic(t *testing.T) {
	inputs := []struct{ from, play string }{
		{"$", "$"},
		{"#", "#"},
		{"$$$", "$$$"},
		{"a,b", "1$2$3#4$$$5"},
		{"", "#$#$$$"},
	}
	for _, in := range inputs {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("ParseLines(%q, %q) panicked: %v", in.from, in.play, r)
				}
			}()
			_ = ParseLines(in.from, in.play)
		}()
	}
}
