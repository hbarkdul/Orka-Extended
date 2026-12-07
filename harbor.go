package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Image is one tagged artifact in Harbor.
type Image struct {
	Project  string    `json:"project"`
	Repo     string    `json:"repo"` // repository path *without* the project prefix
	Tag      string    `json:"tag"`
	Digest   string    `json:"digest"`
	Arch     string    `json:"arch,omitempty"`
	OS       string    `json:"os,omitempty"`
	Size     int64     `json:"size"`
	PushTime time.Time `json:"push_time"`
	Ref      string    `json:"ref"` // host/project/repo:tag, the thing orka3 wants for --image
}

// Key is "project/repo" (Harbor) or just the repository name (ECR has no projects).
func (i Image) Key() string {
	if i.Project == "" {
		return i.Repo
	}
	return i.Project + "/" + i.Repo
}

// ShortName is "repo:tag" with no registry host or project.
func (i Image) ShortName() string { return i.Repo + ":" + i.Tag }

type Harbor struct {
	Base   string // https://harbor.example.com
	User   string
	Pass   string
	Client *http.Client
}

func NewHarbor(base, user, pass string, insecure bool) *Harbor {
	base = strings.TrimRight(base, "/")
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if insecure {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // opt-in via config
	}
	return &Harbor{Base: base, User: user, Pass: pass,
		Client: &http.Client{Transport: tr, Timeout: 30 * time.Second}}
}

// Host is the registry host[:port] used in image references.
func (h *Harbor) Host() string {
	u, err := url.Parse(h.Base)
	if err != nil || u.Host == "" {
		return strings.TrimPrefix(strings.TrimPrefix(h.Base, "https://"), "http://")
	}
	return u.Host
}

// getPaged walks Harbor's page/page_size pagination and decodes each page into
// a slice of T.
func getPaged[T any](ctx context.Context, h *Harbor, path string, query url.Values) ([]T, error) {
	var all []T
	for page := 1; page < 1000; page++ {
		q := url.Values{}
		for k, v := range query {
			q[k] = v
		}
		q.Set("page", fmt.Sprint(page))
		q.Set("page_size", "100")
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.Base+path+"?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		if h.User != "" {
			req.SetBasicAuth(h.User, h.Pass)
		}
		req.Header.Set("Accept", "application/json")
		resp, err := h.Client.Do(req)
		if err != nil {
			return nil, err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusUnauthorized:
			return nil, fmt.Errorf("harbor: 401 unauthorized for %s (check the cached registry credential)", h.Base)
		case resp.StatusCode == http.StatusForbidden:
			return nil, fmt.Errorf("harbor: 403 forbidden on %s", path)
		case resp.StatusCode >= 300:
			return nil, fmt.Errorf("harbor: %s %s: %s", resp.Status, path, strings.TrimSpace(string(body)))
		}
		var pageItems []T
		if err := json.Unmarshal(body, &pageItems); err != nil {
			return nil, fmt.Errorf("harbor: decode %s: %w", path, err)
		}
		all = append(all, pageItems...)
		if len(pageItems) < 100 {
			break
		}
	}
	return all, nil
}

type hProject struct {
	Name string `json:"name"`
}
type hRepo struct {
	Name string `json:"name"` // "project/repo/sub"
}
type hArtifact struct {
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	PushTime  string `json:"push_time"`
	ExtraAttr struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
	} `json:"extra_attrs"`
	Tags []struct {
		Name     string `json:"name"`
		PushTime string `json:"push_time"`
	} `json:"tags"`
}

// ListImages returns every tagged image in the given projects (all visible
// projects when none given), newest first.
func (h *Harbor) ListImages(ctx context.Context, projects []string) ([]Image, error) {
	if len(projects) == 0 {
		ps, err := getPaged[hProject](ctx, h, "/api/v2.0/projects", nil)
		if err != nil {
			return nil, err
		}
		for _, p := range ps {
			projects = append(projects, p.Name)
		}
	}
	var out []Image
	for _, proj := range projects {
		repos, err := getPaged[hRepo](ctx, h, "/api/v2.0/projects/"+url.PathEscape(proj)+"/repositories", nil)
		if err != nil {
			return nil, err
		}
		for _, r := range repos {
			rest := strings.TrimPrefix(r.Name, proj+"/")
			// Harbor requires nested repo names to be double URL-encoded.
			// (repo names are limited to [a-z0-9._-/], so only "/" needs care)
			enc := strings.ReplaceAll(rest, "/", "%252F")
			arts, err := getPaged[hArtifact](ctx, h,
				"/api/v2.0/projects/"+url.PathEscape(proj)+"/repositories/"+enc+"/artifacts",
				url.Values{"with_tag": {"true"}})
			if err != nil {
				return nil, err
			}
			for _, a := range arts {
				for _, t := range a.Tags {
					pt := parseTime(t.PushTime)
					if pt.IsZero() {
						pt = parseTime(a.PushTime)
					}
					out = append(out, Image{
						Project: proj, Repo: rest, Tag: t.Name, Digest: a.Digest,
						Arch: a.ExtraAttr.Architecture, OS: a.ExtraAttr.OS,
						Size: a.Size, PushTime: pt,
						Ref: fmt.Sprintf("%s/%s/%s:%s", h.Host(), proj, rest, t.Name),
					})
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].PushTime.After(out[j].PushTime) })
	return out, nil
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}
