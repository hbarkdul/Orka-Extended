package main

import (
	"reflect"
	"testing"
)

func TestCommandPath(t *testing.T) {
	cases := []struct {
		in   []string
		want []string
	}{
		{[]string{"vm", "deploy", "-i", "x"}, []string{"vm", "deploy"}},
		{[]string{"-n", "foo", "vm", "deploy"}, []string{"vm", "deploy"}},
		{[]string{"img", "ls"}, []string{"image", "list"}},
		{[]string{"images", "list", "-o", "json"}, []string{"image", "list"}},
		{[]string{"vmc", "create", "x"}, []string{"vm-config", "create"}},
		{[]string{"version"}, []string{"version"}},
		{nil, nil},
	}
	for _, c := range cases {
		got, _ := commandPath(c.in)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("commandPath(%v)=%v want %v", c.in, got, c.want)
		}
	}
}

func TestFlagValueForms(t *testing.T) {
	for _, args := range [][]string{{"-i", "a"}, {"--image", "a"}, {"-i=a"}, {"--image=a"}} {
		v, idx, joined, ok := flagValue(args, "-i", "--image")
		if !ok || v != "a" {
			t.Fatalf("%v: %v %v", args, v, ok)
		}
		out := replaceFlagValue(args, idx, joined, "b")
		v2, _, _, _ := flagValue(out, "-i", "--image")
		if v2 != "b" {
			t.Errorf("%v -> %v", args, out)
		}
	}
}

var testImgs = []Image{
	{Project: "library", Repo: "tahoe-golden-image", Tag: "latest", Ref: "h/library/tahoe-golden-image:latest"},
	{Project: "library", Repo: "tahoe-golden-image", Tag: "v1", Ref: "h/library/tahoe-golden-image:v1"},
	{Project: "library", Repo: "sequoia", Tag: "v2", Ref: "h/library/sequoia:v2"},
	{Project: "library", Repo: "sequoia", Tag: "v3", Ref: "h/library/sequoia:v3"},
	{Project: "custom", Repo: "acme/xcode16", Tag: "latest", Ref: "h/custom/acme/xcode16:latest"},
	{Project: "curated", Repo: "xcode16", Tag: "latest", Ref: "h/curated/xcode16:latest"},
	{Project: "library", Repo: "xcode16", Tag: "latest", Ref: "h/library/xcode16:latest"},
	{Project: "custom", Repo: "acme/only-nested", Tag: "latest", Ref: "h/custom/acme/only-nested:latest"},
}

func TestResolve(t *testing.T) {
	ok := map[string]string{
		"tahoe-golden-image":         "h/library/tahoe-golden-image:latest",
		"tahoe-golden-image:v1":      "h/library/tahoe-golden-image:v1",
		"library/tahoe-golden-image": "h/library/tahoe-golden-image:latest",
		"sequoia:v3":                 "h/library/sequoia:v3",
		"custom/acme/xcode16":        "h/custom/acme/xcode16:latest",
		"curated/xcode16:latest":     "h/curated/xcode16:latest",
		"only-nested":                "h/custom/acme/only-nested:latest", // basename match
	}
	for in, want := range ok {
		im, err := resolveShortName(testImgs, in)
		if err != nil || im == nil || im.Ref != want {
			t.Errorf("%s -> %v %v, want %s", in, im, err, want)
		}
	}
	for _, in := range []string{"xcode16", "sequoia", "sequoia:v9", "tahoe-golden-image:nope"} {
		if _, err := resolveShortName(testImgs, in); err == nil {
			t.Errorf("%s: expected error", in)
		}
	}
	for _, in := range []string{"", "nothere", "harbor.x.app/library/a:latest", "10.0.0.1:5000/a/b:c", "localhost/a:b"} {
		if im, err := resolveShortName(testImgs, in); im != nil || err != nil {
			t.Errorf("%q should pass through, got %v %v", in, im, err)
		}
	}
}

func TestParseVersionOutput(t *testing.T) {
	cases := []struct {
		in      string
		a, b, c int
		ok      bool
	}{
		{"Client Version: v4.0.1-abc123\nWarning: could not fetch API version", 4, 0, 1, true},
		{"Client Version: v3.6.3-c8fe8aed\n", 3, 6, 3, true},
		{"Warning: noise 9.9.9\nClient Version: v4.1.0\n", 4, 1, 0, true}, // prefers the labelled line
		{"orka version 2.8.1", 2, 8, 1, true},                             // legacy fallback token
		{"command not found", 0, 0, 0, false},
		{"", 0, 0, 0, false},
	}
	for _, c := range cases {
		a, b, cc, ok := parseVersionOutput(c.in)
		if a != c.a || b != c.b || cc != c.c || ok != c.ok {
			t.Errorf("%q -> %d.%d.%d %v", c.in, a, b, cc, ok)
		}
	}
}

func pr(name string, maj, min int) *Probe {
	return &Probe{Name: name, Path: "/bin/" + name, Major: maj, Minor: min, Parsed: true}
}

func TestChooseBackend(t *testing.T) {
	bad := &Probe{Name: "orka", Path: "/bin/orka"} // unparsed
	cases := []struct {
		name        string
		orka, orka3 *Probe
		force       string
		want        string // backend name, "" = error
	}{
		{"orka4 only", pr("orka", 4, 0), nil, "", "orka"},
		{"orka4 beats orka3", pr("orka", 4, 0), pr("orka3", 3, 6), "", "orka"},
		{"orka3 only", nil, pr("orka3", 3, 6), "", "orka3"},
		{"legacy orka2 + orka3 -> orka3", pr("orka", 2, 8), pr("orka3", 3, 6), "", "orka3"},
		{"legacy orka2 alone -> error", pr("orka", 2, 8), nil, "", ""},
		{"unreadable orka alone -> error", bad, nil, "", ""},
		{"unreadable orka + orka3 -> orka3", bad, pr("orka3", 3, 6), "", "orka3"},
		{"nothing -> error", nil, nil, "", ""},
		{"orka 3.x named orka, no orka3", pr("orka", 3, 9), nil, "", "orka"},
		{"force orka3 over orka4", pr("orka", 4, 0), pr("orka3", 3, 6), "orka3", "orka3"},
		{"force orka but legacy", pr("orka", 2, 8), pr("orka3", 3, 6), "orka", ""},
		{"force orka ok", pr("orka", 4, 0), pr("orka3", 3, 6), "orka", "orka"},
		{"bogus force", pr("orka", 4, 0), nil, "zzz", ""},
	}
	for _, c := range cases {
		got, err := chooseBackend(c.orka, c.orka3, c.force)
		switch {
		case c.want == "" && err == nil:
			t.Errorf("%s: expected error, got %s", c.name, got.Name)
		case c.want != "" && (err != nil || got.Name != c.want):
			t.Errorf("%s: got %v %v want %s", c.name, got, err, c.want)
		}
	}
	_, err := chooseBackend(pr("orka", 2, 8), nil, "")
	if err == nil || !contains([]string{err.Error()}, err.Error()) || !stringsContains(err.Error(), "legacy 2.x") {
		t.Errorf("legacy error should say why: %v", err)
	}
}

func stringsContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
