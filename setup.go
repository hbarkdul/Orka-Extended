package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// setupNeeded marks errors that `orkaee ee setup` can fix.
type setupNeeded struct{ msg string }

func (e *setupNeeded) Error() string { return e.msg }

// ---- terminal helpers --------------------------------------------------------

// ttyIn returns where interactive answers come from: stdin when it is a
// terminal, else /dev/tty (so `curl | bash` installs can still prompt).
// ORKAEE_PROMPT_STDIN=1 reads piped stdin (tests / scripted answers).
func ttyIn() (*os.File, bool) {
	if os.Getenv("ORKAEE_PROMPT_STDIN") != "" {
		return os.Stdin, true
	}
	if st, err := os.Stdin.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
		return os.Stdin, true
	}
	if f, err := os.Open("/dev/tty"); err == nil {
		return f, true
	}
	return nil, false
}

type prompter struct {
	in  *os.File
	r   *bufio.Reader
	out io.Writer
}

func newPrompter() (*prompter, bool) {
	f, ok := ttyIn()
	if !ok {
		return nil, false
	}
	return &prompter{in: f, r: bufio.NewReader(f), out: os.Stderr}, true
}

func (p *prompter) ask(label, def string) string {
	if def != "" {
		fmt.Fprintf(p.out, "%s [%s]: ", label, def)
	} else {
		fmt.Fprintf(p.out, "%s: ", label)
	}
	line, _ := p.r.ReadString('\n')
	line = strings.TrimSpace(line)
	return firstNonEmpty(line, def)
}

func (p *prompter) yesNo(label string, def bool) bool {
	d := "Y/n"
	if !def {
		d = "y/N"
	}
	fmt.Fprintf(p.out, "%s [%s]: ", label, d)
	line, _ := p.r.ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	case "n", "no":
		return false
	}
	return def
}

// secret reads a password without echo (stty), falling back to plain echo.
func (p *prompter) secret(label string) string {
	fmt.Fprintf(p.out, "%s: ", label)
	if os.Getenv("ORKAEE_PROMPT_STDIN") == "" {
		off := exec.Command("stty", "-echo")
		off.Stdin = p.in
		if off.Run() == nil {
			defer func() {
				on := exec.Command("stty", "echo")
				on.Stdin = p.in
				_ = on.Run()
				fmt.Fprintln(p.out)
			}()
		}
	}
	line, _ := p.r.ReadString('\n')
	return strings.TrimRight(line, "\r\n")
}

// ---- first-run offer ---------------------------------------------------------

func declinedMarker() string { return filepath.Join(cacheDir(), "setup-declined") }

// offerSetup is called when Harbor URL/credentials are missing. In a terminal it
// asks once whether to run the wizard (declining is remembered, so a user who
// only deploys cluster-local images is not nagged). Returns true if setup ran
// and succeeded, so the caller can retry.
var forcePrompt bool // set by commands that explicitly need Harbor (image list)

func offerSetup(cfg *Config, cause error) bool {
	if _, ok := cause.(*setupNeeded); !ok || os.Getenv("ORKAEE_NO_PROMPT") != "" {
		return false
	}
	p, ok := newPrompter()
	if !ok {
		return false
	}
	if _, err := os.Stat(declinedMarker()); err == nil && !forcePrompt {
		return false
	}
	fmt.Fprintf(p.out, "\norkaee: %s\n\n", firstLine(cause.Error()))
	if !p.yesNo("Set up Harbor access now?", true) {
		_ = os.MkdirAll(cacheDir(), 0o700)
		_ = os.WriteFile(declinedMarker(), []byte("declined\n"), 0o600)
		fmt.Fprintln(p.out, "OK. Run `orkaee ee setup` whenever you want to.")
		return false
	}
	return runSetup(cfg, setupOpts{p: p}) == nil
}

// ---- the wizard --------------------------------------------------------------

type setupOpts struct {
	p          *prompter // nil => fully flag-driven
	url        string
	user       string
	pass       string
	store      string // "", "keychain" or "config"
	registerIn string // "yes", "no" or "" (ask)
	ns         string
}

