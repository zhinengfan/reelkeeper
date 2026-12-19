package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func (s writeSetting) applyHint(ctx context.Context, dbPath, mediaRoot, storedRoot string) string {
	if s.Source != "unset" || ctx.Err() != nil {
		return ""
	}
	info, err := os.Lstat(dbPath)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	files, err := newArtifactFiles(mediaRoot, storedRoot)
	if err != nil {
		return ""
	}
	st, err := store.OpenReadOnly(dbPath)
	if err != nil {
		return ""
	}
	defer st.Close()
	return files.sampleHint(ctx, st)
}

func (s writeSetting) sampleHint(ctx context.Context, st *store.Store, mediaRoot, storedRoot string) string {
	if s.Source != "unset" || ctx.Err() != nil {
		return ""
	}
	files, err := newArtifactFiles(mediaRoot, storedRoot)
	if err != nil {
		return ""
	}
	return files.sampleHint(ctx, st)
}

func (files artifactFiles) sampleHint(ctx context.Context, st *store.Store) string {
	rows, err := st.ListArtifactsFiltered(ctx, store.ArtifactFilter{Kind: artifactKindStrm, Limit: 3})
	if err != nil || len(rows) == 0 {
		return ""
	}
	origin := ""
	for _, row := range rows {
		if ctx.Err() != nil || row.Path == nil || !strings.EqualFold(filepath.Ext(*row.Path), ".strm") {
			return ""
		}
		body, err := files.read(*row.Path, 4096)
		if err != nil {
			return ""
		}
		candidate := sampleOrigin(row, body)
		if candidate == "" || (origin != "" && candidate != origin) {
			return ""
		}
		origin = candidate
	}
	return fmt.Sprintf(" Reference only: %d registered strm samples point to %s. Not probed or adopted. Check player access.", len(rows), origin)
}

func sampleOrigin(row registry.Artifact, body string) string {
	identity := libraryfile.ParseStrmIdentity(body)
	if identity.Shape != libraryfile.ShapeStable || identity.URL != strings.TrimSpace(body) {
		return ""
	}
	if class, _ := artifactIdentityGate(row, identity); class != "" {
		return ""
	}
	u, err := url.Parse(identity.URL)
	if err != nil || u.User != nil || strings.Contains(identity.URL, "#") || u.EscapedPath() != "/hls" {
		return ""
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return ""
	}
	for _, key := range []string{"tmdb", "type", "season", "ep"} {
		if len(q[key]) > 1 {
			return ""
		}
	}
	candidate := u.Scheme + "://" + strings.ToLower(u.Host)
	if loopbackServeURLReason(candidate) != "" {
		return ""
	}
	return candidate
}
