package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func newDownloadWhyCmd(global *globalOptions) *cobra.Command {
	var f decision.Filter
	cmd := &cobra.Command{
		Use:   "why --tmdb 123 --season 1 --episode 12",
		Short: "Explain download decisions for an episode",
		Long:  "Read local history, newest first, without contacting sources or downloaders.\n--before filters history only. Job status is always current.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := f.Validate(); err != nil {
				return usageError{err}
			}
			s, err := store.OpenReadOnly(downloadDBPath(global), "event", "download_job", "download_attempt", "library_ingest", "download_search_detail", "download_torrent", "download_attempt_episode", "user_state", "local_save_intent", "local_save_exclusion", "withdrawal", "episode")
			switch {
			case errors.Is(err, fs.ErrNotExist):
				if global.json {
					return errors.New("registry.db not found. " + registryHint)
				}
				return fmt.Errorf("registry.db not found at %s. "+registryHint, downloadDBPath(global))
			case errors.Is(err, store.ErrSchemaIncompatible):
				return errors.New("incompatible registry.db format. No changes made")
			case err != nil:
				return errors.New("cannot open registry.db for reading. Check file permissions")
			}
			defer s.Close()
			report, err := decision.Read(cmd.Context(), s, f)
			if err != nil {
				return errors.New("could not read download history")
			}
			if global != nil && global.json {
				return encodeJSON(cmd.OutOrStdout(), report)
			}
			printDownloadWhy(cmd.OutOrStdout(), report)
			return nil
		},
	}
	cmd.Flags().Int64Var(&f.TMDBID, "tmdb", 0, "TMDB ID (required)")
	cmd.Flags().IntVar(&f.Season, "season", 0, "Season number (required)")
	cmd.Flags().IntVar(&f.Episode, "episode", 0, "Episode number (required)")
	cmd.Flags().IntVar(&f.Limit, "limit", 3, "Rounds to show (1 to 10)")
	cmd.Flags().Int64Var(&f.Before, "before", 0, "Show rounds before this ID (next_before from the previous page)")
	return cmd
}

