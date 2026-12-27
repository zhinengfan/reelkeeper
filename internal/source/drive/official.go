package drive

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
)

var (
	ErrOfficialUnsupported = errors.New("pan: official tool or command unavailable, use directory handoff")
	ErrOfficialProfile     = errors.New("pan: a private account profile is required")
	ErrOfficialBusy        = errors.New("pan: account profile in use")
	ErrOfficialAuth        = errors.New("pan: authorize this account in settings")
	ErrOfficialConsent     = errors.New("pan: explicit confirmation required")
	ErrOfficialAccount     = errors.New("pan: cannot verify the bound account")
	ErrOfficialPrivateArgs = errors.New("pan: share arguments require isolated process visibility")
	ErrOfficialQuota       = errors.New("pan: insufficient cloud storage")
	ErrOfficialEvidence    = errors.New("pan: incomplete or conflicting file evidence")
	ErrOfficialPending     = errors.New("pan: verify the existing transfer with the original account")
	ErrOfficialCommand     = errors.New("pan: official tool did not return a valid result")
	ErrOfficialStage       = errors.New("pan: private staging file could not be verified")
)

type OfficialState string

const (
	NotSent   OfficialState = "not_sent"
	Unknown   OfficialState = "unknown"
	Confirmed OfficialState = "confirmed"
)

// OfficialConfig is deployment-owned. Executable is bdpan or node. Home is an
// existing private CLI profile per account. Destination is an absolute bdpan
// application path or an explicitly chosen Quark folder FID.
type OfficialConfig struct {
	Provider, InstanceID, AccountRef        string
	Executable, SkillDir, Home, Destination string
	// Both CLIs take the share URL in argv. Only enable this in an isolated
	// process namespace without untrusted observers or command logging.
	PrivateArgs bool
	Timeout     time.Duration
}

type Official struct {
	cfg                  OfficialConfig
	home                 *libraryfile.RootGuard
	session              string
	awaitingConfirmation atomic.Bool
}

type OfficialCapabilities struct {
	RuntimeVersion, SkillVersion string
	Connected, Authenticated     bool
	AccountRef                   string `json:"-" yaml:"-"`
	AccountMatched               bool
	QuotaKnown                   bool
	FreeBytes                    int64

	CanAuthorize, CanList             bool
	CanTransfer, CanInspect, CanFetch bool
	// Neither public CLI documents an independent transfer task query or
	// a resume record that identifies both the file and its version.
	CanQueryTask, CanResume bool
}

type OfficialAuth struct {
	Status  string
	authURL string
}

// AuthorizationURL is for the administrator's current authorization flow only.
func (a OfficialAuth) AuthorizationURL() string { return a.authURL }
func (a OfficialAuth) String() string           { return a.Status }
func (a OfficialAuth) GoString() string         { return a.Status }

type OfficialShare struct {
	URL, Password string `json:"-" yaml:"-"`
}

func (OfficialShare) String() string   { return "[private share]" }
func (OfficialShare) GoString() string { return "[private share]" }
func (*Official) String() string       { return "[official drive]" }
func (*Official) GoString() string     { return "[official drive]" }

// OfficialFile, OfficialTransfer and OfficialTarget belong in the attempt's
// private storage. They never contain a share URL, passcode or session token.
type OfficialFile struct {
	ID, Name, Directory, Version, Ref string
	Size, UpdatedAt                   int64
}

type OfficialTransfer struct {
	State                          OfficialState
	Selection, Destination, TaskID string
	// Complete records the provider's task status. InspectTransfer must
	// still match each object before it can be fetched.
	Complete bool
}

type OfficialTarget struct {
	SourceRef              string
	ID, Name, Version, Ref string
	Size                   int64
}

type OfficialFetch struct {
	State                OfficialState
	RelativePath, SHA256 string
	Size                 int64
}

func SupportsShareTransfer(provider string) bool {
	return provider == "baidu" || provider == "quark"
}

