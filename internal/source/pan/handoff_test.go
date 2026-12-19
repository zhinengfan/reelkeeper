package pan

// Handoff tests: a stub QAS API plus temporary directories standing in for the
// rclone mount. No real QAS, no cloud account, no NAS path is touched.
//
// Two contracts get the most attention here because they are the ones that fail
// dangerously in the field: the external run must not leave/rewrite QAS tasks,
// and the cloud staging may only be deleted when the evidence proves it is this
// copy's and nothing else.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

// stubQAS is a QASAPI double that records what the handoff asked for. It has no
// task-list or delete methods at all: the handoff must not need them, and the
// build never removes remote content.
type stubQAS struct {
	mu  sync.Mutex
	run []QASTask
	// files is what SavePathDetail reports, keyed by save path.
	files map[string][]QASFile
	// runHook runs when RunTask is called (e.g. to simulate a slow transfer).
	runHook func()
	runErr  error
}

func newStubQAS() *stubQAS {
	return &stubQAS{files: map[string][]QASFile{}}
}

func (s *stubQAS) RunTask(_ context.Context, task QASTask) (QASRunStream, error) {
	s.mu.Lock()
	s.run = append(s.run, task)
	hook := s.runHook
	err := s.runErr
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		return QASRunStream{}, err
	}
	return QASRunStream{Lines: []string{"转存完成"}, Done: true}, nil
}

func (s *stubQAS) SavePathDetail(_ context.Context, savePath string) (QASSavePath, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return QASSavePath{Files: append([]QASFile(nil), s.files[savePath]...)}, nil
}

func (s *stubQAS) runCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.run)
}

// testIdentity is one landing object.
func testIdentity(share string, tmdbID int64, season int) TransferIdentity {
	return TransferIdentity{ShareURL: share, TMDBID: tmdbID, Season: season}
}

const testShareURL = "https://drive.example/s/abc123"

// newTestHandoff builds a handoff over tmp dirs and the stub.
func newTestHandoff(t *testing.T, client QASAPI, opts ...func(*HandoffConfig)) (*Handoff, HandoffConfig) {
	t.Helper()
	mountRoot := t.TempDir()
	cfg := HandoffConfig{
		Client:       client,
		SaveRoot:     "/rk",
		MountRoot:    mountRoot,
		MountSubdir:  "rk",
		MountTimeout: 2 * time.Second,
		PollInterval: time.Millisecond,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	handoff, err := NewHandoff(cfg)
	if err != nil {
		t.Fatalf("NewHandoff: %v", err)
	}
	return handoff, cfg
}

// writeMountMedia creates one media file inside the staging directory.
func writeMountMedia(t *testing.T, handoff *Handoff, taskName, name string, body string) string {
	t.Helper()
	dir := handoff.mountPathFor(taskName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir staging: %v", err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write staging media: %v", err)
	}
	return path
}

// TestHandoffUsesTheDirectRunAndWaitsForMount pins the external contract: one
// inline run (the official no-save mode), then a real mount check.
func TestHandoffUsesTheDirectRunAndWaitsForMount(t *testing.T) {
	ctx := context.Background()
	client := newStubQAS()
	handoff, _ := newTestHandoff(t, client)
	identity := testIdentity(testShareURL, 42, 1)
	taskName := TaskNameFor(handoff.taskPrefix, identity)

	polls := 0
	handoff.wait = func(context.Context, time.Duration) error {
		polls++
		if polls == 3 {
			writeMountMedia(t, handoff, taskName, "S01E01.mp4", "video")
		}
		return nil
	}

	result, err := handoff.EnsureMounted(ctx, TransferRequest{Identity: identity, Title: &registry.Title{TMDBID: 42}})
	if err != nil {
		t.Fatalf("EnsureMounted: %v", err)
	}
	if client.runCount() != 1 {
		t.Fatalf("runs = %d, want one direct run", client.runCount())
	}
	if result.PriorMount {
		t.Fatal("PriorMount = true although the staging only appeared during the wait")
	}
	if polls < 3 {
		t.Fatalf("polls = %d, want the mount wait to have polled", polls)
	}
	if result.MountWaited <= 0 {
		t.Fatalf("MountWaited = %v, want the wait to be reported", result.MountWaited)
	}
	if len(result.MediaFiles) != 1 || !strings.HasSuffix(result.MediaFiles[0], "S01E01.mp4") {
		t.Fatalf("MediaFiles = %v, want the readable video that proved readiness", result.MediaFiles)
	}
	if want := filepath.Join(handoff.mountRoot, "rk", taskName); result.MountPath != want {
		t.Fatalf("mount path = %q, want %q", result.MountPath, want)
	}
	if result.SavePath != "/rk/"+taskName {
		t.Fatalf("save path = %q, want /rk/<staging>", result.SavePath)
	}
}

