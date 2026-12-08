//go:build unix

package config

import (
	"os"
	"syscall"
)

func preserveFileOwner(file *os.File, existing os.FileInfo) {
	stat, ok := existing.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	// Best-effort: succeeds when run as root (e.g. sudo keeping group llm-router).
	_ = file.Chown(int(stat.Uid), int(stat.Gid))
}
