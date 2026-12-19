package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type withdrawMode string

const (
	withdrawPreview withdrawMode = "preview"
	withdrawCheck   withdrawMode = "plan"
	withdrawApply   withdrawMode = "apply"
	withdrawList    withdrawMode = "list"
)

func (mode withdrawMode) MarshalJSON() ([]byte, error) {
	if mode == "" {
		return []byte("null"), nil
	}
	return json.Marshal(string(mode))
}

type withdrawOutcome string

const (
	notRun    withdrawOutcome = "not_run"
	planned   withdrawOutcome = "planned"
	succeeded withdrawOutcome = "succeeded"
	unchanged withdrawOutcome = "unchanged"
	failed    withdrawOutcome = "failed"
	protected withdrawOutcome = "protected"
)

type withdrawHeader struct {
	Contract string          `json:"contract"`
	Command  string          `json:"command"`
	Mode     withdrawMode    `json:"mode"`
	Status   string          `json:"status"`
	Errors   []withdrawError `json:"errors"`
}

type withdrawError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	Retryable  bool   `json:"retryable"`
	Position   int    `json:"position,omitempty"`
	Signal     string `json:"signal,omitempty"`
	NextAction string `json:"next_action,omitempty"`
}

type withdrawRun struct {
	withdrawHeader
	Summary withdrawSummary  `json:"summary"`
	Results []withdrawResult `json:"results"`

	markers  []withdrawalView
	warnings []string
}

type withdrawSummary struct {
	Requested int  `json:"requested"`
	Succeeded *int `json:"succeeded,omitempty"`
	Planned   *int `json:"planned,omitempty"`
	Unchanged int  `json:"unchanged"`
	Failed    int  `json:"failed"`
	NotRun    int  `json:"not_run"`
	*WithdrawalTotals
}

type WithdrawalTotals struct {
	PlannedItems int   `json:"planned_items"`
	PlannedBytes int64 `json:"planned_bytes"`
	Deleted      int   `json:"deleted"`
	Bytes        int64 `json:"bytes"`
	Unregistered int   `json:"unregistered_deleted"`
	RowsRemoved  int   `json:"rows_removed"`
	DirRemoved   int   `json:"directories_removed"`
	Protected    int   `json:"protected"`
	FailedItems  int   `json:"failed_items"`
}

type withdrawResult struct {
	TMDBID     *int64          `json:"tmdb_id"`
	Title      string          `json:"title,omitempty"`
	MediaType  string          `json:"media_type,omitempty"`
	Scope      string          `json:"scope"`
	Season     int             `json:"season,omitempty"`
	Episode    int             `json:"episode,omitempty"`
	Outcome    withdrawOutcome `json:"outcome"`
	ReasonCode string          `json:"reason_code"`
	Changed    bool            `json:"changed"`
	Retryable  bool            `json:"retryable"`
	Message    string          `json:"message,omitempty"`
	NextAction string          `json:"next_action,omitempty"`
	Items      []withdrawItem  `json:"items"`
	*WithdrawalTotals
	Remaining   *[]withdrawalView `json:"remaining,omitempty"`
	WouldRemain *[]withdrawalView `json:"would_remain,omitempty"`
}

// Plan content is private. Only describe an approved operation and its effects.
type withdrawItem struct {
	ItemID      string          `json:"item_id"`
	Action      string          `json:"action"`
	Outcome     withdrawOutcome `json:"outcome"`
	ReasonCode  string          `json:"reason_code"`
	ArtifactID  int64           `json:"artifact_id,omitempty"`
	Season      int             `json:"season,omitempty"`
	Episode     int             `json:"episode,omitempty"`
	Path        string          `json:"path"`
	Bytes       int64           `json:"bytes,omitempty"`
	Reason      string          `json:"reason,omitempty"`
	Message     string          `json:"message,omitempty"`
	FileDeleted bool            `json:"file_deleted,omitempty"`
	RowRemoved  bool            `json:"row_removed,omitempty"`
}

type withdrawalView struct {
	TMDBID    int64  `json:"tmdb_id"`
	MediaType string `json:"media_type"`
	Scope     string `json:"scope"`
	Season    int    `json:"season,omitempty"`
	Episode   int    `json:"episode,omitempty"`
	Label     string `json:"label"`
	Note      string `json:"note"`
	CreatedAt int64  `json:"created_at"`
}

type withdrawalList struct {
	withdrawHeader
	Results []withdrawalView `json:"results"`
	Summary struct {
		Titles         int `json:"titles"`
		Markers        int `json:"markers"`
		TitleMarkers   int `json:"title_markers"`
		EpisodeMarkers int `json:"episode_markers"`
	} `json:"summary"`
}