// TestHandoffDirectRunTaskIsInlineAndUnsaved checks the request itself: the task
// is sent inline to /run_script_now with our staging paths, and nothing else is
// expected from QAS.
func TestHandoffDirectRunTaskIsInlineAndUnsaved(t *testing.T) {
	ctx := context.Background()
	client := newStubQAS()
	handoff, _ := newTestHandoff(t, client)
	identity := testIdentity(testShareURL, 42, 1)
	taskName := TaskNameFor(handoff.taskPrefix, identity)
	// The run itself produces the files (as QAS + 飞牛 would).
	handoff.wait = func(context.Context, time.Duration) error {
		writeMountMedia(t, handoff, taskName, "S01E01.mp4", "video")
		return nil
	}

	if _, err := handoff.EnsureMounted(ctx, TransferRequest{Identity: identity}); err != nil {
		t.Fatalf("EnsureMounted: %v", err)
	}
	if client.runCount() != 1 {
		t.Fatalf("runs = %d, want 1", client.runCount())
	}
	client.mu.Lock()
	task := client.run[0]
	client.mu.Unlock()
	if task.TaskName != taskName || task.ShareURL != testShareURL || task.SavePath != "/rk/"+taskName {
		t.Fatalf("run task = %+v, want the inline staging task", task)
	}
}

// TestHandoffAlreadyMountedIssuesNoRun: a retry after a failed registration must
// not ask QAS again; the files are already readable.
func TestHandoffAlreadyMountedIssuesNoRun(t *testing.T) {
	ctx := context.Background()
	client := newStubQAS()
	handoff, _ := newTestHandoff(t, client)
	identity := testIdentity(testShareURL, 42, 1)
	taskName := TaskNameFor(handoff.taskPrefix, identity)
	writeMountMedia(t, handoff, taskName, "S01E01.mp4", "video")

	result, err := handoff.EnsureMounted(ctx, TransferRequest{Identity: identity})
	if err != nil {
		t.Fatalf("EnsureMounted: %v", err)
	}
	if client.runCount() != 0 {
		t.Fatalf("runs = %d, want 0 (the staging is already readable)", client.runCount())
	}
	if !result.PriorMount {
		t.Fatal("PriorMount = false, want true")
	}
}

