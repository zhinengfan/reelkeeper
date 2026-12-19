package lifecycle

// Ownership evidence for physical deletion.
//
// A Pruned title and an artifact row are historical records: they prove what rk once wrote,
// not what sits at the path now, so cleanup needs evidence from the file itself. strm: a
// stable rk address (/hls?tmdb=&type=&season=&ep=) whose tmdb/season/episode match the row —
// a link that is not an rk address carries no identity and is protected even when Pruned.
// mp4: no write-time content or ownership identity exists in the registry, and preview-time
// size/mtime cannot prove identity, so Pruned mp4 is kept by default and reported as
// protected capacity. There is deliberately no global override: the operator can inspect the
// protected bucket, but this command will not delete an unproven mp4.

import (
	"os"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
)

// Evidence categories are stable JSON keys in the capacity cleanup report.
const (
	EvidenceEligible        = "eligible"
	EvidenceMP4NoWriteProof = "mp4_no_write_proof"
	EvidenceStrmCoords      = "strm_coords_mismatch"
	EvidenceForeignContent  = "foreign_content"
	EvidenceSymlink         = "symlink"
	EvidenceNotRegular      = "not_regular"
	EvidenceNoCoordinates   = "no_coordinates"
	EvidenceUnsupportedKind = "unsupported_kind"
	EvidenceUnreadable      = "unreadable"
)

// prunedEvidence is the deletion verdict for one present Pruned file.
type prunedEvidence struct {
	Eligible bool
	Category string
	Reason   string
}

// prunedFileFacts are the registry coordinates plus the inspected path.
type prunedFileFacts struct {
	TMDBID  int64
	Season  int
	Episode int
	Kind    string
	Path    string
}

// prunedDeletionEvidence checks the file itself against trusted ownership
// semantics. The caller must already know the file is a present regular path
// from the disk check; this function re-Lstats and inspects content anyway.
func prunedDeletionEvidence(facts prunedFileFacts) prunedEvidence {
	kind := strings.ToLower(strings.TrimSpace(facts.Kind))
	switch kind {
	case "mp4":
		return prunedEvidence{
			Category: EvidenceMP4NoWriteProof,
			Reason: "kind=mp4 lacks write-time ownership evidence (no registered hash or size). " +
				"preview size and mtime only describe the current file. Kept and counted separately",
		}
	case "strm":
		// Continue below.
	default:
		return prunedEvidence{
			Category: EvidenceUnsupportedKind,
			Reason:   "kind=" + orUnknown(facts.Kind) + ": cleanup requires strm ownership evidence",
		}
	}
	if facts.TMDBID == 0 || facts.Season <= 0 || facts.Episode <= 0 {
		return prunedEvidence{
			Category: EvidenceNoCoordinates,
			Reason:   "registration lacks TMDB ID, season or episode, cannot verify strm ownership. Kept file",
		}
	}
	info, err := os.Lstat(facts.Path)
	if err != nil {
		return prunedEvidence{Category: EvidenceUnreadable, Reason: "lstat before deletion failed: " + err.Error()}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return prunedEvidence{Category: EvidenceSymlink, Reason: "cleanup never deletes symlinks or their targets"}
	}
	if !info.Mode().IsRegular() {
		return prunedEvidence{Category: EvidenceNotRegular, Reason: "path is not a regular file, kept it"}
	}
	inspection := libraryfile.Inspect(filepathDir(facts.Path), facts.Path)
	if inspection.Kind != libraryfile.KindManagedStrm {
		return prunedEvidence{Category: EvidenceForeignContent, Reason: "content is not an rk strm, kept possible replacement"}
	}
	ownership := inspection.Ownership
	if ownership.Shape != libraryfile.ShapeStable ||
		ownership.TMDBID != facts.TMDBID ||
		ownership.Season != facts.Season ||
		ownership.Episode != facts.Episode {
		return prunedEvidence{
			Category: EvidenceStrmCoords,
			Reason:   "strm IDs differ from registration, kept file",
		}
	}
	return prunedEvidence{Eligible: true, Category: EvidenceEligible}
}

// filepathDir is a tiny helper kept here so the evidence file does not import
// path/filepath just for Dir; the caller passes a full path.
func filepathDir(path string) string {
	index := strings.LastIndexByte(path, os.PathSeparator)
	if index < 0 {
		return "."
	}
	if index == 0 {
		return string(os.PathSeparator)
	}
	return path[:index]
}
