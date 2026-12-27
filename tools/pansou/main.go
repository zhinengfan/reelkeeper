package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/source/pan/panwire"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, diagnostic(err))
		os.Exit(1)
	}
}

func diagnostic(err error) error {
	var path *os.PathError
	var link *os.LinkError
	switch {
	case errors.As(err, &path):
		return fmt.Errorf("%s: %w", path.Op, path.Err)
	case errors.As(err, &link):
		return fmt.Errorf("%s: %w", link.Op, link.Err)
	default:
		return err
	}
}

func run() error {
	var target target
	flag.StringVar(&target.goos, "os", runtime.GOOS, "target operating system")
	flag.StringVar(&target.arch, "arch", runtime.GOARCH, "target architecture")
	dest := flag.String("out", "", "absolute package directory")
	test := flag.Bool("test", false, "run only ReelKeeper's offline worker tests")
	fixture := flag.String("fixture", "", "write the native offline test executable in a separate directory")
	archive := flag.String("archive", "", "verified GitHub archive, or fetch the pinned commit")
	candidate := flag.Bool("inventory", false, "print candidate source rows, failing if review is needed")
	flag.Parse()
	if flag.NArg() != 0 || (*dest == "" && !*test && !*candidate && *fixture == "") {
		return fmt.Errorf("choose -inventory, -test, -out DIRECTORY or -fixture DIRECTORY")
	}
	if (*candidate || *fixture != "") && (*dest != "" || *test || (*fixture != "" && *candidate)) {
		return fmt.Errorf("run -inventory and -fixture separately")
	}
	if (target.goos != "linux" && target.goos != "darwin") || (target.arch != "amd64" && target.arch != "arm64") {
		return fmt.Errorf("unsupported search child target")
	}
	p, err := readPin()
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "rk-pansearch-build-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	input, err := p.open(ctx, *archive)
	if err != nil {
		return err
	}
	defer input.Close()
	if err := p.unpack(input, work); err != nil {
		return err
	}
	entries, err := discover(work)
	if err != nil {
		return err
	}
	version, rows := panwire.Catalog()
	var out io.Writer = io.Discard
	if *candidate {
		out = os.Stdout
	}
	if err := audit(p.commit, entries, version, rows, out); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "PanSou %s: %d sources reviewed, no differences\n", p.commit, len(entries))
	if *candidate {
		return nil
	}
	if err := prepare(work, entries); err != nil {
		return err
	}
	target.dir = work
	if *fixture != "" {
		return target.fixture(*fixture)
	}
	return target.build(*dest, *test)
}
