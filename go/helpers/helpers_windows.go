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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"time"
	"unsafe"

	"github.com/google/deck"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc/mgr"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows"
	so "github.com/iamacarpet/go-win64api/shared"
)

var (
	moduser32               = windows.NewLazySystemDLL("user32.dll")
	modkernel32             = windows.NewLazySystemDLL("kernel32.dll")
	prodGetSystemMetrics    = moduser32.NewProc("GetSystemMetrics")
	prodSetWindowPos        = moduser32.NewProc("SetWindowPos")
	prodGetConsoleWindow    = modkernel32.NewProc("GetConsoleWindow")
	prodGetParent           = moduser32.NewProc("GetParent")
	procSendMessageTimeoutW = moduser32.NewProc("SendMessageTimeoutW")
)

var (
	// Test helpers.
	fnProcessList            = processList
	fnSetSysEnvReg           = setSysEnvRegistry
	fnOpenSysEnvRegKey       = openSysEnvRegKey
	fnCallSendMessageTimeout = callSendMessageTimeoutW
)

// processList returns the running processes from a Toolhelp32 snapshot.
// Only Pid, Ppid, and Executable are set. Unlike winapi.ProcessList, it does
// not enable SeDebugPrivilege and it builds on all Windows architectures.
func processList() ([]so.Process, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("windows.CreateToolhelp32Snapshot: %w", err)
	}
	defer windows.CloseHandle(snap)

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snap, &entry); err != nil {
		return nil, fmt.Errorf("windows.Process32First: %w", err)
	}
	var procs []so.Process
	for {
		procs = append(procs, so.Process{
			Pid:        int(entry.ProcessID),
			Ppid:       int(entry.ParentProcessID),
			Executable: windows.UTF16ToString(entry.ExeFile[:]),
		})
		if err := windows.Process32Next(snap, &entry); err != nil {
			if err == windows.ERROR_NO_MORE_FILES {
				return procs, nil
			}
			return nil, fmt.Errorf("windows.Process32Next: %w", err)
		}
	}
}

const (
	// https://learn.microsoft.com/en-us/windows/win32/api/winuser/nf-winuser-getsystemmetrics
	smCxScreen = 0
	smCyScreen = 1
	// https://learn.microsoft.com/en-us/windows/win32/api/winuser/nf-winuser-setwindowpos
	swpNoZOrder   = 0x0004
	swpShowWindow = 0x0040
)

func killProcessTree(p *os.Process) {
	if p == nil {
		return
	}
	// taskkill /T walks the PPID chain, so run it before killing the parent.
	exec.Command(os.ExpandEnv(`${SystemRoot}\System32\taskkill.exe`), "/T", "/F", "/PID", strconv.Itoa(p.Pid)).Run()
	p.Kill()
}

// GetServiceState interrogates local system services and returns their status and configuration.
func GetServiceState(name string) (svc.Status, mgr.Config, error) {
	m, err := mgr.Connect()
	if err != nil {
		return svc.Status{}, mgr.Config{}, err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		return svc.Status{}, mgr.Config{}, fmt.Errorf("could not access service: %v", err)
	}
	defer s.Close()

	config, err := s.Config()
	if err != nil {
		return svc.Status{}, mgr.Config{}, err
	}
	status, err := s.Query()
	return status, config, err
}

// ChangeService can change a services type or/and startup behaviour
// https://docs.microsoft.com/en-us/dotnet/api/system.serviceprocess.servicestartmode
// https://docs.microsoft.com/en-us/dotnet/api/system.serviceprocess.servicetype
func ChangeService(name string, c mgr.Config) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		return fmt.Errorf("could not access service: %v", err)
	}
	defer s.Close()

	return s.UpdateConfig(c)
}

const (
	HWND_BROADCAST   = uintptr(0xffff)
	WM_SETTINGCHANGE = uintptr(0x001A)
)

const (
	smtoAbortIfHung     = uintptr(0x0002)
	envBroadcastTimeout = 5 * time.Second
	sysEnvRegPath       = `System\CurrentControlSet\Control\Session Manager\Environment`
)

// GetSysEnv gets a system environment variable
func GetSysEnv(key string) (string, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, sysEnvRegPath, registry.READ)
	if err != nil {
		return "", err
	}
	defer k.Close()
	v, _, err := k.GetStringValue(key)
	return v, err
}

// RestartService attempts to restart local system services.
func RestartService(name string) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		return err
	}
	defer s.Close()

	if err := stopService(s); err != nil {
		return err
	}

	return s.Start()
}