// TestHandoffReadinessNeedsReadableNonEmptyMedia is the difference between "the
// path exists" and "the mount is ready": a zero-byte placeholder, a symlink
// (dangling or not) and a non-media file are not evidence.
func TestHandoffReadinessNeedsReadableNonEmptyMedia(t *testing.T) {
	client := newStubQAS()
	handoff, _ := newTestHandoff(t, client)
	identity := testIdentity(testShareURL, 42, 1)
	taskName := TaskNameFor(handoff.taskPrefix, identity)
	dir := handoff.mountPathFor(taskName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	// Empty video file: named like media, no content.
	if err := os.WriteFile(filepath.Join(dir, "S01E01.mp4"), nil, 0o644); err != nil {
		t.Fatalf("write empty: %v", err)
	}
	// A text file and a symlink to a real video outside the staging.
	if err := os.WriteFile(filepath.Join(dir, "notes.srt"), []byte("subtitle"), 0o644); err != nil {
		t.Fatalf("write srt: %v", err)
	}
	outside := filepath.Join(t.TempDir(), "outside.mp4")
	if err := os.WriteFile(outside, []byte("video"), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "linked.mp4")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, ready := handoff.mountMedia(dir); ready {
		t.Fatal("mountMedia accepted an empty placeholder / a symlink as readiness evidence")
	}

	// A real, readable, non-empty video file is evidence.
	writeMountMedia(t, handoff, taskName, "S01E02.mp4", "video-bytes")
	media, ready := handoff.mountMedia(dir)
	if !ready {
		t.Fatal("mountMedia rejected a readable non-empty video")
	}
	for _, file := range media {
		if strings.HasSuffix(file, "linked.mp4") || strings.HasSuffix(file, "S01E01.mp4") {
			t.Fatalf("media evidence includes a symlink or an empty file: %v", media)
		}
	}
}

// TestHandoffDistinguishesMountLagFromAnEmptyTransfer is the diagnostic that
// matters in the field: "the transfer saved files but the mount is not visible"
// must not read like "the share was empty".
func TestHandoffDistinguishesMountLagFromAnEmptyTransfer(t *testing.T) {
	ctx := context.Background()
	client := newStubQAS()
	handoff, _ := newTestHandoff(t, client, func(cfg *HandoffConfig) {
		cfg.MountTimeout = 10 * time.Millisecond
	})
	identity := testIdentity(testShareURL, 42, 1)
	taskName := TaskNameFor(handoff.taskPrefix, identity)
	savePath := "/rk/" + taskName

	client.files[savePath] = []QASFile{{Name: "S01E01.mp4", Size: 10}, {Name: "S01E02.mp4", Size: 10}}
	_, err := handoff.EnsureMounted(ctx, TransferRequest{Identity: identity})
	if !errors.Is(err, ErrMountNotReady) {
		t.Fatalf("EnsureMounted = %v, want ErrMountNotReady", err)
	}
	if !strings.Contains(err.Error(), "2 file(s)") || !strings.Contains(err.Error(), "mount_subdir") {
		t.Fatalf("mount-lag error does not carry the save-path evidence and the mapping hint: %v", err)
	}

	client.files = map[string][]QASFile{}
	_, err = handoff.EnsureMounted(ctx, TransferRequest{Identity: identity})
	if !errors.Is(err, ErrTransferIncomplete) {
		t.Fatalf("EnsureMounted = %v, want ErrTransferIncomplete", err)
	}
	if !strings.Contains(err.Error(), "banned") {
		t.Fatalf("empty-transfer error does not name the plausible causes: %v", err)
	}
}

func TestHandoffPollFitsRemainingMountTimeout(t *testing.T) {
	now := time.Unix(0, 0)
	handoff, _ := newTestHandoff(t, newStubQAS(), func(cfg *HandoffConfig) {
		cfg.Now = func() time.Time { return now }
		cfg.MountTimeout = 3 * time.Second
		cfg.PollInterval = 2 * time.Second
		cfg.Wait = func(_ context.Context, d time.Duration) error {
			now = now.Add(d)
			return nil
		}
	})
	_, err := handoff.EnsureMounted(context.Background(), TransferRequest{Identity: testIdentity(testShareURL, 42, 1)})
	if !errors.Is(err, ErrTransferIncomplete) || now.Unix() != 3 {
		t.Fatalf("mount wait = %ds, err = %v; want 3s and ErrTransferIncomplete", now.Unix(), err)
	}
}

// TestHandoffCancellationLeavesTheStagingAndDeletesNothing: a shutdown or a
// caller that gave up must not delete the transfer staging.
func TestHandoffCancellationLeavesTheStagingAndDeletesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	client := newStubQAS()
	handoff, _ := newTestHandoff(t, client)
	handoff.wait = func(context.Context, time.Duration) error {
		cancel()
		return context.Canceled
	}
	identity := testIdentity(testShareURL, 42, 1)
	_, err := handoff.EnsureMounted(ctx, TransferRequest{Identity: identity})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("EnsureMounted = %v, want context.Canceled", err)
	}
	if client.runCount() != 1 {
		t.Fatalf("runs = %d, want one run", client.runCount())
	}
}

// TestIdentityBindsTheStagingToOneLandingObject: the same share for another
// title or season is a different staging, so one work can never copy or clean
// another work's directory.
func TestIdentityBindsTheStagingToOneLandingObject(t *testing.T) {
	first := TaskNameFor("rk", testIdentity(testShareURL, 42, 1))
	if again := TaskNameFor("rk", testIdentity(testShareURL, 42, 1)); again != first {
		t.Fatalf("TaskNameFor is not deterministic: %q vs %q", first, again)
	}
	for _, other := range []TransferIdentity{
		testIdentity(testShareURL, 43, 1),                    // another work, same share
		testIdentity(testShareURL, 42, 2),                    // another season
		testIdentity("https://drive.example/s/other", 42, 1), // another share
	} {
		if got := TaskNameFor("rk", other); got == first {
			t.Fatalf("identity %+v mapped to the same staging %q", other, first)
		}
	}
	if !strings.HasPrefix(first, "rk-") {
		t.Fatalf("staging name %q does not carry the configured prefix", first)
	}
}