func cmdSetup(cfg *Config, args []string) int {
	var o setupOpts
	var stdinPass, noOrka, yes bool
	args, stdinPass = popBoolFlag(args, "--password-stdin")
	args, noOrka = popBoolFlag(args, "--no-orka")
	args, yes = popBoolFlag(args, "--yes", "-y")
	args, o.url, _ = popValueFlag(args, "--url")
	args, o.user, _ = popValueFlag(args, "--username")
	args, o.store, _ = popValueFlag(args, "--store")
	args, o.ns, _ = popValueFlag(args, "-n", "--namespace")
	if len(args) > 0 {
		fmt.Fprintln(os.Stderr, "usage: orkaee ee setup [--url URL] [--username U] [--password-stdin] [--store keychain|config] [--no-orka] [--yes] [-n NAMESPACE]")
		return 2
	}
	if stdinPass {
		b, _ := io.ReadAll(os.Stdin)
		o.pass = strings.TrimRight(string(b), "\r\n")
	}
	switch {
	case noOrka:
		o.registerIn = "no"
	case yes:
		o.registerIn = "yes"
	}
	if p, ok := newPrompter(); ok && !stdinPass {
		o.p = p
	}
	if o.p == nil && (o.url == "" || o.user == "" || o.pass == "") {
		fmt.Fprintln(os.Stderr, "orkaee: setup needs a terminal, or --url, --username and --password-stdin")
		return 1
	}
	if err := runSetup(cfg, o); err != nil {
		fmt.Fprintln(os.Stderr, "orkaee:", err)
		return 1
	}
	return 0
}

