package drive

import (
	"bytes"
	"context"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
)

// A CLI failure can echo its whole argv, signed links or credentials. Keep
// stdout private, discard stderr, and expose only errors defined here.
type officialOutput struct {
	raw     []byte
	started bool
	err     error
}

type officialBuffer struct {
	buf          bytes.Buffer
	skipProgress bool
}

func (b *officialBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > 8<<20 {
		return 0, ErrOfficialCommand
	}
	n, err := b.buf.Write(p)
	// A long Quark read can emit more progress than the entire response
	// budget. Retain the final list and result, not the progress history.
	for b.skipProgress {
		i := bytes.IndexByte(b.buf.Bytes(), '\n')
		if i < 0 {
			break
		}
		if !quarkProgress(b.buf.Bytes()[:i]) {
			b.skipProgress = false
			break
		}
		b.buf.Next(i + 1)
	}
	return n, err
}

func (d *Official) toolPath() string {
	return filepath.Dir(d.cfg.Executable) + ":/usr/bin:/bin"
}

func (d *Official) run(ctx context.Context, exe, stage string, args ...string) officialOutput {
	timeout := d.cfg.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Minute
		if stage != "" {
			timeout = 12 * time.Hour
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return officialOutput{err: err}
	}
	if d.home.Check() != nil {
		return officialOutput{err: ErrOfficialProfile}
	}
	home := d.home.Real()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir = home
	cmd.Env = []string{
		"HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"PATH=" + d.toolPath(),
		"LANG=C.UTF-8",
	}
	if stage != "" {
		cmd.Dir = stage
		cmd.Env = append(cmd.Env, "OPENCLAW_RUNTIME_DIR="+stage, "TMPDIR="+stage)
	}
	cmd.WaitDelay = 2 * time.Second
	officialProcessGroup(cmd)
	output := officialBuffer{skipProgress: stage != "" && d.cfg.Provider == "quark"}
	cmd.Stdout = &output
	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return officialOutput{err: ctx.Err()}
		}
		return officialOutput{err: ErrOfficialUnsupported}
	}
	err := cmd.Wait()
	result := officialOutput{started: true, raw: output.buf.Bytes()}
	if ctx.Err() != nil {
		result.err = ctx.Err()
	} else if err != nil {
		result.err = ErrOfficialCommand
	}
	return result
}

func (d *Official) command(ctx context.Context, stage string, args ...string) officialOutput {
	if d.cfg.Provider == "quark" {
		args = append([]string{filepath.Join(d.cfg.SkillDir, "scripts", "quark-drive.cjs")}, args...)
	} else {
		args = append(args, "--json", "--no-check-update", "--agentname", "reelkeeper",
			"--auth-flow", "cli", "--skill-name", "baidu-drive", "--skill-version", baiduSkill)
	}
	// Scheduled and settings operations have no conversation text.
	args = append(args, "--session-id", d.session)
	return d.run(ctx, d.cfg.Executable, stage, args...)
}