func printDownloadWhy(out io.Writer, r decision.Report) {
	fmt.Fprintf(out, "TMDB %d · S%02dE%02d\n", r.TMDBID, r.Season, r.Episode)
	if r.Current.Favorited != nil && *r.Current.Favorited {
		fmt.Fprintln(out, "Marked as a favorite locally.")
	}
	if r.Current.IntentID > 0 {
		fmt.Fprintf(out, "Save plan #%d · version %d · %s · %s\n", r.Current.IntentID, r.Current.IntentRevision, whyText(r.Current.IntentScope), whyText(r.Current.IntentState))
	} else {
		fmt.Fprintln(out, "No active save plan covers this episode.")
	}
	if r.Current.Withdrawn {
		fmt.Fprintln(out, "This episode is withdrawn.")
	}
	if r.Current.Excluded {
		fmt.Fprintln(out, "This episode is excluded.")
	}
	fmt.Fprintln(out, whyText(r.Current.NextStep))
	if len(r.Rounds) == 0 {
		if r.Before > 0 {
			fmt.Fprintln(out, "No earlier decisions available.")
		} else {
			fmt.Fprintln(out, "No decision history. Search and selection details are unavailable.")
		}
	}
	if r.Gaps > 0 {
		fmt.Fprintf(out, "%d incomplete records for this season may include this episode.\n", r.Gaps)
	}
	for i, entry := range r.Rounds {
		fmt.Fprintf(out, "Round #%d · %s · %s\n", entry.RoundID, formatUnix(entry.At), whyOutcome(entry.Outcome, entry.Reason))
		if i == 0 && r.LastSearch != nil && r.LastSearch.RoundID != entry.RoundID {
			s := r.LastSearch
			fmt.Fprintf(out, "  Last search #%d · %s · %s, queries=%d candidates=%d",
				s.RoundID, formatUnix(s.At), whyOutcome(s.Outcome, s.Reason), s.QueryCount, s.CandidateCount)
			if s.Partial {
				fmt.Fprint(out, " (incomplete)")
			}
			fmt.Fprintln(out)
		}
		printWhyEntry(out, r.Episode, entry)
	}
	if r.NextBefore != 0 {
		fmt.Fprintf(out, "Use --before %d for earlier rounds.\n", r.NextBefore)
	}
	if len(r.Jobs) == 0 {
		fmt.Fprintln(out, "No download jobs for this episode.")
	}
	for _, j := range r.Jobs {
		fmt.Fprintf(out, "Job #%d · %s · %s · target %s", j.ID, whyText(j.State), whyText(j.Authorization), j.TargetQuality)
		if j.WaitReason != "" {
			fmt.Fprintf(out, ", waiting: %s", whyText(j.WaitReason))
		}
		if j.ErrorClass != "" && j.ErrorClass != j.WaitReason {
			fmt.Fprintf(out, ", error: %s", whyText(j.ErrorClass))
		}
		if j.NextAttemptAt != nil {
			fmt.Fprintf(out, ", next retry %s", formatUnix(*j.NextAttemptAt))
		}
		fmt.Fprintln(out)
		for _, a := range j.Attempts {
			fmt.Fprintf(out, "  Attempt #%d", a.ID)
			if a.SelectionState != "" {
				fmt.Fprintf(out, " · shared torrent last seen %s", whyText(a.SelectionState))
			} else {
				fmt.Fprintf(out, " · %s", whyText(a.SubmissionState))
			}
			if a.FileState != "" {
				fmt.Fprintf(out, " · episode %s%s", whyText(a.FileState), whyReason(a.FileError))
			}
			if a.FileIndex != nil {
				fmt.Fprintf(out, " · file %d", *a.FileIndex)
			}
			if a.MeasuredQuality != "" {
				fmt.Fprintf(out, " · measured %s", whyText(a.MeasuredQuality))
			}
			fmt.Fprintln(out, whyReason(a.FailureClass))
		}
		for _, ingest := range j.Ingests {
			fmt.Fprintf(out, "  Import #%d · attempt #%d · %s\n", ingest.ID, ingest.AttemptID, whyText(ingest.State))
		}
		if j.AttemptsOmitted+j.IngestsOmitted > 0 {
			fmt.Fprintf(out, "  Omitted %d attempts and %d imports.\n", j.AttemptsOmitted, j.IngestsOmitted)
		}
	}
	if r.JobsOmitted > 0 {
		fmt.Fprintf(out, "Omitted %d jobs.\n", r.JobsOmitted)
	}
	if r.JobsRedacted {
		fmt.Fprintln(out, "Unsafe job details hidden.")
	}
}

