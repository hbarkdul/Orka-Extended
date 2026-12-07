//go:build unix

package main

import (
	"path/filepath"
	"syscall"
)

// execReplace replaces the current process with the real CLI (orka or orka3),
// so TTY handling, signals and exit codes are exactly its own. argv[0] is the
// binary's own name so its usage text says "orka ..." or "orka3 ...".
func execReplace(bin string, args []string) error {
	return syscall.Exec(bin, append([]string{filepath.Base(bin)}, args...), syscallEnv())
}
