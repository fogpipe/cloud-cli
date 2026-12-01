//go:build !windows

package cli

import (
	"os"
	"syscall"
)

const executableSuffix = ""

func lockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
}

func replaceExecutable(src, dst string) error {
	return os.Rename(src, dst)
}
