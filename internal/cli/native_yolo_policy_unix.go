//go:build !windows

package cli

import (
	"fmt"
	"os"
	"syscall"
)

func secureNativeYoloDirectory(path string, info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm() != 0700 {
		return fmt.Errorf("native YOLO policy directory must be owned by the current user with mode 0700: %s", path)
	}
	return nil
}
