package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeHarbor serves just enough of the v2.0 API, including a nested repo that
// must be addressed with a double-encoded slash.
func fakeHarbor(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if u, p, ok := r.BasicAuth(); !ok || u != "robot$orka" || p != "s3cret" {
				w.WriteHeader(401)
				return
			}
			h(w, r)
		}
	}
	js := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/api/v2.0/projects", auth(func(w http.ResponseWriter, r *http.Request) {
		js(w, []map[string]string{{"name": "library"}, {"name": "custom"}})
	}))
	mux.HandleFunc("/api/v2.0/projects/library/repositories", auth(func(w http.ResponseWriter, r *http.Request) {
		js(w, []map[string]string{{"name": "library/tahoe-golden-image"}, {"name": "library/sequoia"}})
	}))
	mux.HandleFunc("/api/v2.0/projects/custom/repositories", auth(func(w http.ResponseWriter, r *http.Request) {
		js(w, []map[string]string{{"name": "custom/acme/xcode16"}})
	}))
	art := func(tags ...string) []map[string]any {
		var ts []map[string]string
		for _, n := range tags {
			ts = append(ts, map[string]string{"name": n, "push_time": "2026-10-20T10:00:00Z"})
		}
		return []map[string]any{{"digest": "sha256:abcdef0123456789abcdef", "size": 31 << 30,
			"extra_attrs": map[string]string{"architecture": "arm64", "os": "darwin"}, "tags": ts}}
	}
	mux.HandleFunc("/", auth(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/api/v2.0/projects/library/repositories/tahoe-golden-image/artifacts":
			js(w, art("latest", "v1"))
		case "/api/v2.0/projects/library/repositories/sequoia/artifacts":
			js(w, art("v2"))
		case "/api/v2.0/projects/custom/repositories/acme%252Fxcode16/artifacts":
			js(w, art("latest"))
		default:
			t.Errorf("unexpected harbor path %s", r.URL.EscapedPath())
			w.WriteHeader(404)
		}
	}))
	return httptest.NewServer(mux)
}

type env struct {
	bin, dir string
	harbor   string
	extra    []string
	stdin    string // piped to the process
	noCreds  bool   // don't inject ORKAEE_HARBOR_USER/PASSWORD
}

var built string

func buildOnce(t *testing.T) string {
	if built != "" {
		return built
	}
	dir, err := os.MkdirTemp("", "orkaee-build")
	if err != nil {
		t.Fatal(err)
	}
	built = filepath.Join(dir, "orkaee")
	if out, err := exec.Command("go", "build", "-o", built, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return built
}

// setup installs fake CLIs. fakes maps binary name -> version string; "" means
// the binary prints garbage for `version` (e.g. a legacy CLI).
func setup(t *testing.T, harborURL string, fakes map[string]string) *env {
	dir := t.TempDir()
	bindir := filepath.Join(dir, "bin")
	os.MkdirAll(bindir, 0o755)
	for name, ver := range fakes {
		verLine := "Client Version: v" + ver
		if ver == "" {
			verLine = "unknown command version"
		}
		script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = version ]; then echo '%s'; exit 0; fi\n"+
			"if [ \"$1\" = registrycredential ] && [ \"$2\" = list ]; then exit 0; fi\n"+
			"if [ \"$1\" = registrycredential ] && [ \"$2\" = add ]; then cat > '%s/regcred.stdin'; echo \"$*\" > '%s/regcred.args'; echo \"$*\" >> '%s/regcred.log'; echo 'registry credential added'; exit 0; fi\n"+
			"echo \"FAKE-%s $*\"\n", verLine, dir, dir, dir, strings.ToUpper(name))
		os.WriteFile(filepath.Join(bindir, name), []byte(script), 0o755)
	}
	return &env{bin: buildOnce(t), dir: dir, harbor: harborURL}
}

func (e *env) run(t *testing.T, args ...string) (stdout, stderr string, code int) {
	c := exec.Command(e.bin, args...)
	c.Env = append(os.Environ(),
		"PATH="+filepath.Join(e.dir, "bin")+":"+os.Getenv("PATH"),
		"ORKAEE_CONFIG_DIR="+filepath.Join(e.dir, "cfg"),
		"ORKAEE_CACHE_DIR="+filepath.Join(e.dir, "cache"),
		"ORKAEE_KEYCHAIN=off", "ORKAEE_NO_PROMPT=1",
	)
	if e.harbor != "" {
		c.Env = append(c.Env, "ORKAEE_HARBOR_URL="+e.harbor)
	}
	if !e.noCreds {
		c.Env = append(c.Env, "ORKAEE_HARBOR_USER=robot$orka", "ORKAEE_HARBOR_PASSWORD=s3cret")
	}
	c.Env = append(c.Env, e.extra...)
	if e.stdin != "" {
		c.Stdin = strings.NewReader(e.stdin)
	}
	var so, se strings.Builder
	c.Stdout, c.Stderr = &so, &se
	err := c.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return so.String(), se.String(), code
}

