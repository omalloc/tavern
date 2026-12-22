package main

import (
	"context"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func (s *diskSampler) device(path string) string {
	var st unix.Statfs_t
	if unix.Statfs(path, &st) != nil {
		return ""
	}
	vol := unix.ByteSliceToString(st.Mntfromname[:])
	if !strings.HasPrefix(vol, "/dev/disk") {
		return ""
	}
	if name, ok := s.stores[vol]; ok {
		return name
	}
	// gopsutil reports whole drives, while APFS mounts use virtual volume IDs.
	store := vol
	if unix.ByteSliceToString(st.Fstypename[:]) == "apfs" {
		ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
		defer cancel()
		info, err := exec.CommandContext(ctx, "/usr/sbin/diskutil", "info", vol).Output()
		if err != nil {
			return ""
		}
		_, rest, ok := strings.Cut(string(info), "APFS Physical Store:")
		if !ok {
			return ""
		}
		store, _, _ = strings.Cut(rest, "\n")
	}
	id, ok := strings.CutPrefix(strings.TrimPrefix(strings.TrimSpace(store), "/dev/"), "disk")
	if !ok {
		return ""
	}
	id, _, _ = strings.Cut(id, "s")
	if s.stores == nil {
		s.stores = make(map[string]string)
	}
	s.stores[vol] = "disk" + id
	return s.stores[vol]
}
