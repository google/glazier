// Copyright 2021 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build windows
// +build windows

package helpers

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows"
	so "github.com/iamacarpet/go-win64api/shared"
)

func TestWaitForProcessExit(t *testing.T) {
	tests := []struct {
		match   string
		plists  [][]so.Process
		timeout time.Duration
		want    error
	}{
		// not running
		{"proc1", [][]so.Process{
			[]so.Process{
				so.Process{Executable: "proc2"},
				so.Process{Executable: "otherproc"},
			},
			[]so.Process{
				so.Process{Executable: "proc2"},
				so.Process{Executable: "otherproc"},
			},
		}, 20 * time.Second, nil},
		// stops within timeout
		{"proc2", [][]so.Process{
			[]so.Process{
				so.Process{Executable: "otherproc"},
				so.Process{Executable: "proc2"},
			},
			[]so.Process{
				so.Process{Executable: "otherproc"},
				so.Process{Executable: "proc1"},
			},
		}, 20 * time.Second, nil},
		// never stops
		{"proc2", [][]so.Process{
			[]so.Process{
				so.Process{Executable: "proc2"},
				so.Process{Executable: "otherproc"},
			},
			[]so.Process{
				so.Process{Executable: "proc2"},
				so.Process{Executable: "otherproc"},
			},
			[]so.Process{
				so.Process{Executable: "proc2"},
				so.Process{Executable: "otherproc"},
			},
			[]so.Process{
				so.Process{Executable: "proc2"},
				so.Process{Executable: "otherproc"},
			},
		}, 15 * time.Second, ErrTimeout},
	}
	for i, tt := range tests {
		t.Run(fmt.Sprintf("Test%d", i), func(t *testing.T) {
			ci := -1
			fnProcessList = func() ([]so.Process, error) {
				ci++
				if ci >= len(tt.plists) {
					t.Fatalf("ran out of return values...")
				}
				return tt.plists[ci], nil
			}
			re := regexp.MustCompile(tt.match)
			got := WaitForProcessExit(re, tt.timeout)
			if !errors.Is(got, tt.want) {
				t.Errorf("got %v; want %v", got, tt.want)
			}
		})
	}
}

func TestHasAdmin(t *testing.T) {
	admin, err := HasAdmin()
	if err != nil {
		t.Fatalf("HasAdmin() returned error: %v", err)
	}
	if admin {
		t.Skip("Test running with elevated privileges, skipping check for non-elevated context.")
	}
}

func TestExecuteTimeoutKillsChildProcessTree(t *testing.T) {
	timeout := 200 * time.Millisecond
	var stdout, stderr bytes.Buffer
	start := time.Now()
	_, err := execute(
		os.ExpandEnv("${SystemRoot}\\System32\\cmd.exe"),
		[]string{"/c", PsPath, "-NoProfile", "-NonInteractive", "-NoLogo", "-Command", "Start-Sleep -Seconds 30"},
		&ExecConfig{
			Timeout:     &timeout,
			WriteStdOut: &stdout,
			WriteStdErr: &stderr,
		},
	)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrTimeout) {
		t.Errorf("execute() error = %v, want %v", err, ErrTimeout)
	}
	if elapsed >= 8*time.Second {
		t.Errorf("execute() elapsed = %v, want < 8s (child process tree was not killed promptly on timeout)", elapsed)
	}
}

