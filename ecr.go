package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ECR support. AWS access goes through the `aws` CLI so SSO, profiles, role
// assumption and env credentials all behave exactly as the customer expects;
// orkaee never stores AWS secrets.
//
// ECR registry passwords expire after 12 hours, so the important part is
// keeping Orka's registry credential fresh: `orkaee aws login` pushes a new
// token with `registrycredential add --replace`, a launchd job does it on a
// schedule, and deploys top it up just-in-time when it is stale.

const ecrTokenLife = 12 * time.Hour

type ECRConfig struct {
	Region       string   `json:"region"`
	Account      string   `json:"account"`
	Profile      string   `json:"profile,omitempty"`
	Repos        []string `json:"repos,omitempty"`         // names or prefixes; empty = every repository
	Namespaces   []string `json:"namespaces,omitempty"`    // Orka namespaces that get the credential (default orka-default)
	RefreshAfter string   `json:"refresh_after,omitempty"` // refresh on deploy when older than this (default 8h)
}

func (e *ECRConfig) Host() string {
	suffix := ".amazonaws.com"
	if strings.HasPrefix(e.Region, "cn-") {
		suffix = ".amazonaws.com.cn"
	}
	return fmt.Sprintf("%s.dkr.ecr.%s%s", e.Account, e.Region, suffix)
}

func (e *ECRConfig) URL() string { return "https://" + e.Host() }

func (e *ECRConfig) namespaces() []string {
	if len(e.Namespaces) == 0 {
		return []string{"orka-default"}
	}
	return e.Namespaces
}

func (e *ECRConfig) refreshAfter() time.Duration {
	if d, err := time.ParseDuration(e.RefreshAfter); err == nil && d > 0 {
		return d
	}
	return 8 * time.Hour
}

// wantsRepo applies the repo filter: exact name, "prefix*", or a path prefix.
func (e *ECRConfig) wantsRepo(name string) bool {
	if len(e.Repos) == 0 {
		return true
	}
	for _, p := range e.Repos {
		switch {
		case p == name,
			strings.HasSuffix(p, "*") && strings.HasPrefix(name, strings.TrimSuffix(p, "*")),
			strings.HasPrefix(name, strings.TrimSuffix(p, "/")+"/"):
			return true
		}
	}
	return false
}

// ---- aws CLI -----------------------------------------------------------------

func awsBin() (string, error) {
	if p := os.Getenv("ORKAEE_AWS"); p != "" {
		return p, nil
	}
	p, err := exec.LookPath("aws")
	if err != nil {
		return "", errors.New("the AWS CLI (`aws`) was not found on PATH (macOS: brew install awscli)")
	}
	return p, nil
}

// runAWS runs `aws <args> --region R [--profile P]` and returns stdout.
func runAWS(ctx context.Context, e *ECRConfig, args ...string) ([]byte, error) {
	bin, err := awsBin()
	if err != nil {
		return nil, err
	}
	full := append([]string(nil), args...)
	if e.Region != "" {
		full = append(full, "--region", e.Region)
	}
	if e.Profile != "" {
		full = append(full, "--profile", e.Profile)
	}
	var stdout, stderr bytes.Buffer
	c := exec.CommandContext(ctx, bin, full...)
	c.Stdout, c.Stderr = &stdout, &stderr
	if err := c.Run(); err != nil {
		return nil, awsError(args, stderr.String(), err)
	}
	return stdout.Bytes(), nil
}

func awsError(args []string, stderr string, err error) error {
	msg := strings.TrimSpace(firstNonEmpty(stderr, err.Error()))
	hint := ""
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "sso") && (strings.Contains(low, "expired") || strings.Contains(low, "token")):
		hint = "\n    your AWS SSO session has expired: run `aws sso login`"
	case strings.Contains(low, "expiredtoken"), strings.Contains(low, "token has expired"), strings.Contains(low, "security token"):
		hint = "\n    your AWS credentials have expired: refresh them (aws sso login / re-assume the role)"
	case strings.Contains(low, "unable to locate credentials"):
		hint = "\n    no AWS credentials found: run `aws configure`, `aws sso login`, or pass a profile (`orkaee aws config --profile NAME`)"
	}
	sub := strings.Join(args[:min(len(args), 2)], " ")
	return fmt.Errorf("aws %s: %s%s", sub, firstLine(msg), hint)
}

func ecrToken(ctx context.Context, e *ECRConfig) (string, error) {
	out, err := runAWS(ctx, e, "ecr", "get-login-password")
	if err != nil {
		return "", err
	}
	t := strings.TrimSpace(string(out))
	if t == "" {
		return "", errors.New("aws ecr get-login-password returned an empty token")
	}
	return t, nil
}

func ecrAccountFromSTS(ctx context.Context, e *ECRConfig) (string, error) {
	out, err := runAWS(ctx, e, "sts", "get-caller-identity", "--query", "Account", "--output", "text")
	return strings.TrimSpace(string(out)), err
}

func ecrListRepos(ctx context.Context, e *ECRConfig) ([]string, error) {
	out, err := runAWS(ctx, e, "ecr", "describe-repositories", "--registry-id", e.Account,
		"--query", "repositories[].repositoryName", "--output", "json")
	if err != nil {
		return nil, err
	}
	var names []string
	if err := json.Unmarshal(out, &names); err != nil {
		return nil, fmt.Errorf("unexpected describe-repositories output: %w", err)
	}
	return names, nil
}

