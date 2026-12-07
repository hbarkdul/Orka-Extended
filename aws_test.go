package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const ecrHost = "123456789012.dkr.ecr.us-east-1.amazonaws.com"

// installAWS puts a fake `aws` CLI on the test PATH. Creating <dir>/aws.fail
// makes `ecr get-login-password` fail like an expired token.
func installAWS(t *testing.T, e *env) {
	script := `#!/bin/sh
D='` + e.dir + `'
case "$*" in
 *"--version"*) echo "aws-cli/2.15.0" ;;
 *"configure list-profiles"*) echo default; echo work ;;
 *"configure get region"*) echo us-east-1 ;;
 *"sts get-caller-identity"*) echo 123456789012 ;;
 *"ecr get-login-password"*)
   if [ -f "$D/aws.fail" ]; then echo "An error occurred (ExpiredToken): The security token included in the request is expired" >&2; exit 255; fi
   echo "ecr-token-abc" ;;
 *"ecr describe-repositories"*) echo '["orka/tahoe","orka/sequoia","other/thing"]' ;;
 *"ecr describe-images"*)
   case "$*" in
     *"--repository-name orka/tahoe "*) echo '{"imageDetails":[{"imageDigest":"sha256:aa","imageTags":["latest","v1"],"imagePushedAt":"2026-10-20T10:00:00+00:00","imageSizeInBytes":1000}]}' ;;
     *"--repository-name orka/sequoia "*) echo '{"imageDetails":[{"imageDigest":"sha256:bb","imageTags":["v2"],"imagePushedAt":1760000000.5,"imageSizeInBytes":2000},{"imageDigest":"sha256:cc","imagePushedAt":"2026-01-01T00:00:00Z"}]}' ;;
     *) echo '{"imageDetails":[]}' ;;
   esac ;;
esac
`
	os.WriteFile(filepath.Join(e.dir, "bin", "aws"), []byte(script), 0o755)
}

func installLaunchctl(t *testing.T, e *env) string {
	log := filepath.Join(e.dir, "launchctl.log")
	os.WriteFile(filepath.Join(e.dir, "bin", "launchctl"), []byte("#!/bin/sh\necho \"$*\" >> '"+log+"'\nexit 0\n"), 0o755)
	e.extra = append(e.extra, "ORKAEE_LAUNCHD=on", "ORKAEE_LAUNCHD_DIR="+filepath.Join(e.dir, "LaunchAgents"))
	return log
}

func ecrEnv(t *testing.T) *env {
	e := setup(t, "", map[string]string{"orka": "4.0.1"})
	e.noCreds = true
	installAWS(t, e)
	return e
}

func configureECR(t *testing.T, e *env, extra ...string) {
	args := append([]string{"aws", "config", "--region", "us-east-1", "--account", "123456789012",
		"--repos", "orka/*", "--namespace", "orka-default,orka-test", "--no-schedule"}, extra...)
	_, errOut, code := e.run(t, args...)
	if code != 0 {
		t.Fatalf("aws config failed %d:\n%s", code, errOut)
	}
}