// TestNewHandoffRejectsHalfConfiguration keeps a handoff from assembling with a
// save root that cannot be mapped or a mount root that is relative.
func TestNewHandoffRejectsHalfConfiguration(t *testing.T) {
	base := HandoffConfig{Client: newStubQAS(), SaveRoot: "/rk", MountRoot: "/mnt/rclone"}
	cases := []struct {
		name string
		edit func(*HandoffConfig)
	}{
		{"no client", func(cfg *HandoffConfig) { cfg.Client = nil }},
		{"no save root", func(cfg *HandoffConfig) { cfg.SaveRoot = "" }},
		{"relative save root", func(cfg *HandoffConfig) { cfg.SaveRoot = "rk" }},
		{"no mount root", func(cfg *HandoffConfig) { cfg.MountRoot = "" }},
		{"relative mount root", func(cfg *HandoffConfig) { cfg.MountRoot = "mount" }},
	}
	for _, tc := range cases {
		cfg := base
		tc.edit(&cfg)
		if _, err := NewHandoff(cfg); err == nil {
			t.Errorf("NewHandoff accepted %s", tc.name)
		}
	}
}

// TestHandoffRejectsAnIdentityWithoutATitle keeps an unbound staging from being
// created: without a tmdb id the identity cannot name a landing object.
func TestHandoffRejectsAnIdentityWithoutATitle(t *testing.T) {
	client := newStubQAS()
	handoff, _ := newTestHandoff(t, client)
	_, err := handoff.EnsureMounted(context.Background(), TransferRequest{
		Identity: TransferIdentity{ShareURL: testShareURL},
	})
	if err == nil || !strings.Contains(err.Error(), "tmdb") {
		t.Fatalf("EnsureMounted = %v, want an identity error", err)
	}
	if client.runCount() != 0 {
		t.Fatal("an invalid identity still ran a transfer")
	}
}

// --- staging audit (no remote deletion) --------------------------------------

// auditFixture prepares a staging whose media set is exactly the registered set.
func auditFixture(t *testing.T) (*Handoff, TransferIdentity, []string) {
	t.Helper()
	client := newStubQAS()
	handoff, _ := newTestHandoff(t, client)
	identity := testIdentity(testShareURL, 42, 1)
	taskName := TaskNameFor(handoff.taskPrefix, identity)
	registered := []string{
		writeMountMedia(t, handoff, taskName, "S01E01.mp4", "video-1"),
		writeMountMedia(t, handoff, taskName, "S01E02.mp4", "video-2"),
	}
	return handoff, identity, registered
}

// auditRequest builds the request the engine would send.
func auditRequest(handoff *Handoff, identity TransferIdentity, registered []string) StagingAuditRequest {
	taskName := TaskNameFor(handoff.taskPrefix, identity)
	return StagingAuditRequest{
		Identity:        identity,
		TaskName:        taskName,
		SavePath:        "/rk/" + taskName,
		MountPath:       handoff.mountPathFor(taskName),
		RegisteredPaths: registered,
	}
}

// TestAuditStagingReportsEvidenceAndNeverDeletes: complete local evidence is
// reported as eligible, and the result still says the staging was retained.
func TestAuditStagingReportsEvidenceAndNeverDeletes(t *testing.T) {
	ctx := context.Background()
	handoff, identity, registered := auditFixture(t)
	audit, err := handoff.AuditStaging(ctx, auditRequest(handoff, identity, registered))
	if err != nil {
		t.Fatalf("AuditStaging: %v", err)
	}
	if !audit.Eligible {
		t.Fatalf("audit = %+v, want eligible for a matching staging", audit)
	}
	if audit.RemoteDeletion {
		t.Fatal("audit reports a remote deletion; this build must never delete remote content")
	}
	if !audit.IdentityOK || !audit.PathsOK {
		t.Fatalf("audit = %+v, want identity and paths accepted", audit)
	}
	if audit.LocalMedia != 2 || audit.RegisteredMedia != 2 {
		t.Fatalf("audit = %+v, want two local and two registered media files", audit)
	}
	if len(audit.Problems) != 0 {
		t.Fatalf("audit problems = %v, want none", audit.Problems)
	}
}

