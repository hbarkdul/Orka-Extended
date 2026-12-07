package main

import (
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// cmdAWS implements the `orkaee aws ...` command group:
//
//	aws config            wizard: region/account/repos, first credential push, schedule
//	aws login (refresh)   push a fresh ECR token into Orka now
//	aws status            what is configured, when the credential expires
//	aws schedule install|uninstall|status   launchd job that refreshes it
func cmdAWS(cfg *Config, path, rest []string) int {
	sub := ""
	if len(path) > 1 {
		sub = path[1]
	}
	switch sub {
	case "config":
		return awsConfig(cfg, rest)
	case "login", "refresh":
		return awsLogin(cfg, rest)
	case "status":
		return awsStatus(cfg)
	case "schedule":
		return awsSchedule(cfg, rest)
	}
	fmt.Print(awsHelp)
	if sub == "" || contains(rest, "-h") || contains(rest, "--help") {
		return 0
	}
	return 2
}

const awsHelp = `orkaee aws — use Amazon ECR as your Orka image registry

  orkaee aws config            set up region / account / repositories, push the first
                               credential to Orka, optionally schedule automatic refresh
  orkaee aws login             push a fresh ECR token into Orka now (alias: refresh)
  orkaee aws status            show configuration, credential age/expiry, schedule
  orkaee aws schedule install [--every 6h] | uninstall | status

ECR passwords expire after 12 hours. 'aws login' replaces the registry credential in
Orka ('regcred add --replace'); the schedule runs it every 6 hours, and 'vm deploy'
refreshes it just-in-time when it is older than 8 hours.

Once configured, 'orkaee image list' shows what is in ECR and
'orkaee vm deploy -i <shortname>' resolves shortnames against it.

config flags: --region R --account ID --profile P --repos a,b* --namespace NS[,NS]
              --yes --no-orka --no-schedule --every 6h
`

// ---- aws config --------------------------------------------------------------

func awsConfig(cfg *Config, args []string) int {
	var region, account, profile, repos, nsFlag, every string
	var yes, noOrka, noSched bool
	args, region, _ = popValueFlag(args, "--region")
	args, account, _ = popValueFlag(args, "--account")
	args, profile, _ = popValueFlag(args, "--profile")
	args, repos, _ = popValueFlag(args, "--repos")
	args, nsFlag, _ = popValueFlag(args, "--namespace")
	args, every, _ = popValueFlag(args, "--every")
	args, yes = popBoolFlag(args, "--yes", "-y")
	args, noOrka = popBoolFlag(args, "--no-orka")
	args, noSched = popBoolFlag(args, "--no-schedule")
	if len(args) > 0 {
		fmt.Print(awsHelp)
		return 2
	}
	p, interactive := newPrompter()
	if !interactive {
		p = nil
	}
	if p == nil && (region == "" || account == "") {
		fmt.Fprintln(os.Stderr, "orkaee: aws config needs a terminal, or --region and --account")
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	say := func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }

	if p != nil {
		say("\n  orkaee aws config — use Amazon ECR with Orka\n  --------------------------------------------")
	}
	if _, err := awsBin(); err != nil {
		fmt.Fprintln(os.Stderr, "orkaee:", err)
		return 1
	}
	e := &ECRConfig{}
	if cfg.ECR != nil { // re-running the wizard starts from the saved values
		*e = *cfg.ECR
	}
	// profile
	if profile == "" {
		profile = firstNonEmpty(e.Profile, os.Getenv("AWS_PROFILE"))
	}
	if p != nil && !contains(os.Args, "--profile") {
		if out, err := exec.CommandContext(ctx, mustAWS(), "configure", "list-profiles").Output(); err == nil {
			if names := strings.Fields(string(out)); len(names) > 0 {
				say("  AWS profiles on this Mac: %s", strings.Join(names, ", "))
			}
		}
		profile = p.ask("  AWS profile (blank = default credential chain)", profile)
	}
	e.Profile = profile
	// region
	if region == "" {
		region = firstNonEmpty(e.Region, os.Getenv("AWS_REGION"), os.Getenv("AWS_DEFAULT_REGION"))
		if region == "" {
			args := []string{"configure", "get", "region"}
			if profile != "" {
				args = append(args, "--profile", profile)
			}
			if out, err := exec.CommandContext(ctx, mustAWS(), args...).Output(); err == nil {
				region = strings.TrimSpace(string(out))
			}
		}
		if p != nil {
			region = p.ask("  AWS region", region)
		}
	}
	if region == "" {
		fmt.Fprintln(os.Stderr, "orkaee: an AWS region is required")
		return 1
	}
	e.Region = region
	// account
	if account == "" {
		account = e.Account
		if account == "" {
			if a, err := ecrAccountFromSTS(ctx, e); err == nil {
				account = a
			} else {
				say("  ! could not look up your AWS account automatically: %s", firstLine(err.Error()))
			}
		}
		if p != nil {
			account = p.ask("  AWS account ID that owns the ECR registry", account)
		}
	}
	if len(account) != 12 || strings.Trim(account, "0123456789") != "" {
		fmt.Fprintf(os.Stderr, "orkaee: %q is not a 12-digit AWS account ID\n", account)
		return 1
	}
	e.Account = account

	// validate: a token and the repository list
	if _, err := ecrToken(ctx, e); err != nil {
		fmt.Fprintln(os.Stderr, "orkaee:", err)
		return 1
	}
	all, err := ecrListRepos(ctx, e)
	if err != nil {
		fmt.Fprintln(os.Stderr, "orkaee:", err)
		return 1
	}
	say("  ✓ Signed in to %s (%d repositories)", e.Host(), len(all))

	// repositories
	if repos == "" && p != nil {
		for i, r := range all {
			if i == 20 {
				say("    … and %d more", len(all)-20)
				break
			}
			say("    - %s", r)
		}
		repos = p.ask("  Repositories to include (comma-separated names or prefixes like orka/*; blank = all)", strings.Join(e.Repos, ","))
	}
	e.Repos = splitList(repos)
	if len(e.Repos) == 0 && repos == "" && p == nil {
		e.Repos = nil
	}
	if nsFlag != "" {
		e.Namespaces = splitList(nsFlag)
	} else if p != nil {
		e.Namespaces = splitList(p.ask("  Orka namespace(s) that need the registry credential", strings.Join(e.namespaces(), ",")))
	}
	cfg.ECR = e
	if err := cfg.save(); err != nil {
		fmt.Fprintln(os.Stderr, "orkaee:", err)
		return 1
	}
	say("  ✓ Saved ECR settings to %s", configPath())

	// push the first credential
	if !noOrka {
		if err := refreshECR(ctx, cfg); err != nil {
			say("  ! Could not add the credential to Orka yet:\n    %s", strings.ReplaceAll(err.Error(), "\n", "\n    "))
			say("    Fix that, then run `orkaee aws login`.")
		} else {
			say("  ✓ Registry credential for %s added to Orka (%s), good for 12 hours", e.Host(), strings.Join(e.namespaces(), ", "))
		}
	}
	if imgs, err := loadECRCatalog(ctx, cfg, true); err == nil {
		say("  ✓ Found %d tagged images", len(imgs))
		if len(imgs) > 0 {
			say("\n  Try:  orkaee image list\n        orkaee vm deploy -i %s", imgs[0].ShortName())
		}
	}

	// schedule
	if runtime.GOOS == "darwin" || launchdOn() {
		install := yes
		if p != nil && !noSched && !yes {
			say("\n  The ECR credential lasts 12 hours. A background job can renew it for you.")
			install = p.yesNo("  Refresh it automatically every 6 hours (launchd)?", true)
		}
		if noSched {
			install = false
		}
		if install {
			d := 6 * time.Hour
			if every != "" {
				if pd, err := time.ParseDuration(every); err == nil && pd >= time.Minute {
					d = pd
				}
			}
			if err := scheduleInstall(d); err != nil {
				say("  ! Could not install the schedule: %s", err)
			} else {
				say("  ✓ Scheduled: every %s (plist %s)", d, plistPath())
				say("    Note: unattended refresh needs AWS credentials that stay valid (an IAM user or role profile).")
				say("    An SSO session that lapses will make the job fail until you run `aws sso login`.")
			}
		}
	}
	say("")
	return 0
}

func mustAWS() string { b, _ := awsBin(); return b }

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ---- aws login / status ------------------------------------------------------

func awsLogin(cfg *Config, args []string) int {
	args, quiet := popBoolFlag(args, "--quiet", "-q")
	if len(args) > 0 {
		fmt.Print(awsHelp)
		return 2
	}
	if cfg.ECR == nil {
		fmt.Fprintln(os.Stderr, "orkaee: ECR is not configured: run `orkaee aws config`")
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := refreshECR(ctx, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "%s orkaee: ECR credential refresh FAILED: %s\n", time.Now().Format(time.RFC3339), err)
		return 1
	}
	if !quiet {
		fmt.Fprintf(os.Stderr, "ECR credential for %s refreshed in %s; valid until %s\n",
			cfg.ECR.Host(), strings.Join(cfg.ECR.namespaces(), ", "), time.Now().Add(ecrTokenLife).Format("Mon 15:04"))
	} else {
		fmt.Printf("%s ECR credential refreshed\n", time.Now().Format(time.RFC3339))
	}
	return 0
}

func awsStatus(cfg *Config) int {
	e := cfg.ECR
	if e == nil {
		fmt.Println("ECR: not configured (run `orkaee aws config`)")
		return 0
	}
	fmt.Printf("registry:    %s\n", e.Host())
	fmt.Printf("profile:     %s\n", firstNonEmpty(e.Profile, "(default credential chain)"))
	fmt.Printf("repos:       %s\n", firstNonEmpty(strings.Join(e.Repos, ", "), "(all)"))
	fmt.Printf("namespaces:  %s\n", strings.Join(e.namespaces(), ", "))
	st := loadECRState(e.Host())
	switch {
	case st.LastRefresh.IsZero():
		fmt.Println("credential:  never pushed from this Mac (run `orkaee aws login`)")
	case time.Now().After(st.Expires):
		fmt.Printf("credential:  EXPIRED %s ago (pushed %s)\n", time.Since(st.Expires).Round(time.Minute), st.LastRefresh.Format(time.RFC822))
	default:
		fmt.Printf("credential:  valid for another %s (pushed %s ago)\n",
			time.Until(st.Expires).Round(time.Minute), time.Since(st.LastRefresh).Round(time.Minute))
	}
	fmt.Printf("auto-refresh on deploy when older than %s\n", e.refreshAfter())
	fmt.Printf("schedule:    %s\n", scheduleState())
	return 0
}

// ---- launchd schedule --------------------------------------------------------

const launchLabel = "com.orkaee.ecr-refresh"

func launchdOn() bool { return os.Getenv("ORKAEE_LAUNCHD") == "on" }

func launchdAvailable() bool {
	if launchdOn() {
		return true
	}
	if runtime.GOOS != "darwin" {
		return false
	}
	_, err := exec.LookPath("launchctl")
	return err == nil
}

func plistDir() string {
	if d := os.Getenv("ORKAEE_LAUNCHD_DIR"); d != "" {
		return d
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, "Library", "LaunchAgents")
}

func plistPath() string { return filepath.Join(plistDir(), launchLabel+".plist") }

func xmlEsc(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// buildPlist renders the LaunchAgent. launchd jobs start with a minimal PATH,
// so the install-time PATH (plus the aws/orka locations) is baked in.
func buildPlist(exe string, every time.Duration, pathEnv, logPath string) string {
	secs := int(every.Seconds())
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>aws</string>
    <string>login</string>
    <string>--quiet</string>
  </array>
  <key>StartInterval</key><integer>%d</integer>
  <key>RunAtLoad</key><true/>
  <key>EnvironmentVariables</key>
  <dict><key>PATH</key><string>%s</string></dict>
  <key>StandardOutPath</key><string>%s</string>
  <key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`, launchLabel, xmlEsc(exe), secs, xmlEsc(pathEnv), xmlEsc(logPath), xmlEsc(logPath))
}

func logFile() string {
	h, _ := os.UserHomeDir()
	if runtime.GOOS == "darwin" {
		return filepath.Join(h, "Library", "Logs", "orkaee-ecr-refresh.log")
	}
	return filepath.Join(cacheDir(), "ecr-refresh.log")
}

func scheduleInstall(every time.Duration) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	dirs := []string{}
	for _, b := range []string{mustAWS(), func() string { p, _ := findOrka3(&Config{}); return p }()} {
		if b != "" {
			dirs = append(dirs, filepath.Dir(b))
		}
	}
	dirs = append(dirs, filepath.SplitList(os.Getenv("PATH"))...)
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin")
	seen := map[string]bool{}
	var uniq []string
	for _, d := range dirs {
		if d != "" && !seen[d] {
			seen[d] = true
			uniq = append(uniq, d)
		}
	}
	if err := os.MkdirAll(plistDir(), 0o755); err != nil {
		return err
	}
	_ = os.MkdirAll(filepath.Dir(logFile()), 0o755)
	if err := os.WriteFile(plistPath(), []byte(buildPlist(exe, every, strings.Join(uniq, ":"), logFile())), 0o644); err != nil {
		return err
	}
	if !launchdAvailable() {
		return nil
	}
	domain := "gui/" + strconv.Itoa(os.Getuid())
	_ = exec.Command("launchctl", "bootout", domain+"/"+launchLabel).Run() // replace any earlier version
	if out, err := exec.Command("launchctl", "bootstrap", domain, plistPath()).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl bootstrap: %v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func scheduleUninstall() error {
	if launchdAvailable() {
		_ = exec.Command("launchctl", "bootout", "gui/"+strconv.Itoa(os.Getuid())+"/"+launchLabel).Run()
	}
	if err := os.Remove(plistPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func scheduleState() string {
	b, err := os.ReadFile(plistPath())
	if err != nil {
		return "not installed (orkaee aws schedule install)"
	}
	every := "?"
	if i := strings.Index(string(b), "<key>StartInterval</key><integer>"); i >= 0 {
		rest := string(b)[i+len("<key>StartInterval</key><integer>"):]
		if n, err := strconv.Atoi(rest[:strings.Index(rest, "<")]); err == nil {
			every = (time.Duration(n) * time.Second).String()
		}
	}
	loaded := ""
	if launchdAvailable() {
		if exec.Command("launchctl", "print", "gui/"+strconv.Itoa(os.Getuid())+"/"+launchLabel).Run() == nil {
			loaded = ", loaded"
		} else {
			loaded = ", NOT loaded (run `orkaee aws schedule install`)"
		}
	}
	return fmt.Sprintf("every %s%s; log %s", every, loaded, logFile())
}

func awsSchedule(cfg *Config, rest []string) int {
	action := ""
	if len(rest) > 0 {
		action, rest = rest[0], rest[1:]
	}
	switch action {
	case "install":
		if cfg.ECR == nil {
			fmt.Fprintln(os.Stderr, "orkaee: configure ECR first: `orkaee aws config`")
			return 1
		}
		rest, ev, _ := popValueFlag(rest, "--every")
		_ = rest
		d := 6 * time.Hour
		if ev != "" {
			pd, err := time.ParseDuration(ev)
			if err != nil || pd < time.Minute || pd > 11*time.Hour {
				fmt.Fprintln(os.Stderr, "orkaee: --every must be a duration between 1m and 11h (tokens last 12h), e.g. 6h")
				return 2
			}
			d = pd
		}
		if err := scheduleInstall(d); err != nil {
			fmt.Fprintln(os.Stderr, "orkaee:", err)
			return 1
		}
		fmt.Printf("scheduled: every %s (%s)\n", d, plistPath())
		return 0
	case "uninstall":
		if err := scheduleUninstall(); err != nil {
			fmt.Fprintln(os.Stderr, "orkaee:", err)
			return 1
		}
		fmt.Println("schedule removed")
		return 0
	case "status":
		fmt.Println(scheduleState())
		return 0
	}
	fmt.Print(awsHelp)
	return 2
}