func printWhyEntry(out io.Writer, episode int, e decision.Entry) {
	if e.AirDate != "" {
		fmt.Fprintf(out, "  Broadcast date %s\n", e.AirDate)
	}
	if e.DateReason != "" {
		fmt.Fprintf(out, "  Broadcast date unavailable (%s)\n", whyText(e.DateReason))
	}
	if e.JobID != 0 {
		fmt.Fprintf(out, "  Linked job #%d\n", e.JobID)
	}
	if e.Authorization != "" || e.TargetQuality != "" || e.LocalQuality != "" || e.QualityUpgrade != "" {
		fmt.Fprintf(out, "  Authorization %s, target %s, local %s, upgrade %s\n",
			whyText(e.Authorization), whyText(e.TargetQuality), whyText(e.LocalQuality), whyText(e.QualityUpgrade))
	}
	if e.IntentID != nil && e.IntentRevision != nil {
		fmt.Fprintf(out, "  Linked save plan #%d · version at the time %d\n", *e.IntentID, *e.IntentRevision)
	}
	if e.MinQuality != "" {
		fmt.Fprintf(out, "  Minimum quality %s\n", whyText(e.MinQuality))
	}
	for _, status := range e.Sources {
		fmt.Fprintf(out, "  Indexer %s #%d · %s · %s%s", status.Instance, status.IndexerID, status.Stage, status.Status, whyReason(status.Reason))
		if status.Aggregate {
			fmt.Fprint(out, " (aggregate)")
		}
		if status.RetryAt > 0 {
			fmt.Fprintf(out, " · retry %s", formatUnix(status.RetryAt))
		}
		fmt.Fprintln(out)
	}
	if e.DetailExpired {
		fmt.Fprintln(out, "  Details expired or unavailable. Decision and counts retained.")
	} else if e.Partial {
		fmt.Fprintln(out, "  Incomplete search or decision record.")
	}
	if e.Truncated {
		fmt.Fprint(out, "  Details truncated")
		if e.QueriesOmitted+e.CandidatesOmitted+e.EpisodesOmitted+e.CoverageOmitted > 0 {
			fmt.Fprintf(out, ", omitted %d queries, %d candidates, %d episodes and %d coverage or assignment records", e.QueriesOmitted, e.CandidatesOmitted, e.EpisodesOmitted, e.CoverageOmitted)
		}
		fmt.Fprintln(out, ".")
	}
	if e.Redacted {
		fmt.Fprintln(out, "  Unsafe details hidden.")
	}
	for _, q := range e.Queries {
		fmt.Fprintf(out, "  Search %q · source %q · %s", q.Text, q.Source, whyText(q.Status))
		if q.Returned != nil {
			fmt.Fprintf(out, ", results=%d", *q.Returned)
		}
		fmt.Fprintln(out)
	}
	for _, c := range e.Candidates {
		choice := "not selected"
		if slices.Contains(c.Selected, episode) {
			choice = "selected for this episode"
		}
		fmt.Fprintf(out, "  Candidate %s %q · %s%s", c.ID, c.Title, choice, whyReason(c.Reason))
		if c.Indexer != "" {
			fmt.Fprintf(out, ", source %q", c.Indexer)
		}
		if c.Confirmed == nil {
			fmt.Fprint(out, ", coverage unknown")
		} else {
			fmt.Fprintf(out, ", verified episodes %v", c.Confirmed)
		}
		if len(c.Selected) > 0 {
			fmt.Fprintf(out, ", assigned episodes %v", c.Selected)
		}
		fmt.Fprintf(out, ", %s, %d bytes, seeders=%d\n", whyText(c.Quality), c.Size, c.Seeders)
	}
}

func whyOutcome(outcome, reason string) string {
	if reason == "no_candidate" && (outcome == "no_eligible" || outcome == "no_results" || outcome == "incomplete") {
		return whyText(outcome)
	}
	return whyText(outcome) + whyReason(reason)
}

func whyReason(code string) string {
	if code == "" {
		return ""
	}
	return " · " + whyText(code)
}

func whyText(code string) string {
	if text, ok := downloadWhyText[code]; ok {
		return text
	}
	return code
}