// TestAuditStagingRefusesUnprovenStaging is the counterexample table: every
// mismatch is a Problem and leaves the staging ineligible.
func TestAuditStagingRefusesUnprovenStaging(t *testing.T) {
	cases := []struct {
		name string
		edit func(t *testing.T, handoff *Handoff, req *StagingAuditRequest, registered []string) []string
		why  string
	}{
		{
			name: "another share with the same prefix",
			edit: func(t *testing.T, handoff *Handoff, req *StagingAuditRequest, registered []string) []string {
				other := testIdentity("https://drive.example/s/other", 42, 1)
				req.TaskName = TaskNameFor(handoff.taskPrefix, other)
				return registered
			},
			why: "does not belong to this identity",
		},
		{
			name: "another season of the same share",
			edit: func(t *testing.T, handoff *Handoff, req *StagingAuditRequest, registered []string) []string {
				other := testIdentity(testShareURL, 42, 2)
				req.TaskName = TaskNameFor(handoff.taskPrefix, other)
				return registered
			},
			why: "does not belong to this identity",
		},
		{
			name: "save path outside the derived staging",
			edit: func(t *testing.T, handoff *Handoff, req *StagingAuditRequest, registered []string) []string {
				req.SavePath = "/rk/someone-elses-directory"
				return registered
			},
			why: "is not this identity's staging",
		},
		{
			name: "mount path outside the derived staging",
			edit: func(t *testing.T, handoff *Handoff, req *StagingAuditRequest, registered []string) []string {
				req.MountPath = "/vol02/other-mount"
				return registered
			},
			why: "is not this identity's staging",
		},
		{
			name: "extra media left by another work",
			edit: func(t *testing.T, handoff *Handoff, req *StagingAuditRequest, registered []string) []string {
				dir := handoff.mountPathFor(req.TaskName)
				if err := os.WriteFile(filepath.Join(dir, "S02E01.mp4"), []byte("other-work"), 0o644); err != nil {
					t.Fatalf("write extra media: %v", err)
				}
				return registered
			},
			why: "not a registered file",
		},
		{
			name: "only part of the copy registered",
			edit: func(t *testing.T, handoff *Handoff, req *StagingAuditRequest, registered []string) []string {
				return registered[:1]
			},
			why: "not a registered file",
		},
		{
			name: "no registered media at all",
			edit: func(t *testing.T, handoff *Handoff, req *StagingAuditRequest, registered []string) []string {
				return nil
			},
			why: "no registered media file",
		},
		{
			name: "registered path outside the staging",
			edit: func(t *testing.T, handoff *Handoff, req *StagingAuditRequest, registered []string) []string {
				outside := filepath.Join(t.TempDir(), "S01E01.mp4")
				if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
					t.Fatalf("write outside: %v", err)
				}
				return append(append([]string(nil), registered...), outside)
			},
			why: "outside the staging",
		},
		{
			name: "registered path is a symlink",
			edit: func(t *testing.T, handoff *Handoff, req *StagingAuditRequest, registered []string) []string {
				link := filepath.Join(handoff.mountPathFor(req.TaskName), "S01E03.mp4")
				if err := os.Symlink(registered[0], link); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				return append(append([]string(nil), registered...), link)
			},
			why: "not a regular file",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			handoff, identity, registered := auditFixture(t)
			req := auditRequest(handoff, identity, registered)
			req.RegisteredPaths = tc.edit(t, handoff, &req, registered)
			audit, err := handoff.AuditStaging(ctx, req)
			if err != nil {
				t.Fatalf("AuditStaging: %v", err)
			}
			if audit.Eligible || audit.RemoteDeletion {
				t.Fatalf("audit = %+v, want ineligible and no deletion", audit)
			}
			if !strings.Contains(strings.Join(audit.Problems, "\n"), tc.why) {
				t.Fatalf("problems = %v, want one to explain %q", audit.Problems, tc.why)
			}
		})
	}
}

