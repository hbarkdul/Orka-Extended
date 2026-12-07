package main

import (
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Orka ships three incompatible-ish generations of CLI:
//
//	orka   2.x   legacy, different command set          -> NOT supported
//	orka3  3.x   Orka 3 clusters                        -> supported
//	orka   4.0+  same CLI codebase, backwards compatible -> preferred when present
//
// The 4.x pkg installs /usr/local/bin/orka (a name the 2.x pkg also used), so a
// binary called "orka" must be version-probed before it is trusted.

type Probe struct {
	Name    string `json:"name"` // "orka" or "orka3" (what we looked for)
	Path    string `json:"path"`
	Major   int    `json:"major"`
	Minor   int    `json:"minor"`
	Patch   int    `json:"patch"`
	Parsed  bool   `json:"parsed"`
	Raw     string `json:"raw,omitempty"` // first line of version output, for messages
	Problem string `json:"problem,omitempty"`
}

func (p *Probe) Version() string {
	if p == nil || !p.Parsed {
		return "unknown"
	}
	return fmt.Sprintf("%d.%d.%d", p.Major, p.Minor, p.Patch)
}

var clientVerRe = regexp.MustCompile(`Client Version:\s*v?(\d+)\.(\d+)\.(\d+)`)
var anyVerRe = regexp.MustCompile(`\bv?(\d+)\.(\d+)\.(\d+)\b`)

// parseVersionOutput understands `orka version` / `orka3 version` output.
// Both print "Client Version: v4.0.1-<sha>" first; anything else falls back to
// the first semver-looking token.
func parseVersionOutput(out string) (maj, min, pat int, ok bool) {
	m := clientVerRe.FindStringSubmatch(out)
	if m == nil {
		m = anyVerRe.FindStringSubmatch(out)
	}
	if m == nil {
		return
	}
	maj, _ = strconv.Atoi(m[1])
	min, _ = strconv.Atoi(m[2])
	pat, _ = strconv.Atoi(m[3])
	return maj, min, pat, true
}

// selfPath is the resolved path of this executable, so we never pick ourselves.
func selfPath() string {
	self, _ := os.Executable()
	self, _ = filepath.EvalSymlinks(self)
	return self
}

func isSelf(p string) bool {
	rp, err := filepath.EvalSymlinks(p)
	return err == nil && rp == selfPath()
}

// lookCLI finds "name" on PATH, skipping orkaee itself and directories.
func lookCLI(name string) string {
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 && !isSelf(p) {
			return p
		}
	}
	return ""
}

