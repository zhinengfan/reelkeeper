package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func reserveDelivery(t *testing.T, s *store.Store, ctx context.Context, remote bool) store.SubmittedEpisode {
	t.Helper()
	registerFavoriteTitle(t, s, 413)
	job := tvJob(413, 1, 2, "1080p")
	job.MinQuality, job.MinWidth, job.MinHeight = "1080p", 1920, 1080
	j, err := s.CreateJob(ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	j, err = s.TransitionJob(ctx, j.ID, j.Version, registry.JobSearching, registry.JobTransition{})
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	r := store.DownloadSubmission{
		JobVersion: j.Version,
		Attempt:    registry.DownloadAttempt{JobID: j.ID, DownloaderKind: "pan", DownloaderInstanceID: "primary", SavePath: p("/incoming"), ExternalID: &digest, PayloadRef: p(digest + ".payload"), PayloadSHA256: &digest, CandidateSnapshot: p(`{"size":120}`)},
		Episode:    registry.DownloadAttemptEpisode{Season: 1, Episode: 2, Bytes: p(int64(120)), SourceRelPath: p("episode.mkv")},
		Delivery:   &store.DeliveryBinding{Transfer: remote},
	}
	if _, err := s.CreateDownloadSubmissions(ctx, []store.DownloadSubmission{r, r}); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatalf("duplicate bundle %v", err)
	}
	if attempts, err := s.ListAttempts(ctx, j.ID); err != nil || len(attempts) != 0 {
		t.Fatal("partial reservation")
	}
	pair, err := s.CreateDownloadSubmissions(ctx, []store.DownloadSubmission{r})
	if err != nil {
		t.Fatal(err)
	}
	pair[0].Job, err = s.TransitionJob(ctx, j.ID, pair[0].Job.Version, registry.JobQueued, registry.JobTransition{})
	if err != nil {
		t.Fatal(err)
	}
	return pair[0]
}

func TestDeliveryLostReceiptSurvivesCancellation(t *testing.T) {
	s, ctx := newStore(t)
	pair := reserveDelivery(t, s, ctx, true)
	j := pair.Job
	transfer, err := s.DeliveryStep(ctx, pair.Attempt.ID, registry.DeliveryTransfer)
	if err != nil {
		t.Fatal(err)
	}
	fetch, err := s.DeliveryStep(ctx, pair.Attempt.ID, registry.DeliveryFetch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.AdvanceDelivery(ctx, fetch, j.Version, registry.SubmissionSubmitted, "", "", pair.Job.UpdatedAt); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatalf("fetch before transfer %v", err)
	}
	sent, err := s.AdvanceDelivery(ctx, transfer, j.Version, registry.SubmissionSubmitted, "", "", pair.Job.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.AdvanceDelivery(ctx, transfer, j.Version, registry.SubmissionSubmitted, "", "", pair.Job.UpdatedAt); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatal("duplicate external action")
	}
	closed, err := s.TransitionJob(ctx, j.ID, j.Version, registry.JobCanceled, registry.JobTransition{})
	if err != nil {
		t.Fatal(err)
	}
	checkedAt := closed.UpdatedAt + 60
	unknown, err := s.AdvanceDelivery(ctx, sent, j.Version, registry.SubmissionUnknown, "", "", checkedAt)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.GetAttempt(ctx, pair.Attempt.ID)
	if err != nil || a.Rechecks != 1 || unknown.Checks != a.Rechecks || a.LastSeenAt == nil || *a.LastSeenAt != checkedAt || unknown.UpdatedAt != checkedAt {
		t.Fatal("closed recovery lost the phase check or its timestamp", err)
	}
	if _, err = s.AdvanceDelivery(ctx, unknown, j.Version, registry.SubmissionPending, "", "", checkedAt); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatal("ambiguous transfer replayed")
	}
	if _, err = s.AdvanceDelivery(ctx, unknown, j.Version, store.DeliveryNotSent, "", "", checkedAt); !errors.Is(err, store.ErrInvalidTransition) {
		t.Fatal("an unknown delivery was treated as definitely unsent")
	}
	if _, err = s.CreateJob(ctx, tvJob(413, 1, 2, "2160p")); !errors.Is(err, store.ErrExists) {
		t.Fatalf("canceled ambiguous transfer released the episode %v", err)
	}
	if err = s.ResolveSubmission(ctx, pair.Attempt.ID, closed.Version, "ended"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.AdvanceDelivery(ctx, unknown, j.Version, registry.SubmissionUnknown, "", "", checkedAt); !errors.Is(err, store.ErrVersionConflict) {
		t.Fatal("late callback overwrote resolution")
	}
	if _, err = s.CreateJob(ctx, tvJob(413, 1, 2, "2160p")); err != nil {
		t.Fatal(err)
	}
}

func TestDeliveryNotSentRestoresOnlyOneMarker(t *testing.T) {
	s, ctx := newStore(t)
	pair := reserveDelivery(t, s, ctx, true)
	step, err := s.DeliveryStep(ctx, pair.Attempt.ID, registry.DeliveryTransfer)
	if err != nil {
		t.Fatal(err)
	}
	for failures, outcome := range []string{registry.SubmissionPending, store.DeliveryNotSent} {
		sent, err := s.AdvanceDelivery(ctx, step, pair.Job.Version, registry.SubmissionSubmitted, "", "", pair.Job.UpdatedAt)
		if err != nil {
			t.Fatal(err)
		}
		step, err = s.AdvanceDelivery(ctx, sent, pair.Job.Version, outcome, "", "", pair.Job.UpdatedAt)
		if err != nil || step.State != registry.SubmissionPending || step.Checks != failures {
			t.Fatalf("outcome=%s checks=%d err=%v", outcome, step.Checks, err)
		}
		if _, err := s.AdvanceDelivery(ctx, sent, pair.Job.Version, outcome, "", "", pair.Job.UpdatedAt); !errors.Is(err, store.ErrVersionConflict) {
			t.Fatal("duplicate rollback escaped the version check")
		}
		a, err := s.GetAttempt(ctx, pair.Attempt.ID)
		if err != nil || a.SubmitCount != 0 || a.SubmittedAt != nil {
			t.Fatalf("unsent transfer counted: %d, %v", a.SubmitCount, err)
		}
	}
}

