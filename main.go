package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

var version = "dev"

func debugf(format string, a ...any) {
	if os.Getenv("ORKAEE_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "orkaee[debug]: "+format+"\n", a...)
	}
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	cfg, err := loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "orkaee: bad config %s: %v\n", configPath(), err)
		return 1
	}

	// orkaee's own commands. "override" is top-level as requested; everything
	// else lives under "ee" so it can never shadow an orka3 command.
	if len(args) > 0 {
		switch args[0] {
		case "override":
			return cmdOverride(cfg, args[1:])
		case "ee":
			return cmdEE(cfg, args[1:])
		}
	}

	path, end := commandPath(args)
	rest := args[end:]
	pre := args[:end]
	ns := namespaceOf(args)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rc := &runCtx{ctx: ctx, cfg: cfg, ns: ns, out: os.Stdout, err: os.Stderr}

	// 1. User script overrides (two-word match wins over one-word).
	if script, key := findScriptOverride(cfg, path); script != "" {
		debugf("script override %q -> %s", key, script)
		cancel()
		return runScript(cfg, key, script, args)
	}

	// 2. The built-in `aws` command group (not an Orka command, so it never shadows one).
	if len(path) > 0 && path[0] == "aws" {
		cancel()
		return cmdAWS(cfg, path, rest)
	}

	// 3. Built-in overrides.
	for n := len(path); n >= 1; n-- {
		key := strings.Join(path[:n], " ")
		for _, b := range builtins {
			if b.name != key || cfg.builtinDisabled(b.name) {
				continue
			}
			if n < len(path) && n != len(strings.Fields(b.name)) {
				continue
			}
			handled, newRest, err := b.run(rc, rest)
			if err != nil {
				fmt.Fprintln(os.Stderr, "orkaee:", err)
				return 1
			}
			if handled {
				return 0
			}
			rest = newRest
			args = append(append([]string(nil), pre...), rest...)
			goto passthrough
		}
	}

passthrough:
	cancel()
	bin, err := findOrka3(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "orkaee:", err)
		return 127
	}
	debugf("exec %s %v", bin, args)
	err = execReplace(bin, args)
	fmt.Fprintf(os.Stderr, "orkaee: exec %s: %v\n", filepath.Base(bin), err)
	return 126
}

// namespaceOf pulls -n/--namespace out of the arg list (for secret lookup).
func namespaceOf(args []string) string {
	v, _, _, _ := flagValue(args, "-n", "--namespace")
	return v
}

// runOrka3 runs the real binary as a child (used by script overrides' helpers).
func runOrka3(cfg *Config, args ...string) error {
	bin, err := findOrka3(cfg)
	if err != nil {
		return err
	}
	c := exec.Command(bin, args...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return c.Run()
}
