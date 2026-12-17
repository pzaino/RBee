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

// Package deployment contains small, bounded helpers used by the standalone
// deployment examples and their tests. It is not a management service and
// does not add a new RBee API.
package deployment

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var canonicalDisplayPattern = regexp.MustCompile(`^:(0|[1-9][0-9]*)$`)

// CanonicalDisplay validates the exact canonical loopback X11 display form
// ":N" used by the standalone launch helper. Aliases such as "localhost:N",
// ":N.0" and leading-zero forms are rejected so one isolated display maps to
// one lock file.
func CanonicalDisplay(raw string) (string, error) {
	if !canonicalDisplayPattern.MatchString(raw) {
		return "", fmt.Errorf("DISPLAY must be canonical loopback form :N (got invalid alias or empty value)")
	}
	number, err := strconv.Atoi(raw[1:])
	if err != nil || number < 0 || number > 65535 {
		return "", fmt.Errorf("DISPLAY number is out of range")
	}
	return raw, nil
}

// DisplayNumber returns the numeric display component of a canonical display.
func DisplayNumber(display string) (int, error) {
	canonical, err := CanonicalDisplay(display)
	if err != nil {
		return 0, err
	}
	number, err := strconv.Atoi(canonical[1:])
	if err != nil {
		return 0, fmt.Errorf("invalid display number")
	}
	return number, nil
}

// DisplaySocketPath returns the canonical local Unix socket path for ":N".
func DisplaySocketPath(display string) (string, error) {
	number, err := DisplayNumber(display)
	if err != nil {
		return "", err
	}
	return "/tmp/.X11-unix/X" + strconv.Itoa(number), nil
}

// LaunchOptions binds one process launch to a canonical display and protected
// per-display lock file.
type LaunchOptions struct {
	Binary      string
	Config      string
	LockDir     string
	DisplayEnv  string
	DisplayFlag string
	XAuthority  string
	LookupEnv   func(string) (string, bool)
}

// PreparedLaunch is validated launch data.
type PreparedLaunch struct {
	Binary           string
	Config           string
	LockDir          string
	CanonicalDisplay string
	LockPath         string
	XAuthority       string
	XSocket          string
}

