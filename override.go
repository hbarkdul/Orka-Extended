package main

import (
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"syscall"
)

func syscallEnv() []string { return os.Environ() }

// findScriptOverride matches the longest registered command prefix.
func findScriptOverride(cfg *Config, path []string) (script, key string) {
	for n := len(path); n >= 1; n-- {
		k := strings.Join(path[:n], " ")
		if s, ok := cfg.Overrides[k]; ok {
			return s, k
		}
	}
	return "", ""
}

// runScript executes an override. The script receives the *original* orka3
// arguments (everything the user typed) as argv, with:
//
//	ORKA3_BIN          path to the real CLI (orka or orka3) (call it to "fall through")
//	ORKAEE_COMMAND     the matched override key, e.g. "image list"
//	ORKAEE_HARBOR_URL  the configured Harbor URL (if any)
//
// `script` is a file path if it exists, otherwise an inline shell snippet.
func runScript(cfg *Config, key, script string, args []string) int {
	bin, _ := findOrka3(cfg)
	env := append(os.Environ(), "ORKA3_BIN="+bin, "ORKA_BIN="+bin, "ORKAEE_COMMAND="+key)
	if cfg.Harbor.URL != "" {
		env = append(env, "ORKAEE_HARBOR_URL="+cfg.Harbor.URL)
	}
	var c *exec.Cmd
	if st, err := os.Stat(script); err == nil && !st.IsDir() {
		if st.Mode()&0o111 != 0 {
			c = exec.Command(script, args...)
		} else {
			c = exec.Command("sh", append([]string{script}, args...)...)
		}
	} else {
		c = exec.Command("sh", append([]string{"-c", script, "orkaee"}, args...)...)
	}
	c.Env = env
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok {
				return ws.ExitStatus()
			}
		}
		fmt.Fprintln(os.Stderr, "orkaee: override failed:", err)
		return 1
	}
	return 0
}

// cmdOverride implements:
//
//	orkaee override <command> [<subcommand>] <script-or-inline-command>
//	orkaee override list
//	orkaee override rm <command> [<subcommand>]
func cmdOverride(cfg *Config, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(overrideHelp)
		return 0
	}
	switch args[0] {
	case "list", "ls":
		fmt.Println("BUILT-IN")
		for _, b := range builtins {
			state := "on"
			if cfg.builtinDisabled(b.name) {
				state = "off"
			}
			fmt.Printf("  %-18s [%s]  %s\n", b.name, state, b.desc)
		}
		fmt.Println("SCRIPTS")
		if len(cfg.Overrides) == 0 {
			fmt.Println("  (none)")
		}
		keys := make([]string, 0, len(cfg.Overrides))
		for k := range cfg.Overrides {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Printf("  %-18s -> %s\n", k, cfg.Overrides[k])
		}
		return 0
	case "rm", "remove", "delete":
		key := strings.Join(args[1:], " ")
		if _, ok := cfg.Overrides[key]; !ok {
			fmt.Fprintf(os.Stderr, "orkaee: no script override for %q\n", key)
			return 1
		}
		delete(cfg.Overrides, key)
		return save(cfg)
	case "disable", "enable":
		key := strings.Join(args[1:], " ")
		found := false
		for _, b := range builtins {
			found = found || b.name == key
		}
		if !found {
			fmt.Fprintf(os.Stderr, "orkaee: no built-in override %q (see `orkaee override list`)\n", key)
			return 1
		}
		var keep []string
		for _, d := range cfg.DisabledBuiltins {
			if d != key {
				keep = append(keep, d)
			}
		}
		if args[0] == "disable" {
			keep = append(keep, key)
		}
		cfg.DisabledBuiltins = keep
		return save(cfg)
	}

	// orkaee override <command> [<subcommand>] <script>
	if len(args) < 2 || len(args) > 3 {
		fmt.Fprint(os.Stderr, overrideHelp)
		return 2
	}
	script := args[len(args)-1]
	key := strings.Join(args[:len(args)-1], " ")
	path, _ := commandPath(args[:len(args)-1]) // canonicalise aliases (img -> image)
	key = strings.Join(path, " ")
	if _, err := os.Stat(script); err != nil && !strings.ContainsAny(script, " ;|&$") {
		fmt.Fprintf(os.Stderr, "orkaee: warning: %q is not an existing file; storing it as an inline command\n", script)
	}
	if st, err := os.Stat(script); err == nil {
		if abs, err := absPath(script); err == nil {
			script = abs
		}
		_ = st
	}
	cfg.Overrides[key] = script
	if rc := save(cfg); rc != 0 {
		return rc
	}
	fmt.Printf("override set: orka3 %s -> %s\n", key, script)
	return 0
}

func save(cfg *Config) int {
	if err := cfg.save(); err != nil {
		fmt.Fprintln(os.Stderr, "orkaee:", err)
		return 1
	}
	return 0
}

const overrideHelp = `orkaee override — replace any orka3 command with your own script

  orkaee override <command> [<subcommand>] <script>   register an override
  orkaee override list                                show built-in and script overrides
  orkaee override rm <command> [<subcommand>]         remove a script override
  orkaee override disable|enable "<built-in name>"    switch a built-in off/on

<script> is a file (executable, or run with sh) or an inline shell snippet.
It is called with the original orka3 arguments as argv and these variables:
  ORKA3_BIN        the real orka3 (call it to fall through)
  ORKAEE_COMMAND   the override key that matched, e.g. "image list"

Examples:
  orkaee override image list ./harbor-images.sh
  orkaee override vm delete 'echo "refusing"; exit 1'
  orkaee override vm list 'exec "$ORKA3_BIN" vm list -o wide "$@"'

Anything without an override is exec'd straight through to orka3.
`
