package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeSecurity emulates the bits of macOS `security` that orkaee uses.
func fakeSecurity(t *testing.T, e *env) string {
	store := filepath.Join(e.dir, "keychain")
	os.MkdirAll(store, 0o755)
	script := `#!/bin/sh
S='` + store + `'
case "$1" in
  -i) read -r line
      acct=$(printf '%s' "$line" | sed -n 's/.* -a "\([^"]*\)".*/\1/p')
      pw=$(printf '%s' "$line" | sed -n 's/.* -w \([^ ]*\)$/\1/p')
      printf '%s' "$pw" > "$S/$acct" ;;
  find-generic-password) while [ $# -gt 0 ]; do [ "$1" = -a ] && acct=$2; shift; done
      [ -f "$S/$acct" ] && cat "$S/$acct" && exit 0; exit 44 ;;
  delete-generic-password) while [ $# -gt 0 ]; do [ "$1" = -a ] && acct=$2; shift; done
      rm -f "$S/$acct" ;;
esac
`
	os.WriteFile(filepath.Join(e.dir, "bin", "security"), []byte(script), 0o755)
	return store
}

func TestSetupFlagDrivenConfigStore(t *testing.T) {
	h := fakeHarbor(t)
	defer h.Close()
	e := setup(t, "", map[string]string{"orka": "4.0.1"})
	e.noCreds = true
	e.stdin = "s3cret\n"
	out, errOut, code := e.run(t, "ee", "setup", "--url", h.URL, "--username", "robot$orka", "--password-stdin", "--store", "config", "--no-orka")
	if code != 0 || !strings.Contains(errOut, "Logged in") || !strings.Contains(errOut, "Found 4 tagged images") {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	// cached creds now work with no env at all
	e.stdin = ""
	out, _, code = e.run(t, "image", "list")
	if code != 0 || !strings.Contains(out, "tahoe-golden-image:latest") {
		t.Fatalf("%d %q", code, out)
	}
	cfg, _ := os.ReadFile(filepath.Join(e.dir, "cfg", "config.json"))
	if !strings.Contains(string(cfg), h.URL) {
		t.Fatalf("url not saved: %s", cfg)
	}
	if st, _ := os.Stat(filepath.Join(e.dir, "cfg", "config.json")); st.Mode().Perm() != 0o600 {
		t.Errorf("config mode %v", st.Mode().Perm())
	}
	// logout wipes them
	e.run(t, "ee", "logout")
	_, errOut, code = e.run(t, "image", "list")
	if code == 0 || !strings.Contains(errOut, "orkaee ee setup") {
		t.Fatalf("after logout: %d %s", code, errOut)
	}
}

func TestSetupKeychainAndRegcred(t *testing.T) {
	h := fakeHarbor(t)
	defer h.Close()
	e := setup(t, "", map[string]string{"orka": "4.0.1"})
	e.noCreds = true
	store := fakeSecurity(t, e)
	e.extra = []string{"ORKAEE_KEYCHAIN=on"}
	e.stdin = "s3cret\n"
	_, errOut, code := e.run(t, "ee", "setup", "--url", h.URL, "--username", "robot$orka", "--password-stdin", "--yes", "-n", "orka-test")
	if code != 0 || !strings.Contains(errOut, "macOS Keychain") || !strings.Contains(errOut, "added to Orka") {
		t.Fatalf("%d\n%s", code, errOut)
	}
	host := strings.TrimPrefix(h.URL, "http://")
	if _, err := os.Stat(filepath.Join(store, host)); err != nil {
		t.Fatalf("keychain item missing: %v", err)
	}
	// password must NOT be in the config file when the keychain is used
	cfg, _ := os.ReadFile(filepath.Join(e.dir, "cfg", "config.json"))
	if strings.Contains(string(cfg), "s3cret") {
		t.Fatalf("password leaked into config: %s", cfg)
	}
	// regcred add got the password on stdin, not argv
	args, _ := os.ReadFile(filepath.Join(e.dir, "regcred.args"))
	pw, _ := os.ReadFile(filepath.Join(e.dir, "regcred.stdin"))
	if strings.Contains(string(args), "s3cret") || string(pw) != "s3cret" ||
		!strings.Contains(string(args), "--password-stdin") || !strings.Contains(string(args), "-n orka-test") {
		t.Fatalf("regcred args=%q stdin=%q", args, pw)
	}
	// and later runs read it from the keychain
	e.stdin = ""
	out, _, code := e.run(t, "image", "list")
	if code != 0 || !strings.Contains(out, "sequoia:v2") {
		t.Fatalf("%d %q", code, out)
	}
	e.run(t, "ee", "logout")
	if _, err := os.Stat(filepath.Join(store, host)); err == nil {
		t.Error("logout left the keychain item")
	}
}

func TestSetupRejectsBadPassword(t *testing.T) {
	h := fakeHarbor(t)
	defer h.Close()
	e := setup(t, "", map[string]string{"orka": "4.0.1"})
	e.noCreds = true
	e.stdin = "wrong\n"
	_, errOut, code := e.run(t, "ee", "setup", "--url", h.URL, "--username", "robot$orka", "--password-stdin", "--store", "config", "--no-orka")
	if code == 0 || !strings.Contains(errOut, "rejected") {
		t.Fatalf("%d %s", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "cfg", "config.json")); err == nil {
		t.Error("nothing should be saved after a failed login")
	}
}

// First run, interactive: answers are piped in (ORKAEE_PROMPT_STDIN) in the order
// asked: offer -> URL -> user -> password -> add to Orka?
func TestFirstRunOfferWalksThroughSetup(t *testing.T) {
	h := fakeHarbor(t)
	defer h.Close()
	e := setup(t, "", map[string]string{"orka": "4.0.1"})
	e.noCreds = true
	fakeSecurity(t, e)
	e.extra = []string{"ORKAEE_KEYCHAIN=on", "ORKAEE_PROMPT_STDIN=1", "ORKAEE_NO_PROMPT="}
	e.stdin = strings.Join([]string{"y", h.URL, "robot$orka", "s3cret", "y"}, "\n") + "\n"
	out, errOut, code := e.run(t, "image", "list")
	if code != 0 || !strings.Contains(out, "tahoe-golden-image:latest") {
		t.Fatalf("%d\nout=%s\nerr=%s", code, out, errOut)
	}
	for _, w := range []string{"Set up Harbor access now?", "Logged in", "macOS Keychain", "added to Orka"} {
		if !strings.Contains(errOut, w) {
			t.Errorf("missing %q in:\n%s", w, errOut)
		}
	}
}

func TestDeclineIsRememberedForDeploy(t *testing.T) {
	e := setup(t, "", map[string]string{"orka": "4.0.1"})
	e.noCreds = true
	e.extra = []string{"ORKAEE_PROMPT_STDIN=1", "ORKAEE_NO_PROMPT="}
	e.stdin = "n\n"
	out, errOut, code := e.run(t, "vm", "deploy", "-i", "local-image")
	if code != 0 || !strings.Contains(out, "FAKE-ORKA vm deploy -i local-image") || !strings.Contains(errOut, "Set up Harbor access now?") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	// second time: no prompt at all
	e.stdin = ""
	out, errOut, code = e.run(t, "vm", "deploy", "-i", "local-image")
	if code != 0 || strings.Contains(errOut, "Set up Harbor") || !strings.Contains(out, "FAKE-ORKA vm deploy -i local-image") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
}