func lines(path string) []string {
	b, _ := os.ReadFile(path)
	s := strings.TrimSpace(string(b))
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func TestAWSConfigPushesCredentialToEveryNamespace(t *testing.T) {
	e := ecrEnv(t)
	_, errOut, code := e.run(t, "aws", "config", "--region", "us-east-1", "--account", "123456789012",
		"--repos", "orka/*", "--namespace", "orka-default,orka-test", "--no-schedule")
	if code != 0 || !strings.Contains(errOut, "Signed in to "+ecrHost) || !strings.Contains(errOut, "Found 3 tagged images") {
		t.Fatalf("%d\n%s", code, errOut)
	}
	log := lines(filepath.Join(e.dir, "regcred.log"))
	if len(log) != 2 {
		t.Fatalf("want one regcred add per namespace, got %q", log)
	}
	for i, ns := range []string{"orka-default", "orka-test"} {
		want := "registrycredential add https://" + ecrHost + " --username AWS --password-stdin --replace -n " + ns
		if log[i] != want {
			t.Errorf("line %d:\n got %q\nwant %q", i, log[i], want)
		}
	}
	if pw, _ := os.ReadFile(filepath.Join(e.dir, "regcred.stdin")); string(pw) != "ecr-token-abc\n" && string(pw) != "ecr-token-abc" {
		t.Errorf("token not delivered on stdin: %q", pw)
	}
	if strings.Contains(strings.Join(log, " "), "ecr-token-abc") {
		t.Error("token leaked into argv")
	}
	cfg, _ := os.ReadFile(filepath.Join(e.dir, "cfg", "config.json"))
	if !strings.Contains(string(cfg), `"account": "123456789012"`) || strings.Contains(string(cfg), "ecr-token") {
		t.Fatalf("config: %s", cfg)
	}
}

func TestAWSConfigRejectsBadAccountAndExpiredAWS(t *testing.T) {
	e := ecrEnv(t)
	_, errOut, code := e.run(t, "aws", "config", "--region", "us-east-1", "--account", "12345", "--no-schedule")
	if code == 0 || !strings.Contains(errOut, "12-digit") {
		t.Fatalf("%d %s", code, errOut)
	}
	os.WriteFile(filepath.Join(e.dir, "aws.fail"), nil, 0o644)
	_, errOut, code = e.run(t, "aws", "config", "--region", "us-east-1", "--account", "123456789012", "--no-schedule")
	if code == 0 || !strings.Contains(errOut, "credentials have expired") {
		t.Fatalf("expected an actionable expiry message: %d %s", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "cfg", "config.json")); err == nil {
		t.Error("nothing should be saved when AWS validation fails")
	}
}

func TestECRImageListAndShortnameDeploy(t *testing.T) {
	e := ecrEnv(t)
	configureECR(t, e)
	out, _, code := e.run(t, "image", "list")
	for _, w := range []string{"orka/tahoe:latest", "orka/tahoe:v1", "orka/sequoia:v2"} {
		if code != 0 || !strings.Contains(out, w) {
			t.Fatalf("missing %q (%d):\n%s", w, code, out)
		}
	}
	if strings.Contains(out, "other/thing") {
		t.Errorf("repo filter ignored:\n%s", out)
	}
	var rows []Image
	jout, _, _ := e.run(t, "image", "list", "-o", "json")
	if err := json.Unmarshal([]byte(jout), &rows); err != nil || len(rows) != 3 {
		t.Fatalf("%v %d", err, len(rows))
	}
	out, errOut, code := e.run(t, "vm", "deploy", "-i", "tahoe", "-c", "4")
	want := "FAKE-ORKA vm deploy -i " + ecrHost + "/orka/tahoe:latest -c 4"
	if code != 0 || strings.TrimSpace(out) != want {
		t.Fatalf("%d\n got %q\nwant %q\n%s", code, out, want, errOut)
	}
	out, _, _ = e.run(t, "vm", "deploy", "-i", "orka/sequoia:v2")
	if !strings.Contains(out, "-i "+ecrHost+"/orka/sequoia:v2") {
		t.Fatalf("%q", out)
	}
}

func TestDeployRefreshesStaleECRCredentialJustInTime(t *testing.T) {
	e := ecrEnv(t)
	configureECR(t, e) // 2 pushes (2 namespaces), state = fresh
	logPath := filepath.Join(e.dir, "regcred.log")
	n0 := len(lines(logPath))

	e.run(t, "vm", "deploy", "-i", "tahoe")
	if got := len(lines(logPath)); got != n0 {
		t.Fatalf("fresh credential must not be refreshed: %d -> %d", n0, got)
	}

	// age the state to 10h (> default 8h) and deploy again
	st := ecrState{Host: ecrHost, LastRefresh: time.Now().Add(-10 * time.Hour), Expires: time.Now().Add(2 * time.Hour)}
	b, _ := json.Marshal(st)
	statePath := filepath.Join(e.dir, "cache", "ecr-state.json")
	os.WriteFile(statePath, b, 0o600)
	out, errOut, code := e.run(t, "vm", "deploy", "-i", "tahoe")
	if code != 0 || !strings.Contains(out, "FAKE-ORKA vm deploy") || !strings.Contains(errOut, "refreshing") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	if got := len(lines(logPath)); got != n0+2 {
		t.Fatalf("stale credential should be refreshed in both namespaces: %d -> %d", n0, got)
	}
	// ...and a pasted full ECR reference gets the same treatment
	os.WriteFile(statePath, b, 0o600)
	e.run(t, "vm", "deploy", "-i", ecrHost+"/orka/tahoe:v1")
	if got := len(lines(logPath)); got != n0+4 {
		t.Fatalf("full-reference deploy should refresh too: %d", got)
	}
	// opt-out
	os.WriteFile(statePath, b, 0o600)
	e.extra = append(e.extra, "ORKAEE_NO_AUTOREFRESH=1")
	e.run(t, "vm", "deploy", "-i", "tahoe")
	if got := len(lines(logPath)); got != n0+4 {
		t.Fatalf("ORKAEE_NO_AUTOREFRESH ignored: %d", got)
	}
}

func TestDeployContinuesWhenECRRefreshFails(t *testing.T) {
	e := ecrEnv(t)
	configureECR(t, e)
	b, _ := json.Marshal(ecrState{Host: ecrHost, LastRefresh: time.Now().Add(-10 * time.Hour)})
	os.WriteFile(filepath.Join(e.dir, "cache", "ecr-state.json"), b, 0o600)
	os.WriteFile(filepath.Join(e.dir, "aws.fail"), nil, 0o644)
	// the catalog is cached from config time, so resolution still works
	out, errOut, code := e.run(t, "vm", "deploy", "-i", "tahoe")
	if code != 0 || !strings.Contains(out, "FAKE-ORKA vm deploy -i "+ecrHost) || !strings.Contains(errOut, "deploy continues") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
}

func TestAWSLoginAndStatus(t *testing.T) {
	e := ecrEnv(t)
	_, errOut, code := e.run(t, "aws", "login")
	if code == 0 || !strings.Contains(errOut, "aws config") {
		t.Fatalf("login before config: %d %s", code, errOut)
	}
	configureECR(t, e)
	logPath := filepath.Join(e.dir, "regcred.log")
	n0 := len(lines(logPath))
	_, errOut, code = e.run(t, "aws", "login")
	if code != 0 || !strings.Contains(errOut, "refreshed") || len(lines(logPath)) != n0+2 {
		t.Fatalf("%d %s", code, errOut)
	}
	out, _, _ := e.run(t, "aws", "login", "--quiet")
	if !strings.Contains(out, "ECR credential refreshed") {
		t.Fatalf("quiet mode should log one parseable line to stdout: %q", out)
	}
	out, _, code = e.run(t, "aws", "status")
	for _, w := range []string{ecrHost, "orka/*", "orka-default, orka-test", "valid for another 12h", "not installed"} {
		if code != 0 || !strings.Contains(out, w) {
			t.Errorf("status missing %q:\n%s", w, out)
		}
	}
	os.WriteFile(filepath.Join(e.dir, "aws.fail"), nil, 0o644)
	_, errOut, code = e.run(t, "aws", "login", "--quiet")
	if code == 0 || !strings.Contains(errOut, "FAILED") {
		t.Fatalf("a failing scheduled run must exit non-zero and say so: %d %s", code, errOut)
	}
}

func TestScheduleInstallUninstall(t *testing.T) {
	e := ecrEnv(t)
	lctl := installLaunchctl(t, e)
	configureECR(t, e)
	_, errOut, code := e.run(t, "aws", "schedule", "install", "--every", "4h")
	if code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	plist := filepath.Join(e.dir, "LaunchAgents", launchLabel+".plist")
	b, err := os.ReadFile(plist)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"<integer>14400</integer>", "<string>aws</string>", "<string>login</string>", "<string>--quiet</string>",
		"<key>RunAtLoad</key><true/>", filepath.Join(e.dir, "bin")} {
		if !strings.Contains(string(b), w) {
			t.Errorf("plist missing %q:\n%s", w, b)
		}
	}
	log := strings.Join(lines(lctl), "\n")
	if !strings.Contains(log, "bootstrap gui/") || !strings.Contains(log, launchLabel+".plist") {
		t.Errorf("launchctl bootstrap not called:\n%s", log)
	}
	out, _, _ := e.run(t, "aws", "schedule", "status")
	if !strings.Contains(out, "every 4h0m0s") {
		t.Errorf("status: %q", out)
	}
	_, errOut, code = e.run(t, "aws", "schedule", "install", "--every", "12h")
	if code == 0 || !strings.Contains(errOut, "between 1m and 11h") {
		t.Errorf("12h interval must be refused (tokens last 12h): %d %s", code, errOut)
	}
	_, _, code = e.run(t, "aws", "schedule", "uninstall")
	if _, err := os.Stat(plist); err == nil || code != 0 {
		t.Errorf("uninstall left the plist (%d)", code)
	}
	if !strings.Contains(strings.Join(lines(lctl), "\n"), "bootout gui/") {
		t.Error("launchctl bootout not called")
	}
}