func (d *Official) supports(ctx context.Context, command string, flags ...string) bool {
	args := append(strings.Fields(command), "--help")
	out := d.command(ctx, "", args...)
	if out.err != nil || len(out.raw) == 0 {
		return false
	}
	tokens := strings.FieldsFunc(string(out.raw), func(r rune) bool {
		return r != '-' && !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
	for _, flag := range append(strings.Fields(command), flags...) {
		if !slices.Contains(tokens, flag) {
			return false
		}
	}
	return true
}

var runtimeSemver = regexp.MustCompile(`(?i)^(?:bdpan(?: version)?[ :]+)?v?([0-9]+)\.([0-9]+)\.([0-9]+)(?:\s.*)?$`)
var quarkVersionLine = regexp.MustCompile(`(?m)^version:[ \t]+([0-9.]+)[ \t]*\r?$`)

func (d *Official) runtime(ctx context.Context) (OfficialCapabilities, error) {
	var c OfficialCapabilities
	args := []string{"--version"}
	metadata := "SKILL.md"
	if d.cfg.Provider == "baidu" {
		metadata = "VERSION"
		args = append(args, "--no-check-update")
	}
	f, err := os.Open(filepath.Join(d.cfg.SkillDir, metadata))
	if err != nil {
		return c, ErrOfficialUnsupported
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return c, ErrOfficialUnsupported
	}
	if d.cfg.Provider == "baidu" {
		if strings.TrimSpace(string(raw)) != baiduSkill || filepath.Base(d.cfg.Executable) != "bdpan" {
			return c, ErrOfficialUnsupported
		}
		c.SkillVersion = baiduSkill
	} else {
		if m := quarkVersionLine.FindSubmatch(raw); len(m) != 2 || string(m[1]) != quarkSkill {
			return c, ErrOfficialUnsupported
		}
		c.SkillVersion = quarkSkill
	}
	out := d.run(ctx, d.cfg.Executable, "", args...)
	if out.err != nil {
		return c, out.err
	}
	match := runtimeSemver.FindStringSubmatch(strings.TrimSpace(string(out.raw)))
	if match == nil {
		return c, ErrOfficialUnsupported
	}
	major, errMajor := strconv.Atoi(match[1])
	minor, errMinor := strconv.Atoi(match[2])
	if errMajor != nil || errMinor != nil || d.cfg.Provider == "baidu" && (major != 3 || minor < 9) ||
		d.cfg.Provider == "quark" && major < 16 {
		return c, ErrOfficialUnsupported
	}
	c.RuntimeVersion = strings.Join(match[1:], ".")
	return c, nil
}

// Serialize CLI credential refresh with authorization and file operations in
// this one account. Contention never blocks an unrelated profile.
func (d *Official) acquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.home.Check() != nil {
		return nil, ErrOfficialProfile
	}
	f, err := os.Open(d.home.Real())
	if err != nil {
		return nil, ErrOfficialProfile
	}
	info, err := f.Stat()
	if err != nil || !info.IsDir() {
		f.Close()
		return nil, ErrOfficialProfile
	}
	rklog.WarnPermissions("drive_profile", info.Mode())
	if err := lockOfficialProfile(f); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

func (d *Official) account(ctx context.Context) (string, error) {
	var id string
	var err error
	if d.cfg.Provider == "baidu" {
		id, err = d.baiduAccount(ctx)
	} else {
		id, err = d.quarkAccount(ctx)
	}
	if err != nil {
		return "", err
	}
	if id == "0" || !officialID.MatchString(id) {
		return "", ErrOfficialAccount
	}
	return officialRef(d.cfg.Provider, id), nil
}

func (d *Official) requireAccount(ctx context.Context) error {
	if _, err := d.runtime(ctx); err != nil {
		return err
	}
	return d.checkAccount(ctx)
}

func (d *Official) checkAccount(ctx context.Context) error {
	id, err := d.account(ctx)
	if err != nil {
		return err
	}
	if id != d.cfg.AccountRef {
		return ErrOfficialAccount
	}
	return nil
}

// Probe does not log in or submit any file operation. During setup, bind the
// observed AccountRef before enabling commands for this instance.
func (d *Official) Probe(ctx context.Context) (OfficialCapabilities, error) {
	unlock, err := d.acquire(ctx)
	if err != nil {
		return OfficialCapabilities{}, err
	}
	defer unlock()
	c, err := d.runtime(ctx)
	if err != nil {
		return c, err
	}
	c.CanAuthorize = d.canAuthorize(ctx)
	c.AccountRef, err = d.account(ctx)
	if err != nil {
		return c, err
	}
	c.Authenticated = true
	c.Connected = d.cfg.Provider == "quark"
	c.AccountMatched = c.AccountRef == d.cfg.AccountRef
	if !c.AccountMatched {
		if d.cfg.AccountRef == "" {
			return c, nil
		}
		return c, ErrOfficialAccount
	}
	_, inspectErr := d.destinationFiles(ctx)
	c.CanInspect = inspectErr == nil
	if d.cfg.Provider == "baidu" {
		c.CanList = d.cfg.PrivateArgs && d.canListBaidu(ctx)
		c.CanFetch = c.CanInspect && d.supports(ctx, "download", "--json")
		c.FreeBytes, err = d.baiduQuota(ctx)
		c.QuotaKnown = err == nil
		c.Connected = c.QuotaKnown || c.CanInspect
		c.CanTransfer = c.CanList && c.CanInspect && c.QuotaKnown && d.canSelectBaidu(ctx)
	} else {
		c.CanList = d.cfg.PrivateArgs && d.canListQuark(ctx)
		c.CanFetch = c.CanInspect && d.supports(ctx, "read-file", "--fid")
		c.CanTransfer = c.CanList && c.CanInspect && d.canSelectQuark(ctx)
	}
	if ctx.Err() != nil {
		return c, ctx.Err()
	}
	if inspectErr != nil {
		return c, inspectErr
	}
	if !d.cfg.PrivateArgs {
		return c, ErrOfficialPrivateArgs
	}
	return c, err
}

// Baidu's login.sh needs one of these interpreters to validate a successful login.
func baiduLoginRuntime(searchPath string) bool {
	if _, err := exec.LookPath("/bin/bash"); err != nil {
		return false
	}
	for _, dir := range filepath.SplitList(searchPath) {
		for _, name := range []string{"python3", "node"} {
			if _, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
				return true
			}
		}
	}
	return false
}

func (d *Official) canAuthorize(ctx context.Context) bool {
	if d.cfg.Provider == "quark" {
		return d.supports(ctx, "login")
	}
	info, err := os.Stat(filepath.Join(d.cfg.SkillDir, "scripts", "login.sh"))
	return err == nil && info.Mode().IsRegular() && baiduLoginRuntime(d.toolPath()) && d.supports(ctx, "login", "--auth-flow", "--auth-confirmed")
}

// Authorize runs only on administrator request. A Baidu confirmation is
// single-use and valid only on the driver that received the challenge.
func (d *Official) Authorize(ctx context.Context, confirmed bool) (OfficialAuth, error) {
	return d.authorize(ctx, confirmed, "")
}

// AuthorizeCode is a separate, explicit action for headless Quark logins.
func (d *Official) AuthorizeCode(ctx context.Context, code string) (OfficialAuth, error) {
	if d.cfg.Provider != "quark" || len(code) == 0 || len(code) > 2048 || strings.HasPrefix(code, "-") || strings.ContainsAny(code, " \r\n\t\x00") {
		return OfficialAuth{}, ErrOfficialConsent
	}
	if !d.cfg.PrivateArgs {
		return OfficialAuth{}, ErrOfficialPrivateArgs
	}
	return d.authorize(ctx, false, code)
}

func (d *Official) authorize(ctx context.Context, confirmed bool, code string) (OfficialAuth, error) {
	unlock, err := d.acquire(ctx)
	if err != nil {
		return OfficialAuth{}, err
	}
	defer unlock()
	if pending := d.awaitingConfirmation.Swap(false); confirmed && !pending {
		return OfficialAuth{}, ErrOfficialConsent
	}
	if _, err := d.runtime(ctx); err != nil {
		return OfficialAuth{}, err
	}
	if !d.canAuthorize(ctx) {
		return OfficialAuth{}, ErrOfficialUnsupported
	}
	if d.cfg.Provider == "baidu" {
		auth, err := d.baiduAuthorize(ctx, confirmed)
		d.awaitingConfirmation.Store(auth.Status == "confirmation_required")
		if auth.Status == "authorization_required" {
			u, parseErr := url.Parse(auth.authURL)
			if parseErr != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
				return OfficialAuth{}, ErrOfficialCommand
			}
		}
		if err != nil {
			return auth, err
		}
	} else if auth, err := d.quarkAuthorize(ctx, code); err != nil {
		return auth, err
	}
	id, err := d.account(ctx)
	if err != nil {
		return OfficialAuth{}, err
	}
	if d.cfg.AccountRef != "" && id != d.cfg.AccountRef {
		return OfficialAuth{}, ErrOfficialAccount
	}
	return OfficialAuth{Status: "authenticated"}, nil
}

func officialToolError(out officialOutput) error {
	if out.err != nil {
		return out.err
	}
	return ErrOfficialCommand
}
