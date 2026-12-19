package cms

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestSiteLimitAfterPhysicalWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	started := make(chan string, 4)
	unblockOne := make(chan struct{}, 2)
	finishStrict := make(chan struct{})
	var active, peak atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keyword := r.URL.Query().Get("wd")
		if keyword == "occupy" || keyword == "occupy2" {
			started <- keyword
			select {
			case <-unblockOne:
			case <-r.Context().Done():
				return
			}
		} else {
			n := active.Add(1)
			defer active.Add(-1)
			for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
			}
			started <- keyword
			select {
			case <-finishStrict:
			case <-r.Context().Done():
				return
			}
		}
		fmt.Fprint(w, `{"code":1,"list":[]}`)
	}))
	defer up.Close()
	defer cancel()
	ep := Endpoint{API: up.URL + "/shared", SharedID: true}
	alias := New(Config{Key: "other", Purpose: PurposePlayback, Endpoints: []Endpoint{ep}})
	strict := New(Config{Key: "strict", Purpose: PurposePlayback, Endpoints: []Endpoint{ep, {API: up.URL + "/sibling", SharedID: true}},
		APIPolicy: APIPolicy{Playback: APIRate{Burst: 2, RefillInterval: time.Second, MaxInFlight: 1}}})
	sibling := New(strict.Config().ForEndpoint(strict.Config().Endpoints[1])).ShareState(strict)
	done := make(chan error, 4)
	query := func(client *Client, keyword string) { _, err := client.SearchTitles(ctx, keyword); done <- err }
	waitStart := func() string {
		select {
		case name := <-started:
			return name
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return ""
		}
	}
	go query(alias, "occupy")
	go query(alias, "occupy2")
	waitStart()
	waitStart()
	go query(strict, "primary")
	// Wait for this public SearchTitles call to reach its physical quota.
	// Observing the slot notification avoids ordering the case with sleeps.
	for {
		endpointHealth.mu.Lock()
		state := endpointHealth.egress[physicalEndpointKey(ep.API)]
		waiting := state != nil && state.slotChange != nil
		endpointHealth.mu.Unlock()
		if waiting {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("did not reach physical quota")
		case <-time.After(time.Millisecond):
		}
	}
	unblockOne <- struct{}{}
	if got := waitStart(); got != "primary" {
		t.Fatalf("unexpected first arrival %s", got)
	}
	go query(sibling, "sibling")
	select {
	case <-started:
	case <-time.After(300 * time.Millisecond):
	}
	close(finishStrict)
	unblockOne <- struct{}{}
	for i := 0; i < 4; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("strict_site_peak=%d configured_max_in_flight=1 physical_queue_confirmed=true", peak.Load())
	if peak.Load() > 1 {
		t.Fatal("same station and purpose received simultaneous requests")
	}
}