var downloadWhyText = map[string]string{
	"title": "entire title", "season": "this season", "episode": "this episode", "active": "enabled", "paused": "paused",
	"staged": "selection pending", "adjusting": "paused for file selection", "starting": "start pending", "running": "started", "stopping": "stop pending", "stopped": "stopped",
	"rejected": "rejected", "verified": "verified", "planned": "previously assigned", "registered": "registered", "retired": "previous version retired", "withdrawn": "request canceled",
	"selection_pending": "file selection unconfirmed, download may still be running", "selection_unconfirmed": "selection or start/stop status unconfirmed", "manual_pause": "downloader paused, resume manually",
	"selection_changed": "files or priorities changed", "authorization_changed": "authorization changed before start", "torrent_missing": "job missing from downloader",
	"upgrade_path_conflict": "upgrade path conflicts with original file", "local_missing": "no local video to upgrade", "episode_unregistered": "episode not registered",
	"check_downloader":       "Check the original job and file selection in the downloader.",
	"check_environment":      "Check disk space, mount paths and media verification tools.",
	"scheduled_retry":        "The next round after the retry time will resume this job.",
	"run_executor":           "The executor can continue this job.",
	"review_failure":         "Check the failure before retrying.",
	"check_registration":     "Check that the episode is registered.",
	"review_withdrawal":      "Review and undo the withdrawal before downloading.",
	"review_exclusion":       "Review and remove the exclusion before downloading.",
	"review_plan":            "Check the save plan, routing and download settings.",
	"await_plan":             "No exclusion or withdrawal. Waiting for the next save plan round.",
	"explicit_authorization": "Request a download or enable continuous saving.",
	"no_action":              "No action needed.",
	"":                       "not recorded", "unknown": "unknown", "not_searched": "no search this round", "no_results": "search returned no results",
	"incomplete": "incomplete search record", "no_eligible": "no candidates passed the filters", "selected": "candidate selected", "waiting": "waiting", "failed": "failed",
	"intent": "continuous save", "active_save": "continuous save", "manual": "manual", "none": "none", "auto": "automatic",
	"ok": "succeeded", "success": "succeeded", "timeout": "timed out", "search_failed": "search failed", "no_candidate": "no candidates passed the filters",
	"requested": "requested", "searching": "searching", "queued": "queued", "downloading": "downloading", "verifying": "verifying",
	"ingesting": "importing", "completed": "completed", "canceled": "canceled", "pending": "submission pending", "submitted": "submitted",
	"confirmed": "confirmed", "prepared": "ready to import", "published": "published", "committed": "imported",
	"rolling_back": "rolling back", "rolled_back": "rolled back", "file_not_ready": "downloaded, waiting to move files", "verifier_unavailable": "ffmpeg or ffprobe unavailable", "verification": "media verification failed", "invalid_media": "missing media streams or corrupt file", "capacity": "insufficient disk space",
	"capacity_candidate": "candidate needs more space", "stall": "download stalled", "authorization": "authorization check failed",
	"no_save_authorization": "download not authorized", "intent_not_active_on": "continuous saving disabled", "route_permission": "rules disallow automatic downloads",
	"withdrawal": "withdrawn", "exclusion": "excluded", "episode_unaired_or_unknown": "unaired or air date unknown",
	"episode_unaired": "episode has not aired", "episode_dates_missing": "broadcast date not known",
	"episode_conflict": "multiple active jobs for this episode", "review_conflict": "Cancel duplicate jobs. The remaining job will retry next round.",
	"active_job": "active job exists", "local_present": "local video exists", "repair_grace": "repair cooldown active",
	"repair_disabled": "automatic repair disabled", "upgrade_requires_authorization": "upgrade requires separate authorization",
	"below_min_quality": "below minimum quality", "below_target_quality": "below target quality", "missing_size": "size unknown",
	"size_over_cap": "size limit exceeded", "seeders_below_floor": "too few seeders", "wrong_media_type": "media type mismatch",
	"wrong_title": "title mismatch", "wrong_year": "year mismatch", "wrong_coordinates": "season or episode mismatch", "missing_title": "missing title",
	"unsafe_title":       "name too long or contains a link, credentials or control characters",
	"not_single_episode": "not a single episode", "hash_unknown": "unverified resource ID", "episode_absent_from_manifest": "episode missing from file list",
	"file_selection_unavailable": "cannot verify selective download", "covered_by_other_candidate": "episode assigned to another candidate",
	"eligible_not_selected": "eligible but not selected", "manifest_unavailable": "file list unavailable",
	"sample_or_extra": "sample or extra", "season_mismatch": "season mismatch", "missing_season": "missing season",
	"ambiguous_numbering": "ambiguous episode", "duplicate_episode": "multiple files for one episode",
	"multi_episode_file": "multiple episodes in one file", "split_episode": "episode split across files",
	"search_budget": "verification limit reached for this round", "duplicate_resource": "duplicate of a checked resource", "verification_failed": "previously failed verification",
	"invalid_manifest": "invalid file list", "hash_mismatch": "resource ID mismatch", "external_conflict": "downloader job differs from local record",
	"local_changed": "existing file changed", "local_conflict": "conflicting local records", "local_quality_unknown": "local quality unknown",
	"local_unmanaged": "unmanaged local video", "target_met": "target quality reached", "target_quality_unknown": "target quality unknown",
	"quality_unspecified": "quality unspecified", "intent_changed": "save plan changed", "inspect_failed": "download status check failed",
}
