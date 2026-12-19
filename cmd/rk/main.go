package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/queue"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

type usageError struct{ error }

func (e usageError) Unwrap() error { return e.error }

func invalidArgument(format string, args ...any) error {
	return usageError{fmt.Errorf(format, args...)}
}

type reportedError struct{ error }

func (e reportedError) Unwrap() error { return e.error }

func usageFailure(err error) bool {
	var usage usageError
	var path *libraryfile.InvalidPathError
	var selector *store.TitleSelectorError
	return errors.As(err, &usage) || errors.As(err, &path) || errors.As(err, &selector) ||
		errors.Is(err, rules.ErrUnknownDocument) || errors.Is(err, rules.ErrBadBackup) ||
		errors.Is(err, queue.ErrUnknownKind) || errors.Is(err, queue.ErrUnknownAction) ||
		errors.Is(err, queue.ErrNoPruneFilter) || errors.Is(err, queue.ErrInvalidDuration)
}

func main() {
	err := execute()
	if err == nil {
		return
	}
	var reported *withdrawExit
	if errors.As(err, &reported) {
		os.Exit(reported.code)
	}
	var written reportedError
	if !errors.As(err, &written) {
		fmt.Fprintln(os.Stderr, "error:", err)
	}
	if usageFailure(err) {
		os.Exit(2)
	}
	os.Exit(1)
}