// RestartServiceWithVerify attempts to restart local system services and verifies the service is running with a 60 second timeout.
func RestartServiceWithVerify(name string, retryCount ...int) error {
	retryAttempts := 12
	if len(retryCount) > 0 {
		retryAttempts = retryCount[0]
	}
	if err := RestartService(name); err != nil {
		return err
	}
	status := svc.Status{
		State: svc.StartPending, // Assume the service is starting
	}
	for retry := 0; status.State == svc.StartPending; retry++ {
		deck.Infof("Waiting for service %q to start, sleeping for 5 seconds", name)
		time.Sleep(5 * time.Second)
		var err error
		status, _, err = GetServiceState(name)
		if err != nil {
			return err
		}
		if retry == retryAttempts {
			return fmt.Errorf("timed out waiting for service %q to start", name)
		}
	}
	if status.State != svc.Running {
		return fmt.Errorf("service %q is not running after restart, current state: %v", name, status.State)
	}
	return nil
}

type sysEnvRegKey interface {
	SetStringValue(name, value string) error
	Close() error
}

func openSysEnvRegKey(k registry.Key, path string, access uint32) (sysEnvRegKey, error) {
	return registry.OpenKey(k, path, access)
}

func setSysEnvRegistry(key, value string) error {
	k, err := fnOpenSysEnvRegKey(registry.LOCAL_MACHINE, sysEnvRegPath, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("registry.OpenKey(%q): %w", sysEnvRegPath, err)
	}
	defer k.Close()
	if err := k.SetStringValue(key, value); err != nil {
		return fmt.Errorf("SetStringValue(%q): %w", key, err)
	}
	return nil
}

func callSendMessageTimeoutW(hwnd, msg, wParam uintptr, lParam *uint16, flags, timeoutMs uintptr, result *uintptr) (uintptr, error) {
	// Resolve SendMessageTimeoutW explicitly so a missing export returns an
	// error instead of panicking inside LazyProc.Call.
	if err := procSendMessageTimeoutW.Find(); err != nil {
		return 0, err
	}
	r, _, err := procSendMessageTimeoutW.Call(
		hwnd,
		msg,
		wParam,
		uintptr(unsafe.Pointer(lParam)),
		flags,
		timeoutMs,
		uintptr(unsafe.Pointer(result)),
	)
	return r, err
}

func broadcastEnvChange(timeout time.Duration) error {
	envPtr, err := windows.UTF16PtrFromString("Environment")
	if err != nil {
		return fmt.Errorf("windows.UTF16PtrFromString: %w", err)
	}
	var result uintptr
	// SendMessageTimeoutW applies uTimeout per top-level window and aborts hung
	// windows immediately via SMTO_ABORTIFHUNG.
	r, err := fnCallSendMessageTimeout(
		HWND_BROADCAST,
		WM_SETTINGCHANGE,
		0,
		envPtr,
		smtoAbortIfHung,
		uintptr(timeout.Milliseconds()),
		&result,
	)
	if r != 0 {
		return nil
	}
	// SendMessageTimeoutW returns 0 on timeout (ERROR_TIMEOUT) and does not
	// always call SetLastError on failure (Go's asmstdcall resets LastError to 0
	// before the syscall, leaving ERROR_SUCCESS). Treat both defensively as
	// non-fatal warnings so unresponsive windows cannot wedge callers.
	if errors.Is(err, windows.ERROR_SUCCESS) || errors.Is(err, windows.ERROR_TIMEOUT) {
		deck.Warningf("SendMessageTimeoutW(WM_SETTINGCHANGE) did not complete cleanly: %v", err)
		return nil
	}
	return fmt.Errorf("SendMessageTimeoutW() failed: %w", err)
}

// SetSysEnv persists a system environment variable in HKLM (requiring
// administrator privileges) and broadcasts a setting-change notification to
// top-level windows. The broadcast uses a 5s per-window timeout and skips hung
// windows: timeouts and incomplete broadcasts log a warning and return nil,
// while unexpected broadcast errors are returned after HKLM persistence.
func SetSysEnv(key, value string) error {
	if err := fnSetSysEnvReg(key, value); err != nil {
		return err
	}
	if err := broadcastEnvChange(envBroadcastTimeout); err != nil {
		return fmt.Errorf("system environment persisted, but broadcast failed: %w", err)
	}
	return nil
}

// StartService attempts to start local system services.
func StartService(name string) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		return err
	}
	defer s.Close()

	return s.Start()
}

// StartServiceWithVerify attempts to start local system services and verifies
// the service is running. Will retry every 5 seconds, with a default of a 60 second timeout.
func StartServiceWithVerify(name string, retryCount ...int) error {
	retryAttempts := 12
	if len(retryCount) > 0 {
		retryAttempts = retryCount[0]
	}
	if err := StartService(name); err != nil {
		return err
	}
	status := svc.Status{
		State: svc.StartPending, // Assume the service is starting
	}
	for retry := 0; status.State == svc.StartPending; retry++ {
		deck.Infof("Waiting for service %q to start, sleeping for 5 seconds", name)
		time.Sleep(5 * time.Second)
		var err error
		status, _, err = GetServiceState(name)
		if err != nil {
			return err
		}
		if retry == retryAttempts {
			return fmt.Errorf("timed out waiting for service %q to start", name)
		}
	}
	if status.State != svc.Running {
		return fmt.Errorf("service %q is not running after start, current state: %v", name, status.State)
	}
	return nil
}

