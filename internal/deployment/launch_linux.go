// Copyright 2023 Paolo Fabio Zaino
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build linux

package deployment

import (
	"fmt"
	"os"
	"syscall"
)

const (
	linuxFGetFD = 1
	linuxFSetFD = 2
)

func ownerUID() int { return os.Geteuid() }

func fileOwner(info os.FileInfo) (int, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return 0, false
	}
	return int(stat.Uid), true
}

// openNoCloexec opens the lock file without O_CLOEXEC so the descriptor can be
// inherited across syscall.Exec for the lifetime of the RBee process. Linux
// syscall.Open uses openat without O_CLOEXEC on this Go release; clearCloseOnExec
// also enforces that flag state explicitly before exec.
func openNoCloexec(path string) (int, error) {
	fd, err := syscall.Open(path, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return -1, err
	}
	return fd, nil
}

func clearCloseOnExec(fd int) error {
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), linuxFSetFD, 0); errno != 0 {
		return errno
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), linuxFGetFD, 0); errno != 0 {
		return errno
	}
	return nil
}

// Launch validates the canonical display and acquires a non-blocking exclusive
// flock on the protected per-display lock file, then execs RBee with the lock
// descriptor inherited and held for the process lifetime. A second launch for
// the same display fails even with a different port or credentials.
func Launch(opts LaunchOptions) error {
	prepared, err := PrepareLaunch(opts)
	if err != nil {
		return err
	}
	fd, err := openNoCloexec(prepared.LockPath)
	if err != nil {
		return fmt.Errorf("open display lock: %w", err)
	}
	if err := clearCloseOnExec(fd); err != nil {
		_ = syscall.Close(fd)
		return fmt.Errorf("prepare inherited display lock descriptor: %w", err)
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = syscall.Close(fd)
		if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
			return fmt.Errorf("%w: %s", ErrDisplayOwned, prepared.CanonicalDisplay)
		}
		return fmt.Errorf("acquire display lock: %w", err)
	}
	var fdStat syscall.Stat_t
	if err := syscall.Fstat(fd, &fdStat); err != nil {
		_ = syscall.Close(fd)
		return fmt.Errorf("stat display lock descriptor: %w", err)
	}
	info, err := os.Lstat(prepared.LockPath)
	if err != nil {
		_ = syscall.Close(fd)
		return fmt.Errorf("stat display lock path: %w", err)
	}
	pathStat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || pathStat == nil {
		_ = syscall.Close(fd)
		return fmt.Errorf("display lock path metadata unavailable")
	}
	if fdStat.Dev != pathStat.Dev || fdStat.Ino != pathStat.Ino {
		_ = syscall.Close(fd)
		return fmt.Errorf("display lock path inode changed during acquisition")
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		_ = syscall.Close(fd)
		return fmt.Errorf("display lock must be a regular non-symlink file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		_ = syscall.Close(fd)
		return fmt.Errorf("display lock must be owner-only (0600 or stricter)")
	}
	if int(fdStat.Uid) != ownerUID() {
		_ = syscall.Close(fd)
		return fmt.Errorf("display lock must be owned by the service user")
	}
	argv := []string{prepared.Binary, "-config", prepared.Config}
	if err := syscall.Exec(prepared.Binary, argv, os.Environ()); err != nil {
		_ = syscall.Close(fd)
		return fmt.Errorf("exec RBee with display lock: %w", err)
	}
	return nil
}