func TestDeliveryExclusionsUseMeasuredDimensions(t *testing.T) {
	for _, reason := range []string{"verification", "invalid_media"} {
		t.Run(reason, func(t *testing.T) {
			s, ctx := newStore(t)
			pair := reserveDelivery(t, s, ctx, false)
			j, err := s.TransitionJob(ctx, pair.Job.ID, pair.Job.Version, registry.JobDownloading, registry.JobTransition{})
			if err != nil {
				t.Fatal(err)
			}
			fetch, err := s.DeliveryStep(ctx, pair.Attempt.ID, registry.DeliveryFetch)
			if err != nil {
				t.Fatal(err)
			}
			sent, err := s.AdvanceDelivery(ctx, fetch, j.Version, registry.SubmissionSubmitted, "", "", pair.Job.UpdatedAt)
			if err != nil {
				t.Fatal(err)
			}
			digest := strings.Repeat("d", 64)
			if _, err := s.AdvanceDelivery(ctx, sent, j.Version, registry.SubmissionConfirmed, digest+".payload", digest, pair.Job.UpdatedAt); err != nil {
				t.Fatal(err)
			}
			j, err = s.TransitionJob(ctx, j.ID, j.Version, registry.JobVerifying, registry.JobTransition{})
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.TransitionJob(ctx, j.ID, j.Version, registry.JobFailed, registry.JobTransition{
				RejectedAttempt: pair.Attempt.ID, ErrorClass: reason, MeasuredWidth: 1280, MeasuredHeight: 720, MeasuredQuality: "720p",
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, floor := range [][2]int{{1280, 720}, {1281, 720}, {1280, 721}, {1920, 1080}} {
				excluded, err := s.DeliveryExclusions(ctx, j, floor[0], floor[1])
				want := reason == "invalid_media" || floor[0] > 1280 || floor[1] > 720
				if err != nil || (excluded[*pair.Attempt.ExternalID] != "") != want {
					t.Fatalf("floor=%v excluded=%v want=%t err=%v", floor, excluded, want, err)
				}
			}
		})
	}
}

func TestDeliveryConfirmsEachStepOnce(t *testing.T) {
	for _, remote := range []bool{true, false} {
		s, ctx := newStore(t)
		pair := reserveDelivery(t, s, ctx, remote)
		j := pair.Job
		ack := strings.Repeat("b", 64)
		for _, phase := range []string{registry.DeliveryTransfer, registry.DeliveryFetch} {
			step, err := s.DeliveryStep(ctx, pair.Attempt.ID, phase)
			if phase == registry.DeliveryTransfer && !remote {
				if !errors.Is(err, store.ErrNotFound) {
					t.Fatal("local delivery has a cloud transfer")
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if phase == registry.DeliveryFetch {
				j, err = s.TransitionJob(ctx, j.ID, j.Version, registry.JobDownloading, registry.JobTransition{})
				if err != nil {
					t.Fatal(err)
				}
			}
			sent, err := s.AdvanceDelivery(ctx, step, j.Version, registry.SubmissionSubmitted, "", "", pair.Job.UpdatedAt)
			if err != nil {
				t.Fatal(err)
			}
			done, err := s.AdvanceDelivery(ctx, sent, j.Version, registry.SubmissionConfirmed, ack+".payload", ack, pair.Job.UpdatedAt)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.AdvanceDelivery(ctx, done, j.Version, registry.SubmissionSubmitted, "", "", pair.Job.UpdatedAt); !errors.Is(err, store.ErrInvalidTransition) {
				t.Fatal("confirmed step submitted twice")
			}
		}
	}
}

func TestShareRefRequiresPrivateLiveSelection(t *testing.T) {
	s, ctx := newStore(t)
	registerFavoriteTitle(t, s, 413)
	digest := strings.Repeat("f", 64)
	for _, tc := range []struct {
		kind, locator string
		live          bool
		ok            bool
	}{
		{"pan", "share:" + digest, true, true},
		{"bt", "share:" + digest, true, false},
		{"pan", "https://files.invalid/s/old", true, false},
		{"pan", "share:" + strings.Repeat("z", 64), true, false},
		{"pan", "share:" + digest, false, false},
	} {
		row := &registry.Source{Kind: &tc.kind, Locator: &tc.locator, TMDBID: p(int64(413)), Season: p(3), Alive: &tc.live}
		id, err := s.UpsertSource(ctx, row)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ShareRef(ctx, id, 413, 2); !errors.Is(err, store.ErrNotFound) {
			t.Fatal("wrong season")
		}
		if _, err := s.ShareRef(ctx, id, 42, 3); !errors.Is(err, store.ErrNotFound) {
			t.Fatal("wrong title")
		}
		ref, err := s.ShareRef(ctx, id, 413, 3)
		if tc.ok && (err != nil || ref != digest) || !tc.ok && (!errors.Is(err, store.ErrNotFound) || ref != "") {
			t.Fatal(tc, err)
		}
	}
}