func TestSetSysEnv(t *testing.T) {
	origReg := fnSetSysEnvReg
	origCall := fnCallSendMessageTimeout
	t.Cleanup(func() {
		fnSetSysEnvReg = origReg
		fnCallSendMessageTimeout = origCall
	})

	regErr := errors.New("registry write failed")
	findErr := errors.New("SendMessageTimeoutW not found")

	tests := []struct {
		name          string
		regErr        error
		sendRet       uintptr
		sendErr       error
		wantBroadcast bool
		wantErr       error
	}{
		{
			name:          "success",
			sendRet:       1,
			sendErr:       windows.ERROR_SUCCESS,
			wantBroadcast: true,
		},
		{
			name:          "success_nonzero_ret_ignores_stale_errno",
			sendRet:       2,
			sendErr:       windows.ERROR_ACCESS_DENIED,
			wantBroadcast: true,
		},
		{
			name:          "registry_error_skips_broadcast",
			regErr:        regErr,
			wantBroadcast: false,
			wantErr:       regErr,
		},
		{
			name:          "broadcast_timeout_non_fatal",
			sendRet:       0,
			sendErr:       windows.ERROR_TIMEOUT,
			wantBroadcast: true,
		},
		{
			name:          "broadcast_zero_ret_error_success_non_fatal",
			sendRet:       0,
			sendErr:       windows.ERROR_SUCCESS,
			wantBroadcast: true,
		},
		{
			name:          "broadcast_proc_lookup_error_fails",
			sendRet:       0,
			sendErr:       findErr,
			wantBroadcast: true,
			wantErr:       findErr,
		},
		{
			name:          "broadcast_unexpected_error_fails",
			sendRet:       0,
			sendErr:       windows.ERROR_ACCESS_DENIED,
			wantBroadcast: true,
			wantErr:       windows.ERROR_ACCESS_DENIED,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotKey, gotVal string
			broadcastCalled := false

			fnSetSysEnvReg = func(key, value string) error {
				gotKey = key
				gotVal = value
				return tt.regErr
			}
			fnCallSendMessageTimeout = func(hwnd, msg, wParam uintptr, lParam *uint16, flags, timeoutMs uintptr, result *uintptr) (uintptr, error) {
				broadcastCalled = true
				if hwnd != HWND_BROADCAST {
					t.Errorf("hwnd = %#x, want %#x", hwnd, HWND_BROADCAST)
				}
				if msg != WM_SETTINGCHANGE {
					t.Errorf("msg = %#x, want %#x", msg, WM_SETTINGCHANGE)
				}
				if wParam != 0 {
					t.Errorf("wParam = %d, want 0", wParam)
				}
				if got := windows.UTF16PtrToString(lParam); got != "Environment" {
					t.Errorf("lParam = %q, want %q", got, "Environment")
				}
				if flags != smtoAbortIfHung {
					t.Errorf("flags = %#x, want %#x", flags, smtoAbortIfHung)
				}
				if timeoutMs != 5000 {
					t.Errorf("timeoutMs = %d, want 5000", timeoutMs)
				}
				if result == nil {
					t.Error("result pointer is nil")
				}
				return tt.sendRet, tt.sendErr
			}

			err := SetSysEnv("Path", `C:\Windows\System32`)
			if gotKey != "Path" || gotVal != `C:\Windows\System32` {
				t.Errorf("fnSetSysEnvReg(%q, %q), want (%q, %q)", gotKey, gotVal, "Path", `C:\Windows\System32`)
			}
			if broadcastCalled != tt.wantBroadcast {
				t.Errorf("broadcastCalled = %v, want %v", broadcastCalled, tt.wantBroadcast)
			}
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("SetSysEnv() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestBroadcastEnvChangeSmoke(t *testing.T) {
	if err := broadcastEnvChange(time.Second); err != nil {
		t.Fatalf("broadcastEnvChange(1s) failed: %v", err)
	}
}

type fakeSysEnvRegKey struct {
	setErr error
	gotKey string
	gotVal string
	closed bool
}

func (f *fakeSysEnvRegKey) SetStringValue(name, value string) error {
	f.gotKey = name
	f.gotVal = value
	return f.setErr
}

func (f *fakeSysEnvRegKey) Close() error {
	f.closed = true
	return nil
}

func TestSetSysEnvRegistry(t *testing.T) {
	origOpen := fnOpenSysEnvRegKey
	t.Cleanup(func() {
		fnOpenSysEnvRegKey = origOpen
	})

	tests := []struct {
		name        string
		openErr     error
		setErr      error
		wantErr     error
		wantSubstrs []string
		wantClosed  bool
	}{
		{
			name:       "success",
			wantClosed: true,
		},
		{
			name:        "open_error",
			openErr:     windows.ERROR_ACCESS_DENIED,
			wantErr:     windows.ERROR_ACCESS_DENIED,
			wantSubstrs: []string{"OpenKey", fmt.Sprintf("%q", sysEnvRegPath)},
			wantClosed:  false,
		},
		{
			name:        "set_error",
			setErr:      windows.ERROR_ACCESS_DENIED,
			wantErr:     windows.ERROR_ACCESS_DENIED,
			wantSubstrs: []string{"SetStringValue", fmt.Sprintf("%q", "Path")},
			wantClosed:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeKey := &fakeSysEnvRegKey{setErr: tt.setErr}
			var gotRoot registry.Key
			var gotPath string
			var gotAccess uint32

			fnOpenSysEnvRegKey = func(k registry.Key, path string, access uint32) (sysEnvRegKey, error) {
				gotRoot = k
				gotPath = path
				gotAccess = access
				if tt.openErr != nil {
					return nil, tt.openErr
				}
				return fakeKey, nil
			}

			err := setSysEnvRegistry("Path", `C:\Windows\System32`)
			if gotRoot != registry.LOCAL_MACHINE {
				t.Errorf("registry root = %v, want %v", gotRoot, registry.LOCAL_MACHINE)
			}
			if gotPath != sysEnvRegPath {
				t.Errorf("registry path = %q, want %q", gotPath, sysEnvRegPath)
			}
			if gotAccess != registry.SET_VALUE {
				t.Errorf("registry access = %#x, want %#x", gotAccess, registry.SET_VALUE)
			}
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("setSysEnvRegistry() error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr != nil {
				var errno windows.Errno
				if !errors.As(err, &errno) || errno != windows.ERROR_ACCESS_DENIED {
					t.Errorf("errors.As(err, &errno) = %v, want %v", errno, windows.ERROR_ACCESS_DENIED)
				}
				for _, sub := range tt.wantSubstrs {
					if !strings.Contains(err.Error(), sub) {
						t.Errorf("setSysEnvRegistry() error = %q, want substring %q", err.Error(), sub)
					}
				}
			}
			if tt.openErr == nil && (fakeKey.gotKey != "Path" || fakeKey.gotVal != `C:\Windows\System32`) {
				t.Errorf("SetStringValue(%q, %q), want (%q, %q)", fakeKey.gotKey, fakeKey.gotVal, "Path", `C:\Windows\System32`)
			}
			if fakeKey.closed != tt.wantClosed {
				t.Errorf("fakeKey.closed = %v, want %v", fakeKey.closed, tt.wantClosed)
			}
		})
	}
}
