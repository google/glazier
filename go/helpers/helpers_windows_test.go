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

func restoreSetSysEnvHooks(t *testing.T) {
	t.Helper()
	origOpen := fnOpenSysEnvRegKey
	origCall := fnCallSendMessageTimeout
	t.Cleanup(func() {
		fnOpenSysEnvRegKey = origOpen
		fnCallSendMessageTimeout = origCall
	})
}

func TestSetSysEnvSuccess(t *testing.T) {
	restoreSetSysEnvHooks(t)

	const wantRegPath = `System\CurrentControlSet\Control\Session Manager\Environment`

	tests := []struct {
		name    string
		sendRet uintptr
		sendErr error
	}{
		{
			name:    "success",
			sendRet: 1,
			sendErr: windows.ERROR_SUCCESS,
		},
		{
			name:    "success_nonzero_ret_ignores_stale_errno",
			sendRet: 2,
			sendErr: windows.ERROR_ACCESS_DENIED,
		},
		{
			name:    "broadcast_timeout_non_fatal",
			sendRet: 0,
			sendErr: windows.ERROR_TIMEOUT,
		},
		{
			name:    "broadcast_zero_ret_error_success_non_fatal",
			sendRet: 0,
			sendErr: windows.ERROR_SUCCESS,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeKey := &fakeSysEnvRegKey{}
			var gotRoot registry.Key
			var gotPath string
			var gotAccess uint32
			broadcastCalled := false

			fnOpenSysEnvRegKey = func(k registry.Key, path string, access uint32) (sysEnvRegKey, error) {
				gotRoot = k
				gotPath = path
				gotAccess = access
				return fakeKey, nil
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
				if flags != uintptr(0x0002) {
					t.Errorf("flags = %#x, want %#x", flags, uintptr(0x0002))
				}
				if timeoutMs != 5000 {
					t.Errorf("timeoutMs = %d, want 5000", timeoutMs)
				}
				if result == nil {
					t.Error("result pointer is nil")
				}
				return tt.sendRet, tt.sendErr
			}

			if err := SetSysEnv("Path", `C:\Windows\System32`); err != nil {
				t.Fatalf("SetSysEnv() unexpected error: %v", err)
			}
			if gotRoot != registry.LOCAL_MACHINE {
				t.Errorf("registry root = %v, want %v", gotRoot, registry.LOCAL_MACHINE)
			}
			if gotPath != wantRegPath {
				t.Errorf("registry path = %q, want %q", gotPath, wantRegPath)
			}
			if gotAccess != registry.SET_VALUE {
				t.Errorf("registry access = %#x, want %#x", gotAccess, registry.SET_VALUE)
			}
			if fakeKey.gotKey != "Path" || fakeKey.gotVal != `C:\Windows\System32` {
				t.Errorf("SetStringValue(%q, %q), want (%q, %q)", fakeKey.gotKey, fakeKey.gotVal, "Path", `C:\Windows\System32`)
			}
			if !fakeKey.closed {
				t.Error("registry key was not closed")
			}
			if !broadcastCalled {
				t.Error("broadcast was not called")
			}
		})
	}
}

func TestSetSysEnvRegistryOpenError(t *testing.T) {
	restoreSetSysEnvHooks(t)

	const wantRegPath = `System\CurrentControlSet\Control\Session Manager\Environment`
	var gotRoot registry.Key
	var gotPath string
	var gotAccess uint32
	broadcastCalled := false

	fnOpenSysEnvRegKey = func(k registry.Key, path string, access uint32) (sysEnvRegKey, error) {
		gotRoot = k
		gotPath = path
		gotAccess = access
		return nil, windows.ERROR_ACCESS_DENIED
	}
	fnCallSendMessageTimeout = func(hwnd, msg, wParam uintptr, lParam *uint16, flags, timeoutMs uintptr, result *uintptr) (uintptr, error) {
		broadcastCalled = true
		return 1, windows.ERROR_SUCCESS
	}

	err := SetSysEnv("Path", `C:\Windows\System32`)
	if gotRoot != registry.LOCAL_MACHINE {
		t.Errorf("registry root = %v, want %v", gotRoot, registry.LOCAL_MACHINE)
	}
	if gotPath != wantRegPath {
		t.Errorf("registry path = %q, want %q", gotPath, wantRegPath)
	}
	if gotAccess != registry.SET_VALUE {
		t.Errorf("registry access = %#x, want %#x", gotAccess, registry.SET_VALUE)
	}
	if broadcastCalled {
		t.Error("broadcast was called despite registry open error")
	}
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("SetSysEnv() error = %v, want %v", err, windows.ERROR_ACCESS_DENIED)
	}
	var errno windows.Errno
	if !errors.As(err, &errno) || errno != windows.ERROR_ACCESS_DENIED {
		t.Errorf("errors.As(err, &errno) = %v, want %v", errno, windows.ERROR_ACCESS_DENIED)
	}
	if !strings.Contains(err.Error(), "OpenKey") {
		t.Errorf("SetSysEnv() error = %q, want substring %q", err.Error(), "OpenKey")
	}
	wantPathSubstr := fmt.Sprintf("%q", wantRegPath)
	if !strings.Contains(err.Error(), wantPathSubstr) {
		t.Errorf("SetSysEnv() error = %q, want substring %q", err.Error(), wantPathSubstr)
	}
}