// The same behavioural suite must pass whichever CLI is selected.
func TestE2E(t *testing.T) {
	h := fakeHarbor(t)
	defer h.Close()
	scenarios := []struct {
		name   string
		fakes  map[string]string
		prefix string // what the selected fake prints
	}{
		{"orka3 only", map[string]string{"orka3": "3.6.3-c8fe8aed"}, "FAKE-ORKA3"},
		{"orka 4.0.1 only", map[string]string{"orka": "4.0.1-abc"}, "FAKE-ORKA"},
		{"orka 4.0.1 + orka3 -> orka", map[string]string{"orka": "4.0.1", "orka3": "3.6.3"}, "FAKE-ORKA"},
		{"legacy orka 2.8 + orka3 -> orka3", map[string]string{"orka": "2.8.1", "orka3": "3.6.3"}, "FAKE-ORKA3"},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) { suite(t, h, sc.fakes, sc.prefix) })
	}
}

func suite(t *testing.T, h *httptest.Server, fakes map[string]string, P string) {
	e := setup(t, h.URL, fakes)
	host := strings.TrimPrefix(h.URL, "http://")

	t.Run("passthrough untouched", func(t *testing.T) {
		out, _, code := e.run(t, "vm", "list", "-n", "orka-test", "-o", "json")
		if code != 0 || strings.TrimSpace(out) != P+" vm list -n orka-test -o json" {
			t.Fatalf("%d %q", code, out)
		}
	})
	t.Run("image list from harbor", func(t *testing.T) {
		out, _, code := e.run(t, "image", "list")
		for _, want := range []string{"tahoe-golden-image:latest", "tahoe-golden-image:v1", "sequoia:v2", "acme/xcode16:latest", "arm64", "31.0GiB"} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in:\n%s", want, out)
			}
		}
		if code != 0 || strings.Contains(out, "FAKE-") {
			t.Fatalf("should not call the CLI: %d\n%s", code, out)
		}
	})
	t.Run("alias img ls + json + filter", func(t *testing.T) {
		out, _, _ := e.run(t, "img", "ls", "sequoia", "-o", "json")
		var rows []Image
		if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 1 || rows[0].Ref != host+"/library/sequoia:v2" {
			t.Fatalf("%v %s", err, out)
		}
	})
	t.Run("--local passes through", func(t *testing.T) {
		out, _, _ := e.run(t, "image", "list", "--local", "-o", "wide")
		if strings.TrimSpace(out) != P+" image list -o wide" {
			t.Fatalf("%q", out)
		}
	})
	deploy := []struct {
		name, want string
		args       []string
	}{
		{"-i short", P + " vm deploy -i " + host + "/library/tahoe-golden-image:latest -c 4", []string{"vm", "deploy", "-i", "tahoe-golden-image", "-c", "4"}},
		{"--image=short", P + " vm deploy --image=" + host + "/library/tahoe-golden-image:v1 -n x", []string{"vm", "deploy", "--image=tahoe-golden-image:v1", "-n", "x"}},
		{"name+tag", P + " vm deploy myvm -i " + host + "/library/sequoia:v2", []string{"vm", "deploy", "myvm", "-i", "sequoia:v2"}},
	}
	for _, d := range deploy {
		t.Run("deploy "+d.name, func(t *testing.T) {
			out, errOut, code := e.run(t, d.args...)
			if code != 0 || strings.TrimSpace(out) != d.want {
				t.Fatalf("code %d\n got: %q\nwant: %q\nstderr: %s", code, out, d.want, errOut)
			}
		})
	}
	t.Run("full ref and unknown name untouched", func(t *testing.T) {
		for _, img := range []string{"harbor.example.com/library/x:latest", "my-local-image"} {
			out, _, code := e.run(t, "vm", "deploy", "-i", img)
			if code != 0 || strings.TrimSpace(out) != P+" vm deploy -i "+img {
				t.Fatalf("%q -> %q", img, out)
			}
		}
	})
	t.Run("unknown tag errors with choices", func(t *testing.T) {
		_, errOut, code := e.run(t, "vm", "deploy", "-i", "tahoe-golden-image:nope")
		if code == 0 || !strings.Contains(errOut, "latest") || !strings.Contains(errOut, "v1") {
			t.Fatalf("%d %s", code, errOut)
		}
	})
	t.Run("vm-config create resolves too", func(t *testing.T) {
		out, _, _ := e.run(t, "vmc", "create", "cfg1", "--image", "tahoe-golden-image")
		if !strings.Contains(out, "--image "+host+"/library/tahoe-golden-image:latest") {
			t.Fatalf("%q", out)
		}
	})
	t.Run("script override + fall through", func(t *testing.T) {
		e.run(t, "override", "image", "list", `echo "custom: $ORKAEE_COMMAND [$*]"`)
		out, _, _ := e.run(t, "images", "list", "-o", "json")
		if strings.TrimSpace(out) != "custom: image list [images list -o json]" {
			t.Fatalf("%q", out)
		}
		e.run(t, "override", "rm", "image", "list")
		sc := filepath.Join(e.dir, "vmlist.sh")
		os.WriteFile(sc, []byte("#!/bin/sh\nshift 2\nexec \"$ORKA_BIN\" vm list -o wide \"$@\"\n"), 0o755)
		e.run(t, "override", "vm", "list", sc)
		out, _, _ = e.run(t, "vm", "list", "-n", "abc")
		if strings.TrimSpace(out) != P+" vm list -o wide -n abc" {
			t.Fatalf("%q", out)
		}
	})
}

