package mediaprobe

import (
	"testing"
)

func validProbeJSON() []byte {
	return []byte(`{
	  "streams": [
	    {"index":0,"codec_name":"h264","codec_type":"video","width":1920,"height":1080,"duration":"1440.239"},
	    {"index":1,"codec_name":"aac","codec_type":"audio","duration":"1440.239"}
	  ],
	  "format":{"format_name":"matroska,webm","duration":"1440.239","size":"24000000"}
	}`)
}

func TestParseFFprobeJSONReadsMeasurements(t *testing.T) {
	info, err := parseFFprobeJSON(validProbeJSON(), "/media/episode.mkv")
	if err != nil {
		t.Fatalf("parseFFprobeJSON returned error: %v", err)
	}
	if info.Container != "matroska,webm" {
		t.Fatalf("Container = %q", info.Container)
	}
	if info.Duration.Milliseconds() != 1440239 {
		t.Fatalf("Duration = %v", info.Duration)
	}
	if info.Width != 1920 || info.Height != 1080 {
		t.Fatalf("dimensions = %dx%d", info.Width, info.Height)
	}
	if info.VideoStreams != 1 || info.AudioStreams != 1 {
		t.Fatalf("stream counts video=%d audio=%d", info.VideoStreams, info.AudioStreams)
	}
	if info.VideoCodec != "h264" || info.AudioCodec != "aac" {
		t.Fatalf("codecs video=%q audio=%q", info.VideoCodec, info.AudioCodec)
	}
	if info.VideoIndex != 0 {
		t.Fatalf("VideoIndex = %d", info.VideoIndex)
	}
}

func TestParseFFprobeJSONIgnoresUnknownFields(t *testing.T) {
	body := []byte(`{
	  "streams":[{"index":0,"codec_type":"video","codec_name":"hevc","width":3840,"height":2160,
	             "pix_fmt":"yuv420p10le","r_frame_rate":"24000/1001","unknown_future":123},
	            {"index":1,"codec_type":"audio","codec_name":"aac","unknown_future":456}],
	  "format":{"format_name":"matroska,webm","duration":"60","nb_streams":2,"future_field":"x"}
	}`)
	info, err := parseFFprobeJSON(body, "x.mkv")
	if err != nil {
		t.Fatalf("parseFFprobeJSON returned error: %v", err)
	}
	if info.VideoCodec != "hevc" || info.Width != 3840 || info.Height != 2160 {
		t.Fatalf("measurements = %+v", info)
	}
}

func TestParseFFprobeJSONRejectsUnusablePayloads(t *testing.T) {
	cases := []struct {
		name string
		body []byte
	}{
		{"empty", []byte("  \n")},
		{"not json", []byte("<html>oops</html>")},
		{"truncated json", []byte(`{"streams":[{"codec_type":"video"`)},
		{"json without format", []byte(`{"streams":[]}`)},
		{"format without name", []byte(`{"format":{"duration":"60"}}`)},
		{"format name is blank", []byte(`{"format":{"format_name":"  ","duration":"60"}}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseFFprobeJSON(tc.body, "x.mkv")
			assertClass(t, err, ClassProbeMalformed)
		})
	}
}

func TestParseFFprobeJSONStreamRequirements(t *testing.T) {
	cases := []struct {
		name      string
		streams   string
		wantClass ErrorClass
	}{
		{
			name:      "audio only",
			streams:   `{"index":0,"codec_type":"audio","codec_name":"aac"}`,
			wantClass: ClassNoVideoStream,
		},
		{
			name:      "video only",
			streams:   `{"index":0,"codec_type":"video","codec_name":"h264","width":1280,"height":720}`,
			wantClass: ClassNoAudioStream,
		},
		{
			name:      "attached picture is not a video stream",
			streams:   `{"index":0,"codec_type":"video","codec_name":"mjpeg","width":600,"height":600,"disposition":{"attached_pic":1}},{"index":1,"codec_type":"audio","codec_name":"mp3"}`,
			wantClass: ClassNoVideoStream,
		},
		{
			name:      "zero dimensions",
			streams:   `{"index":0,"codec_type":"video","codec_name":"h264","width":0,"height":720},{"index":1,"codec_type":"audio","codec_name":"aac"}`,
			wantClass: ClassInvalidDimensions,
		},
		{
			name:      "negative height",
			streams:   `{"index":0,"codec_type":"video","codec_name":"h264","width":1280,"height":-720},{"index":1,"codec_type":"audio","codec_name":"aac"}`,
			wantClass: ClassInvalidDimensions,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"streams":[` + tc.streams + `],"format":{"format_name":"matroska,webm","duration":"60"}}`)
			_, err := parseFFprobeJSON(body, "x.mkv")
			assertClass(t, err, tc.wantClass)
		})
	}
}