func TestECROnlyNeverTouchesHarborAndDoctorWorks(t *testing.T) {
	e := ecrEnv(t)
	configureECR(t, e)
	out, errOut, code := e.run(t, "ee", "doctor")
	if code != 0 || !strings.Contains(out, "ecr catalog") || strings.Contains(out, "harbor") || strings.Contains(errOut, "Harbor") {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
	out, _, _ = e.run(t, "ee", "doctor")
	if !strings.Contains(out, "ecr credential in Orka") {
		t.Errorf("doctor should report credential age:\n%s", out)
	}
}

func TestHarborAndECRMerge(t *testing.T) {
	h := fakeHarbor(t)
	defer h.Close()
	e := ecrEnv(t)
	configureECR(t, e)
	e.harbor = h.URL
	e.noCreds = false
	out, _, code := e.run(t, "image", "list", "--refresh")
	if code != 0 || !strings.Contains(out, "orka/tahoe:latest") || !strings.Contains(out, "sequoia:v2") ||
		!strings.Contains(out, "acme/xcode16:latest") {
		t.Fatalf("both registries should be listed (%d):\n%s", code, out)
	}
	// one source down: the other still answers, with a warning
	e.harbor = "http://127.0.0.1:1"
	out, errOut, code := e.run(t, "image", "list", "--refresh")
	if code != 0 || !strings.Contains(out, "orka/tahoe:latest") || !strings.Contains(errOut, "warning") {
		t.Fatalf("%d\n%s\n%s", code, out, errOut)
	}
}

func TestECRRepoFilter(t *testing.T) {
	e := &ECRConfig{Repos: []string{"orka/*", "exact", "team/"}}
	for name, want := range map[string]bool{"orka/a": true, "orka": false, "exact": true, "exact2": false, "team/x/y": true, "other": false} {
		if e.wantsRepo(name) != want {
			t.Errorf("wantsRepo(%q) = %v", name, !want)
		}
	}
	if !(&ECRConfig{}).wantsRepo("anything") {
		t.Error("empty filter means all")
	}
	if (&ECRConfig{Account: "1", Region: "cn-north-1"}).Host() != "1.dkr.ecr.cn-north-1.amazonaws.com.cn" {
		t.Error("china partition host")
	}
}
