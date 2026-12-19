package play

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

func TestPlaylistResponseBase(t *testing.T) {
	const body = "#EXTM3U\n#EXTINF:2,\ns.ts\n#EXT-X-ENDLIST\n"
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/dir/live", 302)
			return
		}
		fmt.Fprint(w, body)
	}))
	defer h.Close()
	for _, tc := range []struct {
		name    string
		request *http.Request
		path    string
	}{
		{"redirect", nil, "/dir/s.ts"}, {"no request", nil, "/s.ts"}, {"no URL", &http.Request{}, "/s.ts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{Client: &http.Client{}}
			if tc.name != "redirect" {
				s.Client.Transport = startupRoundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Request: tc.request, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
			}
			p, err := s.resolvePlaylist(context.Background(), cms.Config{}, h.URL+"/old", time.Second, playlistResponse, masterFollowFirst)
			if err != nil {
				t.Fatal(err)
			}
			if got := p.Segments[0].URI; got != h.URL+tc.path {
				t.Fatal(got)
			}
		})
	}
}

func TestEpisodeProbeCallerCanceled(t *testing.T) {
	for _, prefix := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		s := &Server{Client: &http.Client{Transport: startupRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			cancel()
			if !prefix {
				return nil, context.Canceled
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("#EXT"))}, nil
		})}}
		_, err := s.resolvePlaylist(ctx, cms.Config{}, "http://localhost/page", time.Second, episodeResponse, masterFollowFirst)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("prefix=%t: %v", prefix, err)
		}
	}
}
