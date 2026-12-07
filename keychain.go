package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// Harbor credentials are cached in the macOS login Keychain (service
// "orkaee-harbor", account = registry host). The secret is base64("user:pass").
// ORKAEE_KEYCHAIN=off disables it; ORKAEE_KEYCHAIN=on forces it on non-macOS
// (used by tests with a fake `security`).
const keychainService = "orkaee-harbor"

func keychainAvailable() bool {
	switch os.Getenv("ORKAEE_KEYCHAIN") {
	case "off":
		return false
	case "on":
		return true
	}
	if runtime.GOOS != "darwin" {
		return false
	}
	_, err := exec.LookPath("security")
	return err == nil
}

func credsFromKeychain(host string) (*Creds, error) {
	if !keychainAvailable() {
		return nil, errors.New("keychain unavailable")
	}
	out, err := exec.Command("security", "find-generic-password", "-s", keychainService, "-a", host, "-w").Output()
	if err != nil {
		return nil, fmt.Errorf("no keychain item for %s", host)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(out)))
	if err != nil {
		return nil, err
	}
	u, p, ok := strings.Cut(string(raw), ":")
	if !ok || u == "" {
		return nil, errors.New("malformed keychain item")
	}
	return &Creds{User: u, Pass: p, Source: "macOS Keychain (" + keychainService + ")"}, nil
}

// saveKeychain stores the credential. The secret is fed to `security -i` on
// stdin so it never appears in the process list.
func saveKeychain(host, user, pass string) error {
	if !keychainAvailable() {
		return errors.New("keychain unavailable")
	}
	secret := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
	cmdline := fmt.Sprintf("add-generic-password -U -s %s -a %q -l %q -w %s\n",
		keychainService, host, "orkaee Harbor ("+host+")", secret)
	c := exec.Command("security", "-i")
	c.Stdin = strings.NewReader(cmdline)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	if out, err := c.Output(); err != nil {
		return fmt.Errorf("security: %v %s%s", err, out, stderr.String())
	}
	return nil
}

func deleteKeychain(host string) error {
	if !keychainAvailable() {
		return errors.New("keychain unavailable")
	}
	return exec.Command("security", "delete-generic-password", "-s", keychainService, "-a", host).Run()
}
