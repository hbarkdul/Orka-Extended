package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// Creds are registry credentials plus where they came from (for error text).
type Creds struct {
	User, Pass, Source string
}

// resolveHarbor figures out which Harbor to talk to and with which creds.
//
// URL order:   config harbor.url -> ORKAEE_HARBOR_URL -> the single server shown
//
//	by `orka3 regcred list`.
//
// Creds order: env -> macOS Keychain (orkaee ee setup) -> config file -> k8s secret (kubectl) -> ~/.docker/config.json
func resolveHarbor(ctx context.Context, cfg *Config, ns string) (*Harbor, error) {
	h, err := resolveHarborOnce(ctx, cfg, ns)
	if err != nil && offerSetup(cfg, err) {
		return resolveHarborOnce(ctx, cfg, ns)
	}
	return h, err
}

func resolveHarborOnce(ctx context.Context, cfg *Config, ns string) (*Harbor, error) {
	base := firstNonEmpty(os.Getenv("ORKAEE_HARBOR_URL"), cfg.Harbor.URL)
	if base == "" {
		servers, _ := regcredServers(ctx, cfg, ns)
		switch len(servers) {
		case 1:
			base = servers[0]
		case 0:
			return nil, &setupNeeded{msg: "no Harbor URL configured: run `orkaee ee setup` (or `orkaee ee config set harbor.url https://harbor.example.com`)"}
		default:
			return nil, fmt.Errorf("multiple registry servers cached (%s); pick one with `orkaee ee setup` or `orkaee ee config set harbor.url <url>`", strings.Join(servers, ", "))
		}
	}
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	host := hostOf(base)

	cr, err := findCreds(ctx, cfg, ns, host)
	if err != nil {
		return nil, err
	}
	debugf("harbor %s, credentials from %s", base, cr.Source)
	return NewHarbor(base, cr.User, cr.Pass, cfg.Harbor.Insecure), nil
}

func findCreds(ctx context.Context, cfg *Config, ns, host string) (*Creds, error) {
	if u, p := os.Getenv("ORKAEE_HARBOR_USER"), os.Getenv("ORKAEE_HARBOR_PASSWORD"); u != "" && p != "" {
		return &Creds{u, p, "environment"}, nil
	}
	if c, err := credsFromKeychain(host); err == nil {
		return c, nil
	}
	if cfg.Harbor.Username != "" && cfg.Harbor.Password != "" {
		return &Creds{cfg.Harbor.Username, cfg.Harbor.Password, "orkaee config"}, nil
	}
	var notes []string
	secNS := firstNonEmpty(cfg.Harbor.SecretNamespace, ns, "orka-default")
	cr, err := credsFromK8sSecrets(ctx, secNS, host)
	if err == nil {
		return cr, nil
	}
	notes = append(notes, "k8s secrets: "+err.Error())
	if cr, err := credsFromDockerConfig(host); err == nil {
		return cr, nil
	} else {
		notes = append(notes, "docker config: "+err.Error())
	}
	return nil, &setupNeeded{msg: fmt.Sprintf("no cached credentials for %s\n  - %s\n"+
		"Run `orkaee ee setup` to cache them (or set ORKAEE_HARBOR_USER / ORKAEE_HARBOR_PASSWORD)",
		host, strings.Join(notes, "\n  - "))}
}

type dockerAuths struct {
	Auths map[string]struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Auth     string `json:"auth"`
	} `json:"auths"`
}

func (d dockerAuths) lookup(host string) (*Creds, bool) {
	for k, v := range d.Auths {
		if hostOf(k) != host {
			continue
		}
		u, p := v.Username, v.Password
		if (u == "" || p == "") && v.Auth != "" {
			if raw, err := base64.StdEncoding.DecodeString(v.Auth); err == nil {
				u, p, _ = strings.Cut(string(raw), ":")
			}
		}
		if u != "" {
			return &Creds{User: u, Pass: p}, true
		}
	}
	return nil, false
}

// credsFromK8sSecrets reads kubernetes.io/dockerconfigjson secrets with kubectl.
// `orka3 regcred add` stores the registry login in the cluster, and the kubeconfig
// written by `orka3 login` (or ORKAEE_KUBECONFIG) is what grants access to it.
func credsFromK8sSecrets(ctx context.Context, ns, host string) (*Creds, error) {
	kubectl, err := exec.LookPath("kubectl")
	if err != nil {
		return nil, fmt.Errorf("kubectl not found on PATH")
	}
	args := []string{"get", "secrets", "-n", ns, "--field-selector", "type=kubernetes.io/dockerconfigjson", "-o", "json"}
	if kc := os.Getenv("ORKAEE_KUBECONFIG"); kc != "" {
		args = append([]string{"--kubeconfig", kc}, args...)
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, kubectl, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("kubectl failed: %s", strings.TrimSpace(firstNonEmpty(stderr.String(), err.Error())))
	}
	var list struct {
		Items []struct {
			Metadata struct{ Name string } `json:"metadata"`
			Data     map[string]string     `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &list); err != nil {
		return nil, err
	}
	for _, it := range list.Items {
		raw, err := base64.StdEncoding.DecodeString(it.Data[".dockerconfigjson"])
		if err != nil {
			continue
		}
		var d dockerAuths
		if json.Unmarshal(raw, &d) != nil {
			continue
		}
		if c, ok := d.lookup(host); ok {
			c.Source = fmt.Sprintf("k8s secret %s/%s", ns, it.Metadata.Name)
			return c, nil
		}
	}
	return nil, fmt.Errorf("no dockerconfigjson secret in namespace %q matches host %q (%d secrets checked)", ns, host, len(list.Items))
}

func credsFromDockerConfig(host string) (*Creds, error) {
	home, _ := os.UserHomeDir()
	p := filepath.Join(firstNonEmpty(os.Getenv("DOCKER_CONFIG"), filepath.Join(home, ".docker")), "config.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var d dockerAuths
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, err
	}
	if c, ok := d.lookup(host); ok {
		c.Source = p
		return c, nil
	}
	return nil, fmt.Errorf("no entry for %s in %s (credential helpers aren't read)", host, p)
}

var serverRe = regexp.MustCompile(`(?:https?://)?[A-Za-z0-9][A-Za-z0-9.-]*\.[A-Za-z]{2,}(?::\d+)?|(?:https?://)?\d{1,3}(?:\.\d{1,3}){3}(?::\d+)?`)

// regcredServers parses `orka3 regcred list` loosely: any host-looking token.
func regcredServers(ctx context.Context, cfg *Config, ns string) ([]string, error) {
	bin, err := findOrka3(cfg)
	if err != nil {
		return nil, err
	}
	args := []string{"registrycredential", "list"}
	if ns != "" {
		args = append(args, "-n", ns)
	}
	out, err := exec.CommandContext(ctx, bin, args...).Output()
	if err != nil {
		return nil, err
	}
	var servers []string
	seen := map[string]bool{}
	for i, line := range strings.Split(string(out), "\n") {
		if i == 0 && strings.Contains(strings.ToUpper(line), "NAME") || strings.TrimSpace(line) == "" {
			continue
		}
		for _, m := range serverRe.FindAllString(line, -1) {
			if !seen[hostOf(m)] {
				seen[hostOf(m)] = true
				servers = append(servers, m)
			}
		}
	}
	return servers, nil
}

func hostOf(s string) string {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	return s
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