func TestSetSysEnvRegistryWriteError(t *testing.T) {
	restoreSetSysEnvHooks(t)

	const wantRegPath = `System\CurrentControlSet\Control\Session Manager\Environment`
	fakeKey := &fakeSysEnvRegKey{setErr: windows.ERROR_WRITE_PROTECT}
	var gotRoot registry.Key
	var gotPath string
	var gotAccess uint32
	broadcastCalled := false

	fnOpenSysEnvRegKey = func(k registry.Key, path string, access uint32) (sysEnvRegKey, error) {
		gotRoot = k
		gotPath = path
		gotAccess = access
		return fakeKey, nil
	}
	fnCallSendMessageTimeout = func(hwnd, msg, wParam uintptr, lParam *uint16, flags, timeoutMs uintptr, result *uintptr) (uintptr, error) {
		broadcastCalled = true
		return 1, windows.ERROR_SUCCESS
	}

	err := SetSysEnv("Path", `C:\Windows\System32`)
	if gotRoot != registry.LOCAL_MACHINE {
		t.Errorf("registry root = %v, want %v", gotRoot, registry.LOCAL_MACHINE)
	}
	if gotPath != wantRegPath {
		t.Errorf("registry path = %q, want %q", gotPath, wantRegPath)
	}
	if gotAccess != registry.SET_VALUE {
		t.Errorf("registry access = %#x, want %#x", gotAccess, registry.SET_VALUE)
	}
	if fakeKey.gotKey != "Path" || fakeKey.gotVal != `C:\Windows\System32` {
		t.Errorf("SetStringValue(%q, %q), want (%q, %q)", fakeKey.gotKey, fakeKey.gotVal, "Path", `C:\Windows\System32`)
	}
	if !fakeKey.closed {
		t.Error("registry key was not closed")
	}
	if broadcastCalled {
		t.Error("broadcast was called despite registry write error")
	}
	if !errors.Is(err, windows.ERROR_WRITE_PROTECT) {
		t.Fatalf("SetSysEnv() error = %v, want %v", err, windows.ERROR_WRITE_PROTECT)
	}
	var errno windows.Errno
	if !errors.As(err, &errno) || errno != windows.ERROR_WRITE_PROTECT {
		t.Errorf("errors.As(err, &errno) = %v, want %v", errno, windows.ERROR_WRITE_PROTECT)
	}
	if !strings.Contains(err.Error(), "SetStringValue") {
		t.Errorf("SetSysEnv() error = %q, want substring %q", err.Error(), "SetStringValue")
	}
	if !strings.Contains(err.Error(), `"Path"`) {
		t.Errorf("SetSysEnv() error = %q, want substring %q", err.Error(), `"Path"`)
	}
}

func TestSetSysEnvBroadcastError(t *testing.T) {
	restoreSetSysEnvHooks(t)

	findErr := errors.New("SendMessageTimeoutW not found")

	tests := []struct {
		name    string
		sendErr error
	}{
		{
			name:    "proc_lookup_error",
			sendErr: findErr,
		},
		{
			name:    "unexpected_win32_error",
			sendErr: windows.ERROR_ACCESS_DENIED,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeKey := &fakeSysEnvRegKey{}
			broadcastCalled := false

			fnOpenSysEnvRegKey = func(k registry.Key, path string, access uint32) (sysEnvRegKey, error) {
				return fakeKey, nil
			}
			fnCallSendMessageTimeout = func(hwnd, msg, wParam uintptr, lParam *uint16, flags, timeoutMs uintptr, result *uintptr) (uintptr, error) {
				broadcastCalled = true
				return 0, tt.sendErr
			}

			err := SetSysEnv("Path", `C:\Windows\System32`)
			if fakeKey.gotKey != "Path" || fakeKey.gotVal != `C:\Windows\System32` {
				t.Errorf("SetStringValue(%q, %q), want (%q, %q)", fakeKey.gotKey, fakeKey.gotVal, "Path", `C:\Windows\System32`)
			}
			if !fakeKey.closed {
				t.Error("registry key was not closed")
			}
			if !broadcastCalled {
				t.Error("broadcast was not called")
			}
			if !errors.Is(err, tt.sendErr) {
				t.Errorf("SetSysEnv() error = %v, want %v", err, tt.sendErr)
			}
		})
	}
}

func TestSendMessageTimeoutWProcAvailable(t *testing.T) {
	if err := procSendMessageTimeoutW.Find(); err != nil {
		t.Fatalf("procSendMessageTimeoutW.Find() failed: %v", err)
	}
}