func TestParseFFprobeJSONAttachedPictureAlongsideRealVideoCounts(t *testing.T) {
	body := []byte(`{
	  "streams":[
	    {"index":0,"codec_type":"video","codec_name":"mjpeg","width":600,"height":600,"disposition":{"attached_pic":1}},
	    {"index":1,"codec_type":"video","codec_name":"h264","width":1920,"height":1080},
	    {"index":2,"codec_type":"audio","codec_name":"aac"}
	  ],
	  "format":{"format_name":"matroska,webm","duration":"60"}
	}`)
	info, err := parseFFprobeJSON(body, "x.mkv")
	if err != nil {
		t.Fatalf("parseFFprobeJSON returned error: %v", err)
	}
	if info.VideoStreams != 1 {
		t.Fatalf("VideoStreams = %d, want 1 (cover art excluded)", info.VideoStreams)
	}
	if info.VideoIndex != 1 || info.VideoCodec != "h264" {
		t.Fatalf("selected video index=%d codec=%q, want 1/h264", info.VideoIndex, info.VideoCodec)
	}
}

func TestParseFFprobeJSONDurationHandling(t *testing.T) {
	cases := []struct {
		name       string
		formatDur  string
		streams    string
		wantClass  ErrorClass
		wantMillis int64
	}{
		{
			name:       "format duration wins",
			formatDur:  "1440.239",
			streams:    `{"index":0,"codec_type":"video","codec_name":"h264","width":640,"height":480},{"index":1,"codec_type":"audio","codec_name":"aac"}`,
			wantMillis: 1440239,
		},
		{
			name:       "stream duration is the fallback",
			formatDur:  "N/A",
			streams:    `{"index":0,"codec_type":"video","codec_name":"h264","width":640,"height":480,"duration":"88.000"},{"index":1,"codec_type":"audio","codec_name":"aac","duration":"87.500"}`,
			wantMillis: 88000,
		},
		{
			name:      "absent everywhere",
			formatDur: "",
			streams:   `{"index":0,"codec_type":"video","codec_name":"h264","width":640,"height":480},{"index":1,"codec_type":"audio","codec_name":"aac"}`,
			wantClass: ClassInvalidDuration,
		},
		{
			name:      "not a number",
			formatDur: "N/A",
			streams:   `{"index":0,"codec_type":"video","codec_name":"h264","width":640,"height":480,"duration":"N/A"},{"index":1,"codec_type":"audio","codec_name":"aac"}`,
			wantClass: ClassInvalidDuration,
		},
		{
			name:      "zero",
			formatDur: "0.000",
			streams:   `{"index":0,"codec_type":"video","codec_name":"h264","width":640,"height":480},{"index":1,"codec_type":"audio","codec_name":"aac"}`,
			wantClass: ClassInvalidDuration,
		},
		{
			name:      "negative",
			formatDur: "-12.5",
			streams:   `{"index":0,"codec_type":"video","codec_name":"h264","width":640,"height":480},{"index":1,"codec_type":"audio","codec_name":"aac"}`,
			wantClass: ClassInvalidDuration,
		},
		{
			name:      "NaN",
			formatDur: "NaN",
			streams:   `{"index":0,"codec_type":"video","codec_name":"h264","width":640,"height":480},{"index":1,"codec_type":"audio","codec_name":"aac"}`,
			wantClass: ClassInvalidDuration,
		},
		{
			name:      "out of range overflow guard",
			formatDur: "1e12",
			streams:   `{"index":0,"codec_type":"video","codec_name":"h264","width":640,"height":480},{"index":1,"codec_type":"audio","codec_name":"aac"}`,
			wantClass: ClassInvalidDuration,
		},
		{
			name:      "below duration resolution",
			formatDur: "0.0000000001",
			streams:   `{"index":0,"codec_type":"video","codec_name":"h264","width":640,"height":480},{"index":1,"codec_type":"audio","codec_name":"aac"}`,
			wantClass: ClassInvalidDuration,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"streams":[` + tc.streams + `],"format":{"format_name":"matroska,webm","duration":"` + tc.formatDur + `"}}`)
			info, err := parseFFprobeJSON(body, "x.mkv")
			if tc.wantClass != "" {
				assertClass(t, err, tc.wantClass)
				return
			}
			if err != nil {
				t.Fatalf("parseFFprobeJSON returned error: %v", err)
			}
			if info.Duration.Milliseconds() != tc.wantMillis {
				t.Fatalf("Duration = %v, want %dms", info.Duration, tc.wantMillis)
			}
		})
	}
}

func TestParseFFprobeJSONIsCaseInsensitiveOnCodecType(t *testing.T) {
	body := []byte(`{
	  "streams":[
	    {"index":0,"codec_type":"VIDEO","codec_name":"h264","width":640,"height":480},
	    {"index":1,"codec_type":"Audio","codec_name":"aac"}
	  ],
	  "format":{"format_name":"matroska,webm","duration":"60"}
	}`)
	info, err := parseFFprobeJSON(body, "x.mkv")
	if err != nil {
		t.Fatalf("parseFFprobeJSON returned error: %v", err)
	}
	if info.VideoStreams != 1 || info.AudioStreams != 1 {
		t.Fatalf("stream counts video=%d audio=%d", info.VideoStreams, info.AudioStreams)
	}
}

func TestParseSeconds(t *testing.T) {
	cases := []struct {
		raw    string
		want   float64
		wantOK bool
	}{
		{"1440.239", 1440.239, true},
		{" 60 ", 60, true},
		{"1e3", 1000, true},
		{"", 0, false},
		{"N/A", 0, false},
		{"NaN", 0, false},
		{"+Inf", 0, false},
		{"-Inf", 0, false},
		{"abc", 0, false},
	}
	for _, tc := range cases {
		got, ok := parseSeconds(tc.raw)
		if ok != tc.wantOK {
			t.Errorf("parseSeconds(%q) ok = %v, want %v", tc.raw, ok, tc.wantOK)
			continue
		}
		if ok && got != tc.want {
			t.Errorf("parseSeconds(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestParseDecodedFrames(t *testing.T) {
	cases := []struct {
		name   string
		stdout string
		want   int
	}{
		{"progress output with one frame", "frame=1\nfps=0.00\nprogress=end\n", 1},
		{"largest counter wins", "frame=1\nframe=2\nframe=7\nprogress=end\n", 7},
		{"crlf line endings", "frame=3\r\nprogress=end\r\n", 3},
		{"zero frames", "frame=0\nprogress=end\n", 0},
		{"no progress output", "", 0},
		{"garbage counter", "frame=abc\n", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseDecodedFrames([]byte(tc.stdout)); got != tc.want {
				t.Fatalf("parseDecodedFrames(%q) = %d, want %d", tc.stdout, got, tc.want)
			}
		})
	}
}
