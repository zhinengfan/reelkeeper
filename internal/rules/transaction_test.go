package rules

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

func groupFixture(t *testing.T) (*Snapshot, map[string][]byte) {
	t.Helper()
	dir := t.TempDir()
	for _, file := range DocumentNames {
		if file == SourcesFile {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, file), []byte("# keep\n{}\n"), 0640); err != nil {
			t.Fatal(err)
		}
	}
	base, err := ReadSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	return base, map[string][]byte{RulesFile: []byte("routing: []\n"), SourcesFile: []byte("cms: []\n")}
}

func TestGroupPublication(t *testing.T) {
	base, changes := groupFixture(t)
	expected, _ := base.With(changes)
	verified := false
	verify := func(dir string) error {
		if dir == base.Dir {
			t.Fatal("validation changed the live directory")
		}
		staged, err := ReadSnapshot(dir)
		if err != nil {
			return err
		}
		if staged.Revision() != expected.Revision() {
			t.Fatal("incomplete candidate")
		}
		verified = true
		return nil
	}
	rev, err := CommitDocuments(context.Background(), base, changes, "human", verify)
	if err != nil || !verified || rev != expected.Revision() {
		t.Fatalf("rev=%s validated=%t err=%v", rev, verified, err)
	}
	got, err := ReadSnapshot(base.Dir)
	if err != nil || got.Revision() != rev {
		t.Fatalf("bad publication: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(base.Dir, HistoryFile))
	if err != nil || bytes.Index(body, []byte(SourcesFile)) < 0 || bytes.Index(body, []byte(SourcesFile)) >= bytes.Index(body, []byte(RulesFile)) {
		t.Fatalf("publication order: %s %v", body, err)
	}
	for name, want := range map[string]os.FileMode{RulesFile: 0640, SourcesFile: 0600, config.GenerationFile: 0600} {
		info, err := os.Stat(filepath.Join(base.Dir, name))
		if err != nil || info.Mode().Perm() != want {
			t.Errorf("mode of %s: %v %v", name, info, err)
		}
	}
	if _, err := CommitDocuments(context.Background(), base, changes, "human", verify); !errors.Is(err, ErrStalePlan) {
		t.Fatal(err)
	}
}

func TestSharedDocumentModeSurvivesUpdate(t *testing.T) {
	base, changes := groupFixture(t)
	ctx := context.Background()
	marker := filepath.Join(base.Dir, config.GenerationFile)
	if err := os.WriteFile(marker, []byte(strings.Repeat("a", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	paths := []string{marker, filepath.Join(base.Dir, RulesFile)}
	for _, path := range paths {
		if err := os.Chmod(path, 0777); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := CommitDocuments(ctx, base, changes, "human", func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if mode := fileMode(t, path); mode != 0777 {
			t.Errorf("changed %s to %04o", filepath.Base(path), mode)
		}
	}
}

func TestGroupValidationAndStaleNeighbor(t *testing.T) {
	base, changes := groupFixture(t)
	ctx := context.Background()
	invalid := errors.New("invalid settings")
	if _, err := CommitDocuments(ctx, base, changes, "human", func(string) error { return invalid }); !errors.Is(err, invalid) {
		t.Fatal(err)
	}
	neighbor := DocumentNames[len(DocumentNames)-1]
	_, err := CommitDocuments(ctx, base, changes, "human", func(string) error {
		return os.WriteFile(filepath.Join(base.Dir, neighbor), []byte("# edited\n"), 0600)
	})
	if !errors.Is(err, ErrStalePlan) || !strings.Contains(err.Error(), neighbor) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(base.Dir, SourcesFile)); !os.IsNotExist(err) {
		t.Fatal("partial update")
	}
	if _, err = base.With(map[string][]byte{"../other": {}}); !errors.Is(err, ErrUnknownDocument) {
		t.Fatal(err)
	}
}

func TestInterruptedGroupRecovery(t *testing.T) {
	for _, stop := range []int{0, 1, 2} {
		base, changes := groupFixture(t)
		next, _ := base.With(changes)
		j, err := prepareDocuments(base, next)
		if err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(base.Dir, config.GenerationFile)
		if err := os.Chmod(marker, 0660); err != nil {
			t.Fatal(err)
		}
		for _, change := range j.Changes[:stop] {
			if err := writeFileAtomicFor(filepath.Join(base.Dir, change.File), next.Files[change.File], 0600, true); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = ReadSnapshot(base.Dir); !errors.Is(err, config.ErrPending) {
			t.Fatal(err)
		}
		if _, err = config.LoadSources(filepath.Join(base.Dir, SourcesFile)); !errors.Is(err, config.ErrPending) {
			t.Fatal(err)
		}
		if _, err = Load(base.Dir); !errors.Is(err, config.ErrPending) {
			t.Fatal(err)
		}
		if err = withLock(base.Dir, func(*Lock) error { t.Fatal("writer entered during recovery"); return nil }); !errors.Is(err, config.ErrPending) {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if err = RecoverDocuments(context.Background(), base.Dir); err != nil {
				t.Fatal(err)
			}
			got, err := ReadSnapshot(base.Dir)
			if err != nil || got.Revision() != base.Revision() {
				t.Fatalf("failed recovery at %d: %v", stop, err)
			}
		}
		if mode := fileMode(t, marker); mode != 0660 {
			t.Fatalf("recovery changed marker mode to %04o", mode)
		}
		if err := config.CheckGeneration(base.Dir, ""); !errors.Is(err, config.ErrChanged) {
			t.Fatal(err)
		}
	}
}

func TestGroupRecoveryRefusesForeignEditOrMissingBackup(t *testing.T) {
	for _, foreign := range []bool{true, false} {
		base, changes := groupFixture(t)
		next, _ := base.With(changes)
		j, err := prepareDocuments(base, next)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range j.Changes {
			if err := writeFileAtomicFor(filepath.Join(base.Dir, c.File), next.Files[c.File], 0600, true); err != nil {
				t.Fatal(err)
			}
		}
		if foreign {
			err = os.WriteFile(filepath.Join(base.Dir, HooksFile), []byte("# later"), 0600)
		} else {
			err = os.Remove(filepath.Join(base.Dir, backupDir, j.Changes[0].Backup))
		}
		if err != nil {
			t.Fatal(err)
		}
		if err = RecoverDocuments(context.Background(), base.Dir); err == nil {
			t.Fatal("unsafe recovery")
		}
		if _, err = ReadSnapshot(base.Dir); !errors.Is(err, config.ErrPending) {
			t.Fatal(err)
		}
		for name, want := range changes {
			if body, err := os.ReadFile(filepath.Join(base.Dir, name)); err != nil || !bytes.Equal(body, want) {
				t.Fatal("partial rollback")
			}
		}
	}
}