// PrepareLaunch validates non-secret paths, canonical display identity, X
// socket/authority preconditions and the protected lock directory before a
// process is exec'd.
func PrepareLaunch(opts LaunchOptions) (PreparedLaunch, error) {
	if opts.LookupEnv != nil {
		if opts.DisplayEnv == "" {
			if value, ok := opts.LookupEnv("DISPLAY"); ok {
				opts.DisplayEnv = value
			}
		}
		if opts.XAuthority == "" {
			if value, ok := opts.LookupEnv("XAUTHORITY"); ok {
				opts.XAuthority = value
			}
		}
	}
	if strings.TrimSpace(opts.DisplayEnv) == "" {
		return PreparedLaunch{}, fmt.Errorf("DISPLAY environment variable is required")
	}
	canonical, err := CanonicalDisplay(opts.DisplayEnv)
	if err != nil {
		return PreparedLaunch{}, err
	}
	if opts.DisplayFlag != "" {
		if _, err := CanonicalDisplay(opts.DisplayFlag); err != nil {
			return PreparedLaunch{}, fmt.Errorf("display flag: %w", err)
		}
		if opts.DisplayFlag != canonical {
			return PreparedLaunch{}, fmt.Errorf("display flag does not match canonical DISPLAY")
		}
	}
	socket, err := DisplaySocketPath(canonical)
	if err != nil {
		return PreparedLaunch{}, err
	}
	socketInfo, err := os.Lstat(socket)
	if err != nil {
		return PreparedLaunch{}, fmt.Errorf("isolated X11 display socket is not ready: %w", err)
	}
	if socketInfo.Mode()&os.ModeSocket == 0 {
		return PreparedLaunch{}, fmt.Errorf("display socket path is not a Unix socket")
	}
	if socketInfo.Mode().Perm()&0o077 != 0 {
		return PreparedLaunch{}, fmt.Errorf("display socket must be owner-only (0600 or 0700)")
	}
	if owner, ok := fileOwner(socketInfo); ok && ownerUID() >= 0 && owner != ownerUID() {
		return PreparedLaunch{}, fmt.Errorf("display socket must be owned by the service user")
	}

	if strings.TrimSpace(opts.XAuthority) == "" {
		return PreparedLaunch{}, fmt.Errorf("XAUTHORITY environment variable is required")
	}
	authInfo, err := os.Stat(opts.XAuthority)
	if err != nil {
		return PreparedLaunch{}, fmt.Errorf("XAUTHORITY file is not readable: %w", err)
	}
	if !authInfo.Mode().IsRegular() || authInfo.Size() == 0 {
		return PreparedLaunch{}, fmt.Errorf("XAUTHORITY must be a non-empty regular file")
	}
	if authInfo.Mode().Perm()&0o077 != 0 {
		return PreparedLaunch{}, fmt.Errorf("XAUTHORITY must not be accessible by group or other users")
	}
	authFile, err := os.Open(opts.XAuthority)
	if err != nil {
		return PreparedLaunch{}, fmt.Errorf("XAUTHORITY is not readable")
	}
	_ = authFile.Close()

	if strings.TrimSpace(opts.Binary) == "" || strings.TrimSpace(opts.Config) == "" {
		return PreparedLaunch{}, fmt.Errorf("binary and config paths are required")
	}
	binary, err := filepath.Abs(opts.Binary)
	if err != nil {
		return PreparedLaunch{}, fmt.Errorf("resolve binary path: %w", err)
	}
	binaryInfo, err := os.Stat(binary)
	if err != nil {
		return PreparedLaunch{}, fmt.Errorf("binary file is not usable: %w", err)
	}
	if !binaryInfo.Mode().IsRegular() || binaryInfo.Mode().Perm()&0o111 == 0 {
		return PreparedLaunch{}, fmt.Errorf("binary must be a regular executable file")
	}
	config, err := filepath.Abs(opts.Config)
	if err != nil {
		return PreparedLaunch{}, fmt.Errorf("resolve config path: %w", err)
	}
	configInfo, err := os.Stat(config)
	if err != nil {
		return PreparedLaunch{}, fmt.Errorf("config file is not usable: %w", err)
	}
	if !configInfo.Mode().IsRegular() || configInfo.Size() == 0 {
		return PreparedLaunch{}, fmt.Errorf("config must be a non-empty regular file")
	}
	if configInfo.Mode().Perm()&0o022 != 0 {
		return PreparedLaunch{}, fmt.Errorf("config must not be group/other writable")
	}
	configFile, err := os.Open(config)
	if err != nil {
		return PreparedLaunch{}, fmt.Errorf("config file is not readable")
	}
	_ = configFile.Close()

	if strings.TrimSpace(opts.LockDir) == "" {
		return PreparedLaunch{}, fmt.Errorf("lock directory is required")
	}
	lockDir, err := ValidateLockDirectory(opts.LockDir)
	if err != nil {
		return PreparedLaunch{}, err
	}

	number, err := DisplayNumber(canonical)
	if err != nil {
		return PreparedLaunch{}, err
	}
	lockPath := filepath.Join(lockDir, "rbee-display-"+strconv.Itoa(number)+".lock")
	return PreparedLaunch{
		Binary:           binary,
		Config:           config,
		LockDir:          lockDir,
		CanonicalDisplay: canonical,
		LockPath:         lockPath,
		XAuthority:       opts.XAuthority,
		XSocket:          socket,
	}, nil
}

// ValidateLockDirectory verifies that the lock directory is a real,
// owner-only directory owned by the current service user.
func ValidateLockDirectory(dir string) (string, error) {
	lockDir, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolve lock directory: %w", err)
	}
	lockInfo, err := os.Lstat(lockDir)
	if err != nil {
		return "", fmt.Errorf("lock directory is not usable: %w", err)
	}
	if lockInfo.Mode()&os.ModeSymlink != 0 || !lockInfo.Mode().IsDir() {
		return "", fmt.Errorf("lock directory must be a real directory, not a symlink or file")
	}
	if lockInfo.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("lock directory must be owner-only (0700 or stricter)")
	}
	if owner, ok := fileOwner(lockInfo); ok && ownerUID() >= 0 && owner != ownerUID() {
		return "", fmt.Errorf("lock directory must be owned by the service user")
	}
	return lockDir, nil
}

// ErrDisplayOwned reports that another live process holds the per-display lock.
var ErrDisplayOwned = errors.New("display is already owned by another live process")