func TestBackendSelectionMessages(t *testing.T) {
	h := fakeHarbor(t)
	defer h.Close()

	t.Run("legacy orka 2.x alone is refused", func(t *testing.T) {
		e := setup(t, h.URL, map[string]string{"orka": "2.8.1"})
		out, errOut, code := e.run(t, "vm", "list")
		if code == 0 || strings.Contains(out, "FAKE-") || !strings.Contains(errOut, "legacy 2.x") {
			t.Fatalf("%d %q %q", code, out, errOut)
		}
	})
	t.Run("no CLI at all", func(t *testing.T) {
		e := setup(t, h.URL, nil)
		_, errOut, code := e.run(t, "vm", "list")
		if code == 0 || !strings.Contains(errOut, "no Orka CLI found") {
			t.Fatalf("%d %q", code, errOut)
		}
	})
	t.Run("ORKAEE_BACKEND=orka3 forces orka3 even with orka 4", func(t *testing.T) {
		e := setup(t, h.URL, map[string]string{"orka": "4.0.1", "orka3": "3.6.3"})
		e.extra = []string{"ORKAEE_BACKEND=orka3"}
		out, _, _ := e.run(t, "vm", "list")
		if strings.TrimSpace(out) != "FAKE-ORKA3 vm list" {
			t.Fatalf("%q", out)
		}
	})
	t.Run("config backend=orka with legacy orka errors", func(t *testing.T) {
		e := setup(t, h.URL, map[string]string{"orka": "2.8.1", "orka3": "3.6.3"})
		e.run(t, "ee", "config", "set", "backend", "orka")
		_, errOut, code := e.run(t, "vm", "list")
		if code == 0 || !strings.Contains(errOut, "forced to orka") {
			t.Fatalf("%d %q", code, errOut)
		}
	})
	t.Run("orkaee named orka does not recurse", func(t *testing.T) {
		e := setup(t, h.URL, map[string]string{"orka3": "3.6.3"})
		// install a copy of orkaee as bin/orka, first on PATH
		b, _ := os.ReadFile(e.bin)
		os.WriteFile(filepath.Join(e.dir, "bin", "orka"), b, 0o755)
		out, _, code := e.run(t, "vm", "list")
		// the copy is a *different file* (not self), so it would be probed: its
		// `version` output is not a version -> unreadable -> orka3 chosen.
		if code != 0 || strings.TrimSpace(out) != "FAKE-ORKA3 vm list" {
			t.Fatalf("%d %q", code, out)
		}
	})
	t.Run("doctor reports both CLIs", func(t *testing.T) {
		e := setup(t, h.URL, map[string]string{"orka": "4.0.1", "orka3": "3.6.3"})
		out, _, code := e.run(t, "ee", "doctor")
		for _, w := range []string{"found orka", "4.0.1", "found orka3", "3.6.3", "backend", "orka 4.0.1"} {
			if !strings.Contains(out, w) {
				t.Errorf("doctor missing %q:\n%s", w, out)
			}
		}
		if code != 0 {
			t.Errorf("doctor exit %d\n%s", code, out)
		}
	})
}

func TestHarborDownFallsBack(t *testing.T) {
	e := setup(t, "http://127.0.0.1:1", map[string]string{"orka": "4.0.1"})
	out, errOut, code := e.run(t, "vm", "deploy", "-i", "local-image")
	if code != 0 || strings.TrimSpace(out) != "FAKE-ORKA vm deploy -i local-image" || !strings.Contains(errOut, "Harbor lookup skipped") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	_, errOut, code = e.run(t, "image", "list")
	if code == 0 || !strings.Contains(errOut, "--local") {
		t.Fatalf("expected helpful failure: %d %s", code, errOut)
	}
}

func TestBadCredsMessage(t *testing.T) {
	h := fakeHarbor(t)
	defer h.Close()
	e := setup(t, h.URL, map[string]string{"orka": "4.0.1"})
	e.extra = []string{"ORKAEE_HARBOR_USER=bad", "ORKAEE_HARBOR_PASSWORD=bad"}
	_, errOut, _ := e.run(t, "image", "list")
	if !strings.Contains(errOut, "401") {
		t.Fatal(errOut)
	}
}