type withdrawUsageError struct {
	code      string
	err       error
	positions []int
}

func (e *withdrawUsageError) Error() string { return e.err.Error() }
func (e *withdrawUsageError) Unwrap() error { return e.err }

// A target problem rejects the batch at preflight and stays local once execution starts.
type withdrawProblem struct {
	code string
	err  error
}

func (e *withdrawProblem) Error() string { return e.err.Error() }
func (e *withdrawProblem) Unwrap() error { return e.err }

func targetProblem(code, message string) *withdrawProblem {
	return &withdrawProblem{code, errors.New(message)}
}

func intentProblem(err error) error {
	switch {
	case errors.Is(err, store.ErrWithdrawalRestored):
		return &withdrawProblem{withdrawStatusIntentRestored, fmt.Errorf("Withdrawal marker already restored. Stopped target. Preview again: %w", err)}
	case errors.Is(err, store.ErrWithdrawalConflict):
		return &withdrawProblem{withdrawStatusIntentConflict, fmt.Errorf("Another marker covers this scope. Preview again: %w", err)}
	default:
		return err
	}
}

func (r *withdrawResult) setProblem(outcome withdrawOutcome, p *withdrawProblem) {
	r.Outcome, r.ReasonCode, r.Message = outcome, p.code, p.Error()
	switch p.code {
	case "title_not_found", "title_ambiguous", "media_type_mismatch", "invalid_scope", withdrawStatusDeleteFailed, withdrawStatusRemoveFailed, "marker_not_created":
	default:
		r.NextAction = "repreview"
	}
}

func (t *WithdrawalTotals) count(item withdrawItem) {
	switch item.Action {
	case withdrawActionDeleteFile:
		t.PlannedBytes += item.Bytes
		t.PlannedItems++
	case withdrawActionRemoveRegistration:
		t.PlannedItems++
	}
	if item.FileDeleted {
		t.Deleted++
		t.Bytes += item.Bytes
		if item.ArtifactID == 0 {
			t.Unregistered++
		}
	}
	if item.RowRemoved {
		t.RowsRemoved++
	}
	if item.ReasonCode == withdrawStatusDirRemoved {
		t.DirRemoved++
	}
	switch item.Outcome {
	case protected:
		t.Protected++
	case failed:
		t.FailedItems++
	}
}

func (run *withdrawRun) summarize(rejected, busy bool) (completed int, changed bool) {
	s := &run.Summary
	s.Requested = len(run.Results)
	if run.Mode == withdrawPreview || run.Mode == withdrawCheck {
		s.Planned = new(int)
	} else {
		s.Succeeded = new(int)
	}
	if run.Command == "withdraw" && s.Requested > 0 {
		s.WithdrawalTotals = &WithdrawalTotals{}
	}
	for i := range run.Results {
		r := &run.Results[i]
		if r.Outcome == notRun && r.ReasonCode == "" {
			r.ReasonCode, r.Retryable = "batch_stopped", busy
			if rejected {
				r.ReasonCode = "batch_rejected"
			}
		}
		for j := range r.Items {
			item := &r.Items[j]
			if item.Outcome == notRun && item.ReasonCode == "" {
				item.ReasonCode = "batch_stopped"
				if rejected {
					item.ReasonCode = "batch_rejected"
				}
			}
			r.count(*item)
			s.count(*item)
			if item.Outcome == failed && r.FailedItems == 1 && item.ReasonCode != "batch_stopped" {
				r.setProblem(failed, targetProblem(item.ReasonCode, item.Message))
			}
		}
		if r.WithdrawalTotals != nil {
			r.Changed = r.Changed || r.Deleted > 0 || r.RowsRemoved > 0 || r.DirRemoved > 0
			if r.Outcome == succeeded && !r.Changed {
				r.Outcome, r.ReasonCode = unchanged, withdrawStatusAlreadyMarked
			}
		}
		changed = changed || r.Changed
		switch r.Outcome {
		case planned:
			*s.Planned++
			completed++
		case succeeded:
			*s.Succeeded++
			completed++
		case unchanged:
			s.Unchanged++
			completed++
		case failed:
			s.Failed++
		case notRun:
			s.NotRun++
		}
	}
	return completed, changed
}

// withdrawExit indicates that this command already wrote its only report.
type withdrawExit struct {
	code int
	err  error
}

func (e *withdrawExit) Error() string { return e.err.Error() }
func (e *withdrawExit) Unwrap() error { return e.err }

