package registry_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestCreateJobRejectsConflictingIntent(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	ctx := context.Background()
	intent, err := s.CreateSaveIntent(ctx, registry.LocalSaveIntent{
		TMDBID: 42, MediaType: "tv", Scope: registry.SaveScopeTitle, Mode: registry.SaveModeOn,
	})
	if err != nil {
		t.Fatal(err)
	}
	for n, tc := range []struct {
		name          string
		authorization registry.JobAuthorization
		id, revision  *int64
	}{
		{"missing grant", "", &intent.ID, &intent.Revision}, {"intent without identity", registry.JobAuthorizationIntent, nil, nil}, {"manual with intent", registry.JobAuthorizationManual, &intent.ID, &intent.Revision},
		{"manual with id only", registry.JobAuthorizationManual, &intent.ID, nil},
		{"manual with revision only", registry.JobAuthorizationManual, nil, &intent.Revision},
		{"intent with id only", registry.JobAuthorizationIntent, &intent.ID, nil},
		{"intent with revision only", registry.JobAuthorizationIntent, nil, &intent.Revision},
	} {
		t.Run(tc.name, func(t *testing.T) {
			season, episode := 1, n+1
			job := registry.DownloadJob{TMDBID: 42, MediaType: "tv", Season: &season, Episode: &episode,
				TargetQuality: "1080p", Authorization: tc.authorization, IntentID: tc.id, IntentRevision: tc.revision}
			created, err := s.CreateJob(ctx, job)
			if err == nil {
				t.Errorf("created conflicting job %d", created.ID)
			}
			job.IntentID, job.IntentRevision = nil, nil
			if job.Authorization != registry.JobAuthorizationManual {
				job.Authorization = registry.JobAuthorizationIntent
				job.IntentID, job.IntentRevision = &intent.ID, &intent.Revision
			}
			if _, err := s.CreateJob(ctx, job); err != nil {
				t.Errorf("create corrected job: %v", err)
			}
		})
	}
}