func stopService(s *mgr.Service) error {
	// although s.Control returns stat, if the service is already stopped it returns an error
	stat, err := s.Query()
	if err != nil {
		return err
	}
	if stat.State == svc.Stopped {
		return nil
	}
	stat, err = s.Control(svc.Stop)
	if err != nil {
		return err
	}
	retry := 0
	for stat.State != svc.Stopped {
		deck.Infof("Waiting for service %q to stop.", s.Name)
		time.Sleep(5 * time.Second)
		retry++
		if retry > 12 {
			return fmt.Errorf("timed out waiting for service %q to stop", s.Name)
		}
		stat, err = s.Query()
		if err != nil {
			return err
		}
	}
	return nil
}

// StopService attempts to stop local system services.
func StopService(name string) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		return err
	}
	defer s.Close()

	return stopService(s)
}

// WaitForProcessExit waits for a process to stop (no longer appear in the process list).
func WaitForProcessExit(matcher *regexp.Regexp, timeout time.Duration) error {
	t := time.NewTicker(timeout)
	defer t.Stop()
	r := time.NewTicker(5 * time.Second)
	defer r.Stop()

loop:
	for {
		select {
		case <-t.C:
			return ErrTimeout
		case <-r.C:
			procs, err := fnProcessList()
			if err != nil {
				return fmt.Errorf("processList: %w", err)
			}
			for _, p := range procs {
				if matcher.MatchString(p.Executable) {
					deck.Warningf("Process %s still running; waiting for exit.", p.Executable)
					goto loop
				}
			}
			return nil
		}
	}
}

// StringToPtrOrNil converts a non-empty string to a UTF16Ptr, but leaves a nil value for empty strings.
//
// This is primarily useful for Windows API calls where an "unset" parameter must be nil, and a pointer to
// an empty string would be considered invalid.
func StringToPtrOrNil(in string) (out *uint16) {
	if in != "" {
		out = windows.StringToUTF16Ptr(in)
	}
	return
}

// SetConsoleRight sets the console window position to the right side of the screen.
// If width or height is 0, sane defaults are used.
func SetConsoleRight(width, height int) error {
	hwnd, err := findMainWindow()
	if err != nil {
		return fmt.Errorf("findMainWindow() failed: %w", err)
	}

	// Get screen width and height.
	screenWidth, _, err := prodGetSystemMetrics.Call(smCxScreen)
	if screenWidth == 0 {
		return fmt.Errorf("GetSystemMetrics failed: %w", err)
	}
	screenHeight, _, err := prodGetSystemMetrics.Call(smCyScreen)
	if screenHeight == 0 {
		return fmt.Errorf("GetSystemMetrics failed: %w", err)
	}
	// Make sure to not cover taskbar.
	if height == 0 {
		height = int(screenHeight) - 100
	}
	if width == 0 {
		width = 500
	}
	// Calculate the top-right position.
	x := screenWidth - uintptr(width)
	// Move window to top right corner.
	// https://learn.microsoft.com/en-us/windows/win32/api/winuser/nf-winuser-setwindowpos
	returnCode, _, err := prodSetWindowPos.Call(hwnd, 0, uintptr(x), 0, uintptr(width), uintptr(height), swpNoZOrder|swpShowWindow)
	if returnCode == 0 {
		return fmt.Errorf("prodSetWindowPos failed: %w", err)
	}
	return nil
}

// findMainWindow tries to find the main window handle for the current process.
// It starts with the current console window and walks up the parent tree until it finds
// the top-level window. This is useful for Windows Terminal which uses subprocesses for its UI.
func findMainWindow() (uintptr, error) {
	hwnd, _, _ := prodGetConsoleWindow.Call()
	if hwnd == 0 {
		return 0, fmt.Errorf("GetConsoleWindow failed to return a handle")
	}

	// Walk up the parent chain to find the top-level window.
	for {
		parent, _, _ := prodGetParent.Call(hwnd)
		if parent == 0 {
			break
		}
		hwnd = parent
	}
	return hwnd, nil
}

// HasAdmin checks if the current user has administrator privileges.
func HasAdmin() (bool, error) {
	var sid *windows.SID
	err := windows.AllocateAndInitializeSid(&windows.SECURITY_NT_AUTHORITY, 2, windows.SECURITY_BUILTIN_DOMAIN_RID, windows.DOMAIN_ALIAS_RID_ADMINS, 0, 0, 0, 0, 0, 0, &sid)
	if err != nil {
		return false, err
	}
	defer windows.FreeSid(sid)

	token := windows.GetCurrentProcessToken()
	return token.IsMember(sid)
}