func (run *withdrawRun) classify(err error) (rejected bool) {
	var usage *withdrawUsageError
	var argument usageError
	var problem *withdrawProblem
	switch {
	case err == nil:
		return false
	case errors.As(err, &argument):
		run.Errors = append(run.Errors, withdrawError{Code: "invalid_argument", Message: err.Error()})
		return true
	case errors.As(err, &usage):
		if len(usage.positions) == 0 {
			detail := withdrawError{Code: usage.code, Message: usage.Error()}
			if usage.code == withdrawStatusRootChange {
				detail.NextAction = "repreview"
			}
			run.Errors = append(run.Errors, detail)
		}
		for _, pos := range usage.positions {
			run.Errors = append(run.Errors, withdrawError{Code: usage.code, Message: fmt.Sprintf("--tmdb-ids item %d must be a positive decimal integer", pos), Position: pos})
		}
		return true
	case errors.As(err, &problem):
		// The affected target already carries the reason.
		return true
	case errors.Is(err, libraryfile.ErrFileExists):
		run.Errors = append(run.Errors, withdrawError{Code: "plan_exists", Message: "Plan path exists. Refusing to overwrite"})
		return true
	case errors.Is(err, rules.ErrLocked):
		run.Errors = append(run.Errors, withdrawError{Code: "busy", Message: "Data directory locked. Retry later", Retryable: true})
	case errors.Is(err, libraryfile.ErrRootChanged):
		run.Errors = append(run.Errors, withdrawError{Code: withdrawStatusRootChange, Message: err.Error(), NextAction: "repreview"})
	default:
		run.Errors = append(run.Errors, withdrawError{Code: "operation_failed", Message: err.Error()})
	}
	return false
}

func (run *withdrawRun) finish(cmd *cobra.Command, jsonOutput bool, err error, sig os.Signal) error {
	run.Contract, run.Command = "rk.library.v1", cmd.Name()
	run.Errors = []withdrawError{}
	if run.Results == nil {
		run.Results = []withdrawResult{}
	}
	rejected := run.classify(err)
	completed, changed := run.summarize(rejected, errors.Is(err, rules.ErrLocked))
	exit := 0
	switch {
	case sig != nil:
		name := "SIGINT"
		exit = 130
		if sig == syscall.SIGTERM {
			name, exit = "SIGTERM", 143
		}
		run.Status = "partial"
		run.Errors = append(run.Errors, withdrawError{Code: "interrupted", Message: "Interrupted", Signal: name})
	case rejected:
		run.Status, exit = "rejected", 2
	case err != nil || run.Summary.Failed != 0:
		run.Status, exit = "failed", 1
		if completed > 0 || changed {
			run.Status = "partial"
		}
	case run.Mode == withdrawPreview || run.Mode == withdrawCheck:
		run.Status = "preview"
	case run.Mode == withdrawApply && !changed:
		run.Status = "unchanged"
	default:
		run.Status = "success"
	}
	libraryWarnings(cmd.ErrOrStderr(), "rk library "+run.Command, run.warnings)
	if writeErr := run.render(cmd.OutOrStdout(), cmd.ErrOrStderr(), jsonOutput); writeErr != nil {
		return writeErr
	}
	if exit == 0 {
		return nil
	}
	if err == nil {
		err = errors.New(run.Status)
	}
	return &withdrawExit{code: exit, err: err}
}