func NewOfficial(cfg OfficialConfig) (*Official, error) {
	if !SupportsShareTransfer(cfg.Provider) {
		return nil, ErrOfficialUnsupported
	}
	if strings.TrimSpace(cfg.InstanceID) == "" || !filepath.IsAbs(cfg.Executable) || !filepath.IsAbs(cfg.SkillDir) {
		return nil, ErrOfficialUnsupported
	}
	if strings.ContainsRune(cfg.Executable, filepath.ListSeparator) {
		return nil, ErrOfficialUnsupported
	}
	home, err := officialPrivateDir(cfg.Home, "drive_profile")
	if err != nil {
		return nil, ErrOfficialProfile
	}
	var nonce [3]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, ErrOfficialCommand
	}
	return &Official{cfg: cfg, home: home, session: fmt.Sprintf("%d-%x", time.Now().Unix(), nonce)}, nil
}

func officialPrivateDir(dir, area string) (*libraryfile.RootGuard, error) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || filepath.Clean(dir) != dir {
		return nil, ErrOfficialStage
	}
	rklog.WarnPermissions(area, info.Mode())
	guard, err := libraryfile.NewRootGuard(dir)
	if err != nil {
		return nil, ErrOfficialStage
	}
	return guard, nil
}

func officialRef(parts ...string) string {
	raw, _ := json.Marshal(parts)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (d *Official) binding() string {
	return officialRef(d.cfg.Provider, d.cfg.InstanceID, d.cfg.AccountRef, d.cfg.Destination)
}

var officialID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,255}$`)

func officialName(name string) bool {
	return name != "" && name != "." && name != ".." && name != ".complete" && len(name) <= 255 &&
		!strings.ContainsAny(name, "/\\") && strings.IndexFunc(name, unicode.IsControl) < 0
}

func shareHost(provider string) string {
	if provider == "baidu" {
		return "pan.baidu.com"
	}
	if provider == "quark" {
		return "pan.quark.cn"
	}
	return ""
}

func (s OfficialShare) link(provider string) (string, error) {
	u, err := url.Parse(s.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || !strings.EqualFold(u.Host, shareHost(provider)) || u.RawPath != "" || u.User != nil || u.Fragment != "" ||
		!strings.HasPrefix(u.Path, "/s/") || !officialID.MatchString(strings.TrimPrefix(u.Path, "/s/")) {
		return "", ErrOfficialEvidence
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query) > 0 && (len(query) != 1 || len(query["pwd"]) != 1 || !officialID.MatchString(query.Get("pwd"))) {
		return "", ErrOfficialEvidence
	}
	if s.Password != "" {
		if !officialID.MatchString(s.Password) || query.Has("pwd") && query.Get("pwd") != s.Password {
			return "", ErrOfficialEvidence
		}
		query.Set("pwd", s.Password)
	}
	u.RawQuery = query.Encode()
	return u.String(), nil
}

// Manifest lists files only. A malformed or incomplete page invalidates the
// entire result, including files from earlier pages.
func (d *Official) Manifest(ctx context.Context, share OfficialShare) ([]OfficialFile, error) {
	link, err := share.link(d.cfg.Provider)
	if err != nil {
		return nil, err
	}
	unlock, err := d.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return d.manifest(ctx, link)
}

func (d *Official) manifest(ctx context.Context, link string) ([]OfficialFile, error) {
	if !d.cfg.PrivateArgs {
		return nil, ErrOfficialPrivateArgs
	}
	if err := d.requireAccount(ctx); err != nil {
		return nil, err
	}
	var files []OfficialFile
	var err error
	if d.cfg.Provider == "baidu" {
		files, err = d.baiduManifest(ctx, link)
	} else {
		files, err = d.quarkManifest(ctx, link)
	}
	if err != nil {
		return nil, err
	}
	binding := d.binding()
	for i := range files {
		f := &files[i]
		f.Ref = officialRef(binding, link, f.identity())
	}
	return files, nil
}

// SelectionRef binds the exact files and destination shown for approval.
// The caller stores the approved value with the grant, before sending.
func (d *Official) SelectionRef(selected []OfficialFile) string {
	refs := make([]string, len(selected))
	for i, f := range selected {
		refs[i] = officialRef(f.Ref, f.identity())
	}
	slices.Sort(refs)
	return officialRef(d.binding(), strings.Join(refs, ","))
}

func selectedFiles(files, selected []OfficialFile) (string, int64, error) {
	byID := make(map[string]OfficialFile, len(files))
	for _, f := range files {
		byID[f.ID] = f
	}
	var ids []string
	var total int64
	names := make(map[string]bool)
	for _, f := range selected {
		if fresh, ok := byID[f.ID]; !ok || fresh != f || names[f.Name] || f.Size <= 0 ||
			f.Version == "" || f.Size > math.MaxInt64-total {
			return "", 0, ErrOfficialEvidence
		}
		ids = append(ids, f.ID)
		names[f.Name] = true
		total += f.Size
		delete(byID, f.ID)
	}
	return strings.Join(ids, ","), total, nil
}

// Transfer is a single send. Call only after reserving the entire selection and
// persisting the send marker. A failed child after Start is never safe to retry.
func (d *Official) Transfer(ctx context.Context, share OfficialShare, selected []OfficialFile, approvedRef string) (OfficialTransfer, error) {
	r := OfficialTransfer{State: NotSent, Selection: d.SelectionRef(selected)}
	if len(selected) == 0 || approvedRef != r.Selection {
		return r, ErrOfficialConsent
	}
	link, err := share.link(d.cfg.Provider)
	if err != nil || !d.validDestination() {
		return r, ErrOfficialEvidence
	}
	r.Destination = d.cfg.Destination
	unlock, err := d.acquire(ctx)
	if err != nil {
		return r, err
	}
	defer unlock()
	files, err := d.manifest(ctx, link)
	if err != nil {
		return r, err
	}
	ids, size, err := selectedFiles(files, selected)
	if err != nil {
		return r, err
	}
	existing, err := d.destinationFiles(ctx)
	if err != nil {
		return r, err
	}
	for _, f := range selected {
		if _, exists := existing[f.Name]; exists {
			return r, ErrOfficialEvidence
		}
	}
	if d.cfg.Provider == "baidu" {
		return d.baiduTransfer(ctx, r, link, ids, size)
	}
	return d.quarkTransfer(ctx, r, link, ids)
}

func ValidDestination(provider, folder string) bool {
	if provider == "baidu" {
		return baiduDirectory(folder)
	}
	return provider == "quark" && officialID.MatchString(folder)
}
func (d *Official) validDestination() bool {
	return ValidDestination(d.cfg.Provider, d.cfg.Destination)
}

func (d *Official) destinationFiles(ctx context.Context) (map[string]OfficialFile, error) {
	if !d.validDestination() {
		return nil, ErrOfficialEvidence
	}
	var files map[string]OfficialFile
	var err error
	if d.cfg.Provider == "baidu" {
		files, err = d.baiduFiles(ctx)
	} else {
		files, err = d.quarkFiles(ctx)
	}
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool, len(files))
	for _, f := range files {
		if ids[f.ID] {
			return nil, ErrOfficialEvidence
		}
		ids[f.ID] = true
	}
	return files, nil
}

func (d *Official) targetRef(t OfficialTarget) string {
	return officialRef(d.binding(), t.SourceRef, t.ID, t.Name, fmt.Sprint(t.Size), t.Version)
}

// InspectTransfer never submits a command to save files. A matching name and
// size cannot establish ownership. The original ID or a provider content hash
// must match, or the operator must reconcile the result outside this driver.
func (d *Official) InspectTransfer(ctx context.Context, selected []OfficialFile, r OfficialTransfer) ([]OfficialTarget, error) {
	if len(selected) == 0 || r.State == NotSent || r.Selection != d.SelectionRef(selected) ||
		r.Destination != "" && r.Destination != d.cfg.Destination {
		return nil, ErrOfficialEvidence
	}
	unlock, err := d.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := d.requireAccount(ctx); err != nil {
		return nil, err
	}
	files, err := d.destinationFiles(ctx)
	if err != nil {
		return nil, err
	}
	if r.State != Confirmed || !officialID.MatchString(r.TaskID) || d.cfg.Provider == "quark" && !r.Complete {
		return nil, ErrOfficialPending
	}
	var targets []OfficialTarget
	for _, src := range selected {
		f, ok := files[src.Name]
		if !ok || !src.matchesCopy(f) {
			return nil, ErrOfficialPending
		}
		t := OfficialTarget{SourceRef: src.Ref, ID: f.ID, Name: f.Name, Size: f.Size, Version: f.Version}
		t.Ref = d.targetRef(t)
		targets = append(targets, t)
	}
	return targets, nil
}
