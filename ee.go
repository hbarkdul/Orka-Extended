package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func absPath(p string) (string, error) { return filepath.Abs(p) }

// cmdEE: orkaee's own management commands (kept under "ee" so they can never
// shadow an orka/orka3 command).
func cmdEE(cfg *Config, args []string) int {
	if len(args) == 0 {
		fmt.Print(eeHelp)
		return 0
	}
	switch args[0] {
	case "version":
		fmt.Println("orkaee", version)
		if b, err := resolveBackend(cfg); err == nil {
			fmt.Printf("backend: %s %s (%s)\n", b.Name, b.Version(), b.Path)
		}
		_ = runOrka3(cfg, "version")
		return 0
	case "config":
		return cmdEEConfig(cfg, args[1:])
	case "setup":
		return cmdSetup(cfg, args[1:])
	case "logout":
		return cmdLogout(cfg)
	case "doctor":
		return cmdDoctor(cfg)
	case "refresh":
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		imgs, label, err := loadCatalog(ctx, cfg, "", true)
		if err != nil {
			fmt.Fprintln(os.Stderr, "orkaee:", err)
			return 1
		}
		fmt.Printf("cached %d images from %s\n", len(imgs), label)
		return 0
	}
	fmt.Fprint(os.Stderr, eeHelp)
	return 2
}

func cmdEEConfig(cfg *Config, args []string) int {
	if len(args) == 0 || args[0] == "view" {
		pw := ""
		if cfg.Harbor.Password != "" {
			pw = "****"
		}
		fmt.Printf("file:                    %s\n", configPath())
		fmt.Printf("backend:                 %s\n", firstNonEmpty(cfg.Backend, "auto"))
		fmt.Printf("orka_path:               %s\n", cfg.OrkaPath)
		fmt.Printf("orka3_path:              %s\n", cfg.Orka3Path)
		fmt.Printf("harbor.url:              %s\n", cfg.Harbor.URL)
		fmt.Printf("harbor.username:         %s\n", cfg.Harbor.Username)
		fmt.Printf("harbor.password:         %s\n", pw)
		fmt.Printf("harbor.insecure:         %v\n", cfg.Harbor.Insecure)
		fmt.Printf("harbor.projects:         %s\n", strings.Join(cfg.Harbor.Projects, ","))
		fmt.Printf("harbor.cache_ttl:        %s\n", cfg.Harbor.TTL())
		fmt.Printf("harbor.secret_namespace: %s\n", cfg.Harbor.SecretNamespace)
		return 0
	}
	if args[0] != "set" || len(args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: orkaee ee config [view] | set <key> <value>")
		return 2
	}
	k, v := args[1], args[2]
	switch k {
	case "backend":
		if v != "auto" && v != "orka" && v != "orka3" {
			fmt.Fprintln(os.Stderr, "orkaee: backend must be auto, orka or orka3")
			return 2
		}
		cfg.Backend = v
	case "orka_path":
		cfg.OrkaPath = v
	case "orka3_path":
		cfg.Orka3Path = v
	case "harbor.url":
		cfg.Harbor.URL = v
	case "harbor.username":
		cfg.Harbor.Username = v
	case "harbor.password":
		cfg.Harbor.Password = v
	case "harbor.insecure":
		cfg.Harbor.Insecure = v == "true" || v == "1"
	case "harbor.projects":
		cfg.Harbor.Projects = nil
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				cfg.Harbor.Projects = append(cfg.Harbor.Projects, p)
			}
		}
	case "harbor.cache_ttl":
		cfg.Harbor.CacheTTL = v
	case "harbor.secret_namespace":
		cfg.Harbor.SecretNamespace = v
	default:
		fmt.Fprintf(os.Stderr, "orkaee: unknown key %q\n", k)
		return 2
	}
	return save(cfg)
}

func cmdDoctor(cfg *Config) int {
	ok := true
	check := func(label string, err error, detail string) {
		if err != nil {
			ok = false
			fmt.Printf("  FAIL  %-22s %s\n", label, strings.ReplaceAll(err.Error(), "\n", "\n                              "))
			return
		}
		fmt.Printf("  ok    %-22s %s\n", label, detail)
	}
	orka, orka3 := discover(cfg)
	for _, p := range []*Probe{orka, orka3} {
		switch {
		case p == nil:
		case !p.Parsed:
			fmt.Printf("  info  %-22s %s: %s\n", "found "+p.Name, p.Path, p.Problem)
		default:
			note := ""
			if p.Major < 3 {
				note = "  (legacy 2.x, ignored)"
			}
			fmt.Printf("  info  %-22s %s at %s%s\n", "found "+p.Name, p.Version(), p.Path, note)
		}
	}
	b, err := resolveBackend(cfg)
	if err != nil {
		check("backend", err, "")
		return 1
	}
	check("backend", nil, fmt.Sprintf("%s %s (%s)", b.Name, b.Version(), b.Path))
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	useHarbor, useECR := activeSources(cfg)
	if useHarbor {
		h, err := resolveHarbor(ctx, cfg, "")
		if err != nil {
			check("harbor url + creds", err, "")
			return 1
		}
		check("harbor url + creds", nil, fmt.Sprintf("%s as %q", h.Base, h.User))
		imgs, err := h.ListImages(ctx, cfg.Harbor.Projects)
		check("harbor catalog", err, fmt.Sprintf("%d tagged images", len(imgs)))
	}
	if useECR {
		eimgs, err := ecrListImages(ctx, cfg.ECR)
		check("ecr catalog", err, fmt.Sprintf("%s: %d tagged images", cfg.ECR.Host(), len(eimgs)))
		st := loadECRState(cfg.ECR.Host())
		switch {
		case st.LastRefresh.IsZero():
			check("ecr credential in Orka", fmt.Errorf("never pushed from this Mac: run `orkaee aws login`"), "")
		case time.Now().After(st.Expires):
			check("ecr credential in Orka", fmt.Errorf("expired %s ago: run `orkaee aws login`", time.Since(st.Expires).Round(time.Minute)), "")
		default:
			check("ecr credential in Orka", nil, fmt.Sprintf("valid for another %s", time.Until(st.Expires).Round(time.Minute)))
		}
	}
	if !ok {
		return 1
	}
	return 0
}

const eeHelp = `orkaee — Orka "extended edition": orka / orka3 plus overrides

  orkaee <anything orka or orka3 accepts>   passes through unless overridden
  orkaee override ...                       add/list/remove overrides (see: orkaee override --help)
  orkaee ee setup                           first-run wizard: cache your Harbor login (Keychain)
  orkaee ee logout                          forget cached Harbor credentials
  orkaee aws ...                            use Amazon ECR as the registry (see: orkaee aws --help)
  orkaee ee config [view|set K V]           settings (backend, harbor.url, harbor.username, ...)
  orkaee ee doctor                          check CLI backend, Harbor URL, credentials, catalog
  orkaee ee refresh                         rebuild the Harbor image cache
  orkaee ee version

Backend: orka 4.0+ is used when installed (backwards compatible with Orka 3
clusters), otherwise orka3 3.x. An "orka" older than 3.0 is never used.
Force with ORKAEE_BACKEND=orka|orka3 or ` + "`orkaee ee config set backend ...`" + `.

Env: ORKAEE_ORKA, ORKAEE_ORKA3, ORKAEE_BACKEND, ORKAEE_HARBOR_URL, ORKAEE_HARBOR_USER,
     ORKAEE_HARBOR_PASSWORD, ORKAEE_KUBECONFIG, ORKAEE_NO_RESOLVE=1, ORKAEE_DEBUG=1
`