func (run *withdrawRun) render(out, diag io.Writer, jsonOutput bool) error {
	if run.Mode == withdrawList {
		list := withdrawalList{withdrawHeader: run.withdrawHeader, Results: run.markers}
		if list.Results == nil {
			list.Results = []withdrawalView{}
		}
		seen := make(map[int64]bool)
		for _, marker := range list.Results {
			seen[marker.TMDBID] = true
			if marker.Scope == registry.WithdrawalScopeTitle {
				list.Summary.TitleMarkers++
			} else {
				list.Summary.EpisodeMarkers++
			}
		}
		list.Summary.Titles, list.Summary.Markers = len(seen), len(list.Results)
		if jsonOutput {
			return encodeJSON(out, list)
		}
		printMarkers(out, "Active markers", list.Results)
		run.printErrors(diag)
		s := list.Summary
		_, err := fmt.Fprintf(out, "summary: status=%s titles=%d markers=%d title_markers=%d episode_markers=%d\n",
			run.Status, s.Titles, s.Markers, s.TitleMarkers, s.EpisodeMarkers)
		return err
	}
	if jsonOutput {
		return encodeJSON(out, run)
	}
	fmt.Fprintf(out, "library %s", run.Command)
	if run.Mode != "" {
		fmt.Fprintf(out, " mode=%s", run.Mode)
	}
	fmt.Fprintln(out)
	if run.Status == "preview" {
		if run.Command == "withdraw" {
			fmt.Fprintln(out, "Preview only. Apply deletes approved .strm files and removes stale records. MP4 files, favorites and progress are protected.")
		} else {
			fmt.Fprintln(out, "Preview only. Apply lifts selected markers and keeps history. No files are recreated or deleted.")
		}
	}
	for _, r := range run.Results {
		if r.TMDBID != nil {
			fmt.Fprintf(out, "tmdb=%d ", *r.TMDBID)
		}
		fmt.Fprintf(out, "title=%q scope=%s", r.Title, r.Scope)
		if r.Scope == registry.WithdrawalScopeEpisode {
			fmt.Fprintf(out, " S%02dE%02d", r.Season, r.Episode)
		}
		fmt.Fprintf(out, " %s", r.Outcome)
		if r.Outcome == failed {
			fmt.Fprintln(out)
			if r.WithdrawalTotals == nil || r.FailedItems == 0 {
				fmt.Fprintf(diag, "error: title=%q", r.Title)
				printWithdrawDetails(diag, r.ReasonCode, r.Message)
			}
		} else {
			printWithdrawDetails(out, r.ReasonCode, r.Message)
		}
		for _, item := range r.Items {
			fmt.Fprintf(out, "  %s %s %s", item.ItemID, item.Action, item.Outcome)
			if item.ArtifactID > 0 {
				fmt.Fprintf(out, " artifact=%d", item.ArtifactID)
			}
			if item.Season > 0 {
				fmt.Fprintf(out, " S%02dE%02d", item.Season, item.Episode)
			}
			fmt.Fprintf(out, " %s", item.Path)
			if item.Bytes > 0 {
				fmt.Fprintf(out, " (%d B)", item.Bytes)
			}
			if item.Outcome == failed {
				fmt.Fprintln(out)
				fmt.Fprintf(diag, "error: item=%s path=%q", item.ItemID, item.Path)
				printWithdrawDetails(diag, item.ReasonCode, item.Reason, item.Message)
			} else {
				printWithdrawDetails(out, item.ReasonCode, item.Reason, item.Message)
			}
		}
		if r.WouldRemain != nil {
			printMarkers(out, "Expected remaining markers", *r.WouldRemain)
		}
		if r.Remaining != nil {
			printMarkers(out, "Remaining markers", *r.Remaining)
		}
	}
	run.printErrors(diag)
	s := run.Summary
	fmt.Fprintf(out, "summary: status=%s requested=%d", run.Status, s.Requested)
	if s.Planned != nil {
		fmt.Fprintf(out, " planned=%d", *s.Planned)
	} else {
		fmt.Fprintf(out, " succeeded=%d", *s.Succeeded)
	}
	fmt.Fprintf(out, " unchanged=%d failed=%d not_run=%d", s.Unchanged, s.Failed, s.NotRun)
	if s.WithdrawalTotals != nil {
		fmt.Fprintf(out, " planned_items=%d planned_bytes=%d protected=%d", s.PlannedItems, s.PlannedBytes, s.Protected)
		if run.Mode == withdrawApply {
			fmt.Fprintf(out, " deleted=%d bytes=%d unregistered_deleted=%d rows_removed=%d directories_removed=%d failed_items=%d",
				s.Deleted, s.Bytes, s.Unregistered, s.RowsRemoved, s.DirRemoved, s.FailedItems)
		}
	}

	for _, e := range run.Errors {
		if e.Signal != "" {
			fmt.Fprintf(out, " interrupted=%s", e.Signal)
		}
	}
	_, err := fmt.Fprintln(out)
	return err
}

func printWithdrawDetails(out io.Writer, code string, details ...string) {
	if code != "" && code != "ok" {
		fmt.Fprintf(out, " %s", code)
	}
	for _, detail := range details {
		if detail != "" {
			fmt.Fprintf(out, " %s", detail)
		}
	}
	fmt.Fprintln(out)
}

func (run *withdrawRun) printErrors(w io.Writer) {
	for _, e := range run.Errors {
		fmt.Fprintf(w, "error: %s %s\n", e.Code, e.Message)
	}
}

func printMarkers(out io.Writer, label string, markers []withdrawalView) {
	if len(markers) == 0 {
		fmt.Fprintf(out, "  %s none\n", label)
	}
	for _, m := range markers {
		fmt.Fprintf(out, "  %s tmdb=%d %s %s scope=%s", label, m.TMDBID, m.MediaType, m.Label, m.Scope)
		if m.Scope == registry.WithdrawalScopeEpisode {
			fmt.Fprintf(out, " S%02dE%02d", m.Season, m.Episode)
		}
		fmt.Fprintf(out, " created=%s note=%q\n", time.Unix(m.CreatedAt, 0).Format(time.RFC3339), m.Note)
	}
}