type ecrDetail struct {
	ImageDigest      string          `json:"imageDigest"`
	ImageTags        []string        `json:"imageTags"`
	ImagePushedAt    json.RawMessage `json:"imagePushedAt"`
	ImageSizeInBytes int64           `json:"imageSizeInBytes"`
}

// parseAWSTime accepts ISO-8601 (CLI v2) or epoch seconds (CLI v1).
func parseAWSTime(raw json.RawMessage) time.Time {
	s := strings.Trim(string(raw), `"`)
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return time.Unix(int64(f), 0)
	}
	return time.Time{}
}

func ecrListImages(ctx context.Context, e *ECRConfig) ([]Image, error) {
	repos, err := ecrListRepos(ctx, e)
	if err != nil {
		return nil, err
	}
	var out []Image
	for _, r := range repos {
		if !e.wantsRepo(r) {
			continue
		}
		raw, err := runAWS(ctx, e, "ecr", "describe-images", "--repository-name", r, "--registry-id", e.Account, "--output", "json")
		if err != nil {
			return nil, err
		}
		var resp struct {
			ImageDetails []ecrDetail `json:"imageDetails"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, fmt.Errorf("unexpected describe-images output for %s: %w", r, err)
		}
		for _, d := range resp.ImageDetails {
			for _, tag := range d.ImageTags {
				out = append(out, Image{
					Repo: r, Tag: tag, Digest: d.ImageDigest, Size: d.ImageSizeInBytes,
					PushTime: parseAWSTime(d.ImagePushedAt),
					Ref:      fmt.Sprintf("%s/%s:%s", e.Host(), r, tag),
				})
			}
		}
	}
	return out, nil
}

func loadECRCatalog(ctx context.Context, cfg *Config, refresh bool) ([]Image, error) {
	ttl := cfg.Harbor.TTL()
	return cachedList(cfg.ECR.Host(), ttl, refresh, func() ([]Image, error) { return ecrListImages(ctx, cfg.ECR) })
}

// ---- credential refresh ------------------------------------------------------

type ecrState struct {
	Host        string    `json:"host"`
	LastRefresh time.Time `json:"last_refresh"`
	Expires     time.Time `json:"expires"`
}

func ecrStatePath() string { return filepath.Join(cacheDir(), "ecr-state.json") }

func loadECRState(host string) ecrState {
	var st ecrState
	if b, err := os.ReadFile(ecrStatePath()); err == nil && json.Unmarshal(b, &st) == nil && st.Host == host {
		return st
	}
	return ecrState{Host: host}
}

func saveECRState(st ecrState) {
	if err := os.MkdirAll(cacheDir(), 0o700); err == nil {
		b, _ := json.Marshal(st)
		_ = os.WriteFile(ecrStatePath(), b, 0o600)
	}
}

// refreshECR fetches a fresh ECR token and replaces Orka's registry credential
// in every configured namespace. The token travels over stdin, never argv.
func refreshECR(ctx context.Context, cfg *Config) error {
	e := cfg.ECR
	if e == nil {
		return errors.New("ECR is not configured: run `orkaee aws config`")
	}
	be, err := resolveBackend(cfg)
	if err != nil {
		return err
	}
	token, err := ecrToken(ctx, e)
	if err != nil {
		return err
	}
	var failed []string
	for _, ns := range e.namespaces() {
		c := exec.CommandContext(ctx, be.Path, "registrycredential", "add", e.URL(),
			"--username", "AWS", "--password-stdin", "--replace", "-n", ns)
		c.Stdin = strings.NewReader(token)
		var out bytes.Buffer
		c.Stdout, c.Stderr = &out, &out
		if err := c.Run(); err != nil {
			failed = append(failed, fmt.Sprintf("%s: %s", ns, firstLine(strings.TrimSpace(firstNonEmpty(out.String(), err.Error())))))
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("`%s regcred add` failed for namespace(s):\n    %s\n    (it needs Orka admin rights and a valid `%s login` session)",
			be.Name, strings.Join(failed, "\n    "), be.Name)
	}
	now := time.Now()
	saveECRState(ecrState{Host: e.Host(), LastRefresh: now, Expires: now.Add(ecrTokenLife)})
	return nil
}

// ensureECRFresh runs before a deploy that uses an ECR image: if the registry
// credential Orka holds is older than refresh_after (or we never pushed one),
// push a new one first, so a deploy never fails on a lapsed 12-hour token.
// Best effort: on failure it warns and lets the deploy proceed.
func ensureECRFresh(rc *runCtx, ref string) {
	e := rc.cfg.ECR
	if e == nil || os.Getenv("ORKAEE_NO_AUTOREFRESH") != "" || hostOf(ref) != e.Host() {
		return
	}
	st := loadECRState(e.Host())
	if !st.LastRefresh.IsZero() && time.Since(st.LastRefresh) < e.refreshAfter() {
		debugf("ECR credential is fresh (refreshed %s ago)", time.Since(st.LastRefresh).Round(time.Minute))
		return
	}
	if st.LastRefresh.IsZero() {
		fmt.Fprintln(rc.err, "orkaee: refreshing the ECR registry credential in Orka (not refreshed before)...")
	} else {
		fmt.Fprintf(rc.err, "orkaee: ECR credential last refreshed %s ago; refreshing...\n", time.Since(st.LastRefresh).Round(time.Minute))
	}
	if err := refreshECR(rc.ctx, rc.cfg); err != nil {
		fmt.Fprintf(rc.err, "orkaee: warning: could not refresh the ECR credential (deploy continues): %s\n", err)
	}
}