func runSetup(cfg *Config, o setupOpts) error {
	out := io.Writer(os.Stderr)
	say := func(f string, a ...any) { fmt.Fprintf(out, f+"\n", a...) }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if o.p != nil {
		say("\n  orkaee setup — cache your Harbor login\n  --------------------------------------")
	}

	// 1. which CLI?
	be, beErr := resolveBackend(cfg)
	if beErr != nil {
		say("  ! %s", firstLine(beErr.Error()))
		say("    (Harbor caching still works; the `regcred add` step will be skipped.)")
	} else {
		say("  Orka CLI: %s %s", be.Name, be.Version())
	}

	// 2. Harbor URL
	def := firstNonEmpty(o.url, os.Getenv("ORKAEE_HARBOR_URL"), cfg.Harbor.URL)
	if def == "" && beErr == nil {
		if servers, _ := regcredServers(ctx, cfg, o.ns); len(servers) == 1 {
			def = servers[0]
			say("  Found one registry already known to Orka: %s", def)
		}
	}
	base := def
	if o.p != nil && o.url == "" {
		base = o.p.ask("  Harbor URL (e.g. https://harbor.example.app)", def)
	}
	if base == "" {
		return fmt.Errorf("a Harbor URL is required")
	}
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	if u, err := url.Parse(base); err != nil || u.Host == "" {
		return fmt.Errorf("%q is not a valid URL", base)
	}
	base = strings.TrimRight(base, "/")
	host := hostOf(base)

	// 3. credentials, validated against Harbor (3 tries when interactive)
	user, pass := o.user, o.pass
	var h *Harbor
	for attempt := 1; ; attempt++ {
		if o.p != nil && (user == "" || pass == "" || attempt > 1) {
			if attempt == 1 {
				say("\n  Tip: use a Harbor robot account (robot$name) with pull access.")
			}
			user = o.p.ask("  Username", firstNonEmpty(user, os.Getenv("USER")))
			pass = o.p.secret("  Password / robot secret")
		}
		h = NewHarbor(base, user, pass, cfg.Harbor.Insecure)
		err := h.Ping(ctx)
		if err == nil {
			say("  ✓ Logged in to %s as %q", host, user)
			break
		}
		say("  ✗ %s", firstLine(err.Error()))
		if o.p == nil || attempt >= 3 {
			return fmt.Errorf("could not validate credentials for %s", host)
		}
		if !o.p.yesNo("  Try again?", true) {
			return fmt.Errorf("setup cancelled")
		}
	}

	// 4. store
	store := o.store
	if store == "" {
		store = "keychain"
		if !keychainAvailable() {
			store = "config"
		}
	}
	switch store {
	case "keychain":
		if err := saveKeychain(host, user, pass); err != nil {
			say("  ! Keychain save failed (%s); falling back to the config file", firstLine(err.Error()))
			store = "config"
		} else {
			cfg.Harbor.Username, cfg.Harbor.Password = "", ""
			say("  ✓ Saved to the macOS Keychain (service %q, account %q)", keychainService, host)
		}
	case "config":
	default:
		return fmt.Errorf("--store must be keychain or config")
	}
	if store == "config" {
		cfg.Harbor.Username, cfg.Harbor.Password = user, pass
		say("  ✓ Saved to %s (mode 0600)", configPath())
	}
	cfg.Harbor.URL = base
	if err := cfg.save(); err != nil {
		return err
	}
	_ = os.Remove(declinedMarker())

	// 5. optionally hand the same login to Orka so the cluster can pull images
	if beErr == nil {
		reg := o.registerIn
		if reg == "" && o.p != nil {
			say("\n  Orka itself also needs this login to pull private images onto nodes")
			say("  (this is `%s regcred add`; it needs Orka admin rights).", be.Name)
			if o.p.yesNo("  Add it to Orka now?", true) {
				reg = "yes"
			} else {
				reg = "no"
			}
		}
		if reg == "yes" {
			args := []string{"registrycredential", "add", base, "--username", user, "--password-stdin", "--replace"}
			if o.ns != "" {
				args = append(args, "-n", o.ns)
			}
			c := exec.Command(be.Path, args...)
			c.Stdin = strings.NewReader(pass)
			c.Stdout, c.Stderr = out, out
			if err := c.Run(); err != nil {
				say("  ! `%s regcred add` failed: %v", be.Name, err)
				say("    Ask an Orka admin to run it, or re-run `orkaee ee setup`.")
			} else {
				say("  ✓ Registry credential added to Orka")
			}
		}
	}

	// 6. prove it works end to end
	imgs, err := loadCatalogFrom(ctx, cfg, h)
	if err != nil {
		say("  ! Logged in, but listing images failed: %s", firstLine(err.Error()))
		return nil
	}
	say("  ✓ Found %d tagged images", len(imgs))
	say("\n  Try:  orkaee image list")
	if len(imgs) > 0 {
		say("        orkaee vm deploy -i %s", imgs[0].ShortName())
	}
	say("")
	return nil
}

// Ping validates credentials cheaply (one page of projects).
func (h *Harbor) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.Base+"/api/v2.0/projects?page=1&page_size=1", nil)
	if err != nil {
		return err
	}
	if h.User != "" {
		req.SetBasicAuth(h.User, h.Pass)
	}
	resp, err := h.Client.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach %s: %v", h.Base, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("Harbor rejected that username/password (401)")
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%s does not look like a Harbor server (404 on /api/v2.0/projects)", h.Base)
	case resp.StatusCode >= 300:
		return fmt.Errorf("Harbor answered %s", resp.Status)
	}
	return nil
}

func cmdLogout(cfg *Config) int {
	base := firstNonEmpty(os.Getenv("ORKAEE_HARBOR_URL"), cfg.Harbor.URL)
	if base == "" {
		fmt.Fprintln(os.Stderr, "orkaee: nothing cached (no Harbor URL configured)")
		return 0
	}
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	_ = deleteKeychain(hostOf(base))
	cfg.Harbor.Username, cfg.Harbor.Password = "", ""
	if save(cfg) != 0 {
		return 1
	}
	fmt.Fprintf(os.Stderr, "removed cached Harbor credentials for %s\n", hostOf(base))
	return 0
}
