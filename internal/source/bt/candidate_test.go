package bt

import "testing"

// a release name states its resolution once, as the main label. A
// second mention is an aside ("1080P(附4K下载地址)" advertises a 4K download,
// it does not make the torrent 4K). Before this, resolutionForTitle took the
// highest rank, so that 1080p release collected the 2160p weight and outranked
// the real 4K torrent.
func TestResolutionForTitle(t *testing.T) {
	tests := []struct {
		title string
		want  string
	}{
		// The reported case, bare and as part of the real release name.
		{"[1080P(附4K下载地址)]", "1080p"},
		{"[DBD-Raws][名侦探柯南 独眼的残像][1080P(附4K下载地址)][BDRip][HEVC-10bit][FLAC]", "1080p"},
		{"[1080p] (附4K下载地址)", "1080p"},

		// Same source, same label: first mention wins, not the highest rank.
		{"[4K][DBD-Raws][Meitantei Conan - Sekigan no Zanzou][BDRip][2160p][HEVC-10bit][FLAC]", "2160p"},
		{"[2160P][DBD-Raws][BDRip][4K][HEVC-10bit]", "2160p"},
		{"[1080p][2160p]", "1080p"},
		{"[720p][1080p]", "720p"},
		{"1080p BluRay x264", "1080p"},

		// Asides in front of the main label must not win either.
		{"[附4K下载地址][1080P]", "1080p"},
		{"[含4K修复版][1080P]", "1080p"},
		{"[1080P][含4K]", "1080p"},

		// A marker in the middle of a bracket is ordinary text: the resolution
		// named before it still belongs to the release.
		{"[1080P 带中字]", "1080p"},
		{"Show.2024.S01E01.1080p.附中字", "1080p"},

		// Real-world shapes that must keep their old answer.
		{"[Lilith-Raws] 葬送的芙莉莲 - 01 [Baha][WEB-DL][1080p][AVC AAC][CHT][MP4]", "1080p"},
		{"Show.2024.2160p.UHD.BluRay.REMUX.DV.HDR.HEVC.TrueHD.7.1.Atmos-GROUP", "2160p"},
		{"[喵萌奶茶屋&LoliHouse] 名侦探柯南 独眼的残像 [WebRip 1080p HEVC-10bit AAC][简繁日内封字幕]", "1080p"},

		// Nothing to read.
		{"Show.S01E01.WEB-DL", ""},
		{"Show.10800p", ""}, // boundary guard: 10800p is not 1080p
	}
	for _, tc := range tests {
		if got := resolutionForTitle(tc.title); got != tc.want {
			t.Errorf("resolutionForTitle(%q) = %q, want %q", tc.title, got, tc.want)
		}
	}
}

// The only mention sitting in an aside is still a clue (the fallback): no
// title may lose its resolution because of the annotation guard.
func TestResolutionForTitleKeepsSoleAnnotatedMention(t *testing.T) {
	if got := resolutionForTitle("Movie (附4K下载地址)"); got != "2160p" {
		t.Errorf("resolutionForTitle(sole annotated mention) = %q, want 2160p fallback", got)
	}
}

func TestSourceForTitle(t *testing.T) {
	tests := []struct {
		title string
		want  string
	}{
		// The aside names a better copy; the release itself is a WEB-DL.
		{"[WEB-DL][附BluRay原盘]", "WEB-DL"},
		{"Show.2024.1080p.WEB-DL.x264 (含BluRay原盘)", "WEB-DL"},
		{"[BluRay][含WEB-DL版本]", "BluRay"},

		// Specificity order is intentionally kept: a REMUX is also a BluRay.
		{"Show.2024.2160p.BluRay.REMUX.HEVC", "REMUX"},
		{"Show.S01E01.WEBRip.x264", "WEBRip"},
		{"Show.S01E01.HDTV", "HDTV"},
		{"[Lilith-Raws] 葬送的芙莉莲 - 01 [Baha][WEB-DL][1080p][AVC AAC][CHT][MP4]", "WEB-DL"},
		{"[喵萌奶茶屋&LoliHouse] 名侦探柯南 独眼的残像 [WebRip 1080p HEVC-10bit AAC][简繁日内封字幕]", "WEBRip"},

		{"Show.S01E01.1080p", ""},
	}
	for _, tc := range tests {
		if got := sourceForTitle(tc.title); got != tc.want {
			t.Errorf("sourceForTitle(%q) = %q, want %q", tc.title, got, tc.want)
		}
	}

	if got := sourceForTitle("Movie (附BluRay原盘)"); got != "BluRay" {
		t.Errorf("sourceForTitle(sole annotated mention) = %q, want the BluRay fallback", got)
	}
}

func TestCodecForTitle(t *testing.T) {
	tests := []struct {
		title string
		want  string
	}{
		{"[x264][含x265版本]", "x264"},
		{"[x265][含x264版本]", "x265"},
		{"Show.S01E01.1080p.HEVC", "x265"},
		{"Show.S01E01.1080p.x264", "x264"},
		{"Show.S01E01.1080p.AV1", "AV1"},
		{"[喵萌奶茶屋&LoliHouse] 名侦探柯南 独眼的残像 [WebRip 1080p HEVC-10bit AAC][简繁日内封字幕]", "x265"},
		{"[Lilith-Raws] 葬送的芙莉莲 - 01 [Baha][WEB-DL][1080p][AVC AAC][CHT][MP4]", "x264"},
		{"Show.S01E01.1080p", ""},
	}
	for _, tc := range tests {
		if got := codecForTitle(tc.title); got != tc.want {
			t.Errorf("codecForTitle(%q) = %q, want %q", tc.title, got, tc.want)
		}
	}

	if got := codecForTitle("Movie (附x265版本)"); got != "x265" {
		t.Errorf("codecForTitle(sole annotated mention) = %q, want the x265 fallback", got)
	}
}

// Attributes is what the scoring engine sees: the 1080P(附4K下载地址) release
// must carry 1080p, not 2160p, or the 2160p weight (+100) goes to a 1080p
// torrent.
func TestAttributesOfAnnotatedResolution(t *testing.T) {
	title := "[DBD-Raws][名侦探柯南 独眼的残像][1080P(附4K下载地址)][BDRip][HEVC-10bit][FLAC]"
	attrs := Attributes(release(title, 8, 7.2))

	if got := attrs[AttrResolution]; got != "1080p" {
		t.Errorf("attrs[%q] = %q, want 1080p", AttrResolution, got)
	}
	if got := attrs[AttrSource]; got != "BluRay" {
		t.Errorf("attrs[%q] = %q, want BluRay", AttrSource, got)
	}
	if got := attrs[AttrCodec]; got != "x265" {
		t.Errorf("attrs[%q] = %q, want x265", AttrCodec, got)
	}
}

func TestReleaseAnnotatedFacts(t *testing.T) {
	attrs := Attributes(Release{Title: "Show [WEB-DL][附REMUX] [XviD][附AV1] 1080p (附4K)"})
	if attrs[AttrSource] != "WEB-DL" || attrs[AttrCodec] != "XviD" {
		t.Errorf("source/codec = %s/%s, want WEB-DL/XviD", attrs[AttrSource], attrs[AttrCodec])
	}
	if got := ReleaseQualitySuffix("Show 1080p (附4K)"); got != ".1080p" {
		t.Errorf("library suffix = %q, want .1080p", got)
	}
}
