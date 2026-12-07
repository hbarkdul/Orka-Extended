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

// loadCatalog returns the image catalog, using the on-disk cache unless it is
// older than the TTL or refresh is set.
func loadCatalog(ctx context.Context, cfg *Config, ns string, refresh bool) ([]Image, *Harbor, error) {
	h, err := resolveHarbor(ctx, cfg, ns)
	if err != nil {
		return nil, nil, err
	}
	imgs, err := loadCatalogFromOpt(ctx, cfg, h, refresh)
	return imgs, h, err
}

func loadCatalogFrom(ctx context.Context, cfg *Config, h *Harbor) ([]Image, error) {
	return loadCatalogFromOpt(ctx, cfg, h, true)
}

func loadCatalogFromOpt(ctx context.Context, cfg *Config, h *Harbor, refresh bool) ([]Image, error) {
	p := catalogPath(h.Base)
	if !refresh {
		if b, err := os.ReadFile(p); err == nil {
			var c catalogFile
			if json.Unmarshal(b, &c) == nil && c.Base == h.Base && time.Since(c.Fetched) < cfg.Harbor.TTL() {
				debugf("catalog cache hit (%d images)", len(c.Images))
				return c.Images, nil
			}
		}
	}
	imgs, err := h.ListImages(ctx, cfg.Harbor.Projects)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err == nil {
		b, _ := json.Marshal(catalogFile{Base: h.Base, Fetched: time.Now(), Images: imgs})
		_ = os.WriteFile(p, b, 0o600)
	}
	return imgs, nil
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
		key := im.Project + "/" + im.Repo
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
