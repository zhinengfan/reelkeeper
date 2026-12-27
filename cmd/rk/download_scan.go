package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
)

type savedFileScan struct {
	client *fntv.Client
	guid   string
	mu     sync.Mutex
	next   time.Time
}

func scanAfterSave(dir string, doc *config.Sources) download.ScanNotifier {
	if !doc.FNTv.ScanOnIngest {
		return nil
	}
	scan := &savedFileScan{guid: doc.FNTv.TVLibraryGUID}
	base := fntv.BaseFromEnv()
	if base == "" {
		base = strings.TrimSpace(doc.FNTv.Base)
	}
	if base != "" && config.ValidServiceID(scan.guid) {
		opts, err := fntvSettings(dir, doc, base)
		if err == nil && opts.Token != "" && opts.Signing != nil && opts.Signing.Salt != "" && opts.Signing.APIKey != "" {
			scan.client = fntv.New(opts)
		}
	}
	return scan
}

func (s *savedFileScan) Notify(ctx context.Context, _ string) error {
	if s.client == nil {
		return errors.New("scan requires a configured library and credentials")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Now().Before(s.next) {
		return errors.New("library scan is cooling down")
	}
	if err := s.client.ScanLibrary(ctx, s.guid); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.next = time.Now().Add(time.Minute)
		return errors.New("library scan failed")
	}
	return nil
}
