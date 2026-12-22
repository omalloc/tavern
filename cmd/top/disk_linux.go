package main

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func (s *diskSampler) device(path string) string {
	var st unix.Stat_t
	if unix.Stat(path, &st) != nil {
		return ""
	}
	// Resolve the kernel name even for bind mounts and /dev/mapper aliases.
	dev := fmt.Sprintf("/sys/dev/block/%d:%d", unix.Major(st.Dev), unix.Minor(st.Dev))
	target, err := os.Readlink(dev)
	if err != nil {
		return ""
	}
	if _, err := os.Stat(dev + "/partition"); err == nil {
		target = filepath.Dir(target)
	}
	return filepath.Base(target)
}