// TestAuditStagingKeepsAnotherWorksStaging: one share can carry several works.
// Each landing object has its own staging; cross-registered paths are refused and
// one work's directory is never accepted for the other.
func TestAuditStagingKeepsAnotherWorksStaging(t *testing.T) {
	ctx := context.Background()
	client := newStubQAS()
	handoff, _ := newTestHandoff(t, client)
	first := testIdentity(testShareURL, 42, 1)
	second := testIdentity(testShareURL, 43, 1)
	firstRegistered := []string{writeMountMedia(t, handoff, TaskNameFor(handoff.taskPrefix, first), "S01E01.mp4", "a")}
	secondRegistered := []string{writeMountMedia(t, handoff, TaskNameFor(handoff.taskPrefix, second), "S01E01.mp4", "b")}

	audit, err := handoff.AuditStaging(ctx, auditRequest(handoff, first, secondRegistered))
	if err != nil {
		t.Fatalf("AuditStaging: %v", err)
	}
	if audit.Eligible {
		t.Fatalf("audit = %+v, want the other work's paths to be refused", audit)
	}
	if !strings.Contains(strings.Join(audit.Problems, "\n"), "outside the staging") {
		t.Fatalf("problems = %v, want the cross-work path to be outside the staging", audit.Problems)
	}

	audit, err = handoff.AuditStaging(ctx, auditRequest(handoff, first, firstRegistered))
	if err != nil {
		t.Fatalf("AuditStaging: %v", err)
	}
	if !audit.Eligible {
		t.Fatalf("audit = %+v, want the own staging eligible", audit)
	}
}

// TestAuditStagingRefusesASymlinkedStaging: a staging path that is a symlink can
// point at another directory (another work, a replaced mount, a user folder), so
// it is never accepted as this transfer's staging.
func TestAuditStagingRefusesASymlinkedStaging(t *testing.T) {
	ctx := context.Background()
	client := newStubQAS()
	handoff, _ := newTestHandoff(t, client)
	identity := testIdentity(testShareURL, 42, 1)
	taskName := TaskNameFor(handoff.taskPrefix, identity)

	external := t.TempDir()
	media := filepath.Join(external, "S01E01.mp4")
	if err := os.WriteFile(media, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := handoff.mountPathFor(taskName)
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, link); err != nil {
		t.Fatal(err)
	}

	audit, err := handoff.AuditStaging(ctx, auditRequest(handoff, identity, []string{filepath.Join(link, "S01E01.mp4")}))
	if err != nil {
		t.Fatalf("AuditStaging: %v", err)
	}
	if audit.Eligible {
		t.Fatalf("audit = %+v, want a symlinked staging refused", audit)
	}
	if !strings.Contains(strings.Join(audit.Problems, "\n"), "symlink") {
		t.Fatalf("problems = %v, want the symlink named", audit.Problems)
	}
}

// TestPriorMountRefusesASymlinkedStaging: a replaced staging (symlink to another
// directory) must not make the round skip the transfer and copy foreign files.
func TestPriorMountRefusesASymlinkedStaging(t *testing.T) {
	ctx := context.Background()
	client := newStubQAS()
	handoff, _ := newTestHandoff(t, client, func(cfg *HandoffConfig) {
		cfg.MountTimeout = 5 * time.Millisecond
	})
	identity := testIdentity(testShareURL, 42, 1)
	taskName := TaskNameFor(handoff.taskPrefix, identity)
	taskName2 := taskName
	external := t.TempDir()
	if err := os.WriteFile(filepath.Join(external, "S01E01.mp4"), []byte("foreign"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := handoff.mountPathFor(taskName2)
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, link); err != nil {
		t.Fatal(err)
	}
	client.files["/rk/"+taskName] = []QASFile{{Name: "S01E01.mp4", Size: 7}}

	result, err := handoff.EnsureMounted(ctx, TransferRequest{Identity: identity})
	if !errors.Is(err, ErrMountNotReady) {
		t.Fatalf("EnsureMounted = %v, want ErrMountNotReady for a symlinked staging", err)
	}
	if result.PriorMount || len(result.MediaFiles) != 0 {
		t.Fatalf("result = %+v, want no prior mount and no accepted media", result)
	}
}
