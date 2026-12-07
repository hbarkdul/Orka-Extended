package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type catalogFile struct {
	Base    string    `json:"base"`
	Fetched time.Time `json:"fetched"`
	Images  []Image   `json:"images"`
}

func catalogPath(base string) string {
	r := strings.NewReplacer("/", "_", ":", "_")
	return filepath.Join(cacheDir(), "catalog-"+r.Replace(hostOf(base))+".json")
}

// cachedList serves a registry listing from the on-disk cache unless it is older
// than ttl (or refresh is set), otherwise calls fetch and stores the result.
func cachedList(base string, ttl time.Duration, refresh bool, fetch func() ([]Image, error)) ([]Image, error) {
	p := catalogPath(base)
	if !refresh {
		if b, err := os.ReadFile(p); err == nil {
			var c catalogFile
			if json.Unmarshal(b, &c) == nil && c.Base == base && time.Since(c.Fetched) < ttl {
				debugf("catalog cache hit for %s (%d images)", base, len(c.Images))
				return c.Images, nil
			}
		}
	}
	imgs, err := fetch()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err == nil {
		b, _ := json.Marshal(catalogFile{Base: base, Fetched: time.Now(), Images: imgs})
		_ = os.WriteFile(p, b, 0o600)
	}
	return imgs, nil
}

func ecrConfigured(cfg *Config) bool {
	return cfg.ECR != nil && cfg.ECR.Account != "" && cfg.ECR.Region != ""
}

func harborConfigured(cfg *Config) bool {
	return os.Getenv("ORKAEE_HARBOR_URL") != "" || cfg.Harbor.URL != ""
}

// activeSources decides which registries to query. ECR-only customers never
// touch Harbor (and are never nagged to set it up); with both configured the
// catalogs are merged. ORKAEE_SOURCE=harbor|ecr forces one.
func activeSources(cfg *Config) (harbor, ecr bool) {
	switch os.Getenv("ORKAEE_SOURCE") {
	case "harbor":
		return true, false
	case "ecr":
		return false, ecrConfigured(cfg)
	}
	ecr = ecrConfigured(cfg)
	harbor = !ecr || harborConfigured(cfg)
	return
}

// loadCatalog returns the merged image catalog (newest first) and a label naming
// the registries it came from. If one of two sources fails the other still
// answers, with a warning.
func loadCatalog(ctx context.Context, cfg *Config, ns string, refresh bool) ([]Image, string, error) {
	useHarbor, useECR := activeSources(cfg)
	var all []Image
	var labels []string
	var errs []error
	if useHarbor {
		h, err := resolveHarbor(ctx, cfg, ns)
		if err == nil {
			var imgs []Image
			if imgs, err = loadCatalogFromOpt(ctx, cfg, h, refresh); err == nil {
				all = append(all, imgs...)
				labels = append(labels, h.Host())
			}
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	if useECR {
		imgs, err := loadECRCatalog(ctx, cfg, refresh)
		if err == nil {
			all = append(all, imgs...)
			labels = append(labels, cfg.ECR.Host())
		} else {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 && len(labels) == 0 {
		return nil, "", errs[0]
	}
	for _, e := range errs {
		fmt.Fprintf(os.Stderr, "orkaee: warning: %s\n", firstLine(e.Error()))
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].PushTime.After(all[j].PushTime) })
	return all, strings.Join(labels, ", "), nil
}

func loadCatalogFrom(ctx context.Context, cfg *Config, h *Harbor) ([]Image, error) {
	return loadCatalogFromOpt(ctx, cfg, h, true)
}

func loadCatalogFromOpt(ctx context.Context, cfg *Config, h *Harbor, refresh bool) ([]Image, error) {
	return cachedList(h.Base, cfg.Harbor.TTL(), refresh, func() ([]Image, error) {
		return h.ListImages(ctx, cfg.Harbor.Projects)
	})
}

// looksLikeFullRef: "host.tld/…", "host:port/…" or "localhost/…" — already a
// registry reference, so orka3 should receive it untouched.
func looksLikeFullRef(s string) bool {
	first, _, found := strings.Cut(s, "/")
	if !found {
		return false
	}
	return strings.ContainsAny(first, ".:") || first == "localhost"
}

type ResolveError struct {
	Input      string
	Candidates []string
	Msg        string
}

func (e *ResolveError) Error() string {
	s := e.Msg
	for _, c := range e.Candidates {
		s += "\n    " + c
	}
	return s
}

// resolveShortName maps "tahoe-golden-image", "tahoe-golden-image:v2",
// "library/tahoe-golden-image" ... to a full Harbor reference.
// (nil, nil) means "nothing matched" so the caller can pass the value through.
func resolveShortName(imgs []Image, input string) (*Image, error) {
	if input == "" || looksLikeFullRef(input) {
		return nil, nil
	}
	name, tag := input, ""
	if i := strings.LastIndex(input, ":"); i > strings.LastIndex(input, "/") {
		name, tag = input[:i], input[i+1:]
	}

	// Rank 0: project/repo exact. Rank 1: repo exact. Rank 2: last path segment.
	tiers := [3]map[string][]Image{{}, {}, {}}
	for _, im := range imgs {
		key := im.Key()
		switch {
		case key == name:
			tiers[0][key] = append(tiers[0][key], im)
		case im.Repo == name:
			tiers[1][key] = append(tiers[1][key], im)
		case im.Repo[strings.LastIndex(im.Repo, "/")+1:] == name && !strings.Contains(name, "/"):
			tiers[2][key] = append(tiers[2][key], im)
		}
	}
	for _, t := range tiers {
		if len(t) == 0 {
			continue
		}
		if len(t) > 1 {
			var keys []string
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			return nil, &ResolveError{Input: input, Candidates: keys,
				Msg: fmt.Sprintf("image %q is ambiguous; use project/name:", input)}
		}
		for key, tagged := range t {
			return pickTag(key, tagged, tag)
		}
	}
	return nil, nil
}

func pickTag(repoKey string, tagged []Image, tag string) (*Image, error) {
	if tag == "" {
		for i := range tagged {
			if tagged[i].Tag == "latest" {
				return &tagged[i], nil
			}
		}
		if len(tagged) == 1 {
			return &tagged[0], nil
		}
		var tags []string
		for _, t := range tagged {
			tags = append(tags, t.ShortName())
		}
		sort.Strings(tags)
		return nil, &ResolveError{Input: repoKey, Candidates: tags,
			Msg: fmt.Sprintf("%s has no \"latest\" tag; pick one:", repoKey)}
	}
	for i := range tagged {
		if tagged[i].Tag == tag {
			return &tagged[i], nil
		}
	}
	var tags []string
	for _, t := range tagged {
		tags = append(tags, t.Tag)
	}
	sort.Strings(tags)
	return nil, &ResolveError{Input: repoKey, Candidates: tags,
		Msg: fmt.Sprintf("%s has no tag %q; available tags:", repoKey, tag)}
}