// probeBinary runs `<bin> version` and parses it. Results are cached on disk
// (keyed by path+size+mtime) because `version` also tries to reach the cluster
// and can be slow when it is unreachable.
func probeBinary(name, path string) *Probe {
	pr := &Probe{Name: name, Path: path}
	st, err := os.Stat(path)
	if err != nil {
		pr.Problem = err.Error()
		return pr
	}
	key := fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("%s|%d|%d", path, st.Size(), st.ModTime().UnixNano()))))
	cf := filepath.Join(cacheDir(), "probe-"+key+".json")
	if b, err := os.ReadFile(cf); err == nil {
		var c Probe
		if json.Unmarshal(b, &c) == nil && c.Path == path {
			c.Name = name
			return &c
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	out, runErr := exec.CommandContext(ctx, path, "version").CombinedOutput()
	text := string(out)
	pr.Raw = firstLine(strings.TrimSpace(text))
	var ok bool
	pr.Major, pr.Minor, pr.Patch, ok = parseVersionOutput(text)
	pr.Parsed = ok
	if !ok {
		pr.Problem = "could not read a version from `version` output"
		if runErr != nil {
			pr.Problem += " (" + runErr.Error() + ")"
		}
		return pr // don't cache failures: they may be transient
	}
	if err := os.MkdirAll(filepath.Dir(cf), 0o700); err == nil {
		b, _ := json.Marshal(pr)
		_ = os.WriteFile(cf, b, 0o600)
	}
	return pr
}

// chooseBackend is the pure selection policy.
//
//	force == "orka" | "orka3" | "" (auto)
//
// auto: orka >= 4 wins (backwards compatible with 3.x clusters), else orka3,
// else a 3.x `orka`. An `orka` older than 3 (or unreadable) is never used.
func chooseBackend(orka, orka3 *Probe, force string) (*Probe, error) {
	usable := func(p *Probe) bool { return p != nil && p.Parsed && p.Major >= 3 }
	switch force {
	case "orka":
		if usable(orka) {
			return orka, nil
		}
		return nil, fmt.Errorf("backend forced to orka but %s", describeMissing(orka, "orka"))
	case "orka3":
		if orka3 != nil && (!orka3.Parsed || orka3.Major >= 3) {
			return orka3, nil
		}
		return nil, fmt.Errorf("backend forced to orka3 but %s", describeMissing(orka3, "orka3"))
	case "", "auto":
	default:
		return nil, fmt.Errorf("unknown backend %q (want auto, orka or orka3)", force)
	}
	if usable(orka) && orka.Major >= 4 {
		return orka, nil
	}
	// A binary literally named orka3 is 3.x by construction; keep it even if its
	// version output can't be parsed.
	if orka3 != nil && (!orka3.Parsed || orka3.Major >= 3) {
		return orka3, nil
	}
	if usable(orka) {
		return orka, nil
	}
	var why []string
	if orka != nil {
		why = append(why, describeMissing(orka, "orka"))
	}
	if orka3 != nil {
		why = append(why, describeMissing(orka3, "orka3"))
	}
	if len(why) == 0 {
		return nil, errors.New("no Orka CLI found: install `orka` (4.0+) or `orka3` (3.x), or set ORKAEE_ORKA / ORKAEE_ORKA3")
	}
	return nil, fmt.Errorf("no usable Orka CLI: %s\ninstall Orka CLI 4.0+ (`orka`) or `orka3` 3.x", strings.Join(why, "; "))
}

func describeMissing(p *Probe, name string) string {
	switch {
	case p == nil:
		return name + " not found"
	case !p.Parsed:
		return fmt.Sprintf("%s at %s has an unreadable version (%s)", name, p.Path, p.Problem)
	case p.Major < 3:
		return fmt.Sprintf("%s %s at %s is the legacy 2.x CLI, which orkaee does not support", name, p.Version(), p.Path)
	}
	return name + " unusable"
}

var (
	backendOnce sync.Once
	backendVal  *Probe
	backendErr  error
)

// discover probes both candidates (explicit config/env first, then PATH).
func discover(cfg *Config) (orka, orka3 *Probe) {
	pick := func(name, env, cfgPath string) *Probe {
		for _, c := range []string{os.Getenv(env), cfgPath} {
			if c != "" {
				if isSelf(c) {
					return &Probe{Name: name, Path: c, Problem: "points at orkaee itself"}
				}
				return probeBinary(name, c)
			}
		}
		if p := lookCLI(name); p != "" {
			return probeBinary(name, p)
		}
		return nil
	}
	return pick("orka", "ORKAEE_ORKA", cfg.OrkaPath), pick("orka3", "ORKAEE_ORKA3", cfg.Orka3Path)
}

// resolveBackend picks the CLI to delegate to, once per process.
func resolveBackend(cfg *Config) (*Probe, error) {
	backendOnce.Do(func() {
		force := firstNonEmpty(os.Getenv("ORKAEE_BACKEND"), cfg.Backend)
		orka, orka3 := discover(cfg)
		backendVal, backendErr = chooseBackend(orka, orka3, force)
		if backendErr == nil {
			debugf("backend: %s %s (%s)", backendVal.Name, backendVal.Version(), backendVal.Path)
		}
	})
	return backendVal, backendErr
}

// findOrka3 returns the path of the real CLI (named for history: it may be `orka`).
func findOrka3(cfg *Config) (string, error) {
	p, err := resolveBackend(cfg)
	if err != nil {
		return "", err
	}
	return p.Path, nil
}
