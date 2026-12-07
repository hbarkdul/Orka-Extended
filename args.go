package main

import "strings"

// Command aliases -> canonical name, so "orka3 images ls" style invocations
// are matched the same way as "orka3 image list".
var aliases = map[string]string{
	"images": "image", "img": "image",
	"vmc": "vm-config", "vmconfig": "vm-config", "vm-configs": "vm-config",
	"regcred": "registrycredential", "regcreds": "registrycredential",
	"registrycredentials": "registrycredential",
	"ls":                  "list",
}

// Flags that take a separate value token. Needed so that
// `orka3 -n foo vm deploy` doesn't mistake "foo" for a subcommand.
var valueFlags = map[string]bool{
	"-n": true, "--namespace": true,
	"-i": true, "--image": true,
	"-o": true, "--output": true,
	"-c": true, "--cpu": true,
	"-m": true, "--memory": true,
	"--config": true, "--node": true, "--tag": true, "--scheduler": true,
	"--timeout": true, "--iso": true, "--metadata": true,
	"-p": true, "--ports": true, "--system-serial": true,
	"--display-dpi": true, "--display-width": true, "--display-height": true,
	"--username": true, "--password": true, "--project": true,
}

// commandPath returns the canonical command path (at most two words, e.g.
// ["vm","deploy"]) and the index in args where the path ended.
func commandPath(args []string) (path []string, end int) {
	for i := 0; i < len(args) && len(path) < 2; i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			if valueFlags[a] && !strings.Contains(a, "=") {
				i++
			}
			continue
		}
		if c, ok := aliases[a]; ok {
			a = c
		}
		path = append(path, a)
		end = i + 1
	}
	return
}

// flagValue finds a flag's value in args (supports "-i v", "-i=v", "--image v",
// "--image=v"). Returns the value, the index of the value token, and whether
// the flag used the joined "=" form.
func flagValue(args []string, names ...string) (val string, idx int, joined bool, ok bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		for _, n := range names {
			if a == n && i+1 < len(args) {
				return args[i+1], i + 1, false, true
			}
			if strings.HasPrefix(a, n+"=") {
				return strings.TrimPrefix(a, n+"="), i, true, true
			}
		}
	}
	return "", -1, false, false
}

// replaceFlagValue returns a copy of args with the flag value replaced.
func replaceFlagValue(args []string, idx int, joined bool, newVal string) []string {
	out := append([]string(nil), args...)
	if joined {
		eq := strings.Index(out[idx], "=")
		out[idx] = out[idx][:eq+1] + newVal
	} else {
		out[idx] = newVal
	}
	return out
}

// popBoolFlag removes a bare boolean flag and reports whether it was present.
func popBoolFlag(args []string, names ...string) ([]string, bool) {
	found := false
	out := make([]string, 0, len(args))
	for _, a := range args {
		hit := false
		for _, n := range names {
			if a == n || a == n+"=true" {
				hit = true
			}
		}
		if hit {
			found = true
			continue
		}
		out = append(out, a)
	}
	return out, found
}

// popValueFlag removes a value flag (both forms) and returns its value.
func popValueFlag(args []string, names ...string) ([]string, string, bool) {
	v, idx, joined, ok := flagValue(args, names...)
	if !ok {
		return args, "", false
	}
	out := make([]string, 0, len(args))
	for i, a := range args {
		if i == idx || (!joined && i == idx-1) {
			continue
		}
		out = append(out, a)
	}
	return out, v, true
}
