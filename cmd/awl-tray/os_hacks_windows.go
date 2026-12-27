//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	"golang.org/x/sys/windows"
)

func initOSSpecificHacks() {
	startHere, err := relaunchAsAdminIfNeeded()
	if err != nil {
		handleErrorWithDialog(err)
		os.Exit(1)
	}
	if !startHere {
		os.Exit(0)
	}
	embedTrayIcon()
}

// relaunchAsAdminIfNeeded returns true only if this process should start the tray.
func relaunchAsAdminIfNeeded() (bool, error) {
	admin, err := isAdministrator()
	if err != nil {
		return false, fmt.Errorf("could not check administrator rights: %w", err)
	}
	if admin {
		return true, nil
	}
	if err := runItselfAsAdministrator(); err != nil && !errors.Is(err, windows.ERROR_CANCELLED) {
		return false, fmt.Errorf("could not start Anywherelan with administrator rights: %w", err)
	}
	return false, nil
}

func isAdministrator() (bool, error) {
	sid, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return false, err
	}
	return windows.Token(0).IsMember(sid)
}

func runItselfAsAdministrator() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	file, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return err
	}
	verb, _ := windows.UTF16PtrFromString("runas")

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	err = windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE)
	// S_FALSE means COM was already initialized and still needs a matching CoUninitialize.
	if err != nil && err != windows.Errno(windows.S_FALSE) {
		return fmt.Errorf("initialize COM: %w", err)
	}
	defer windows.CoUninitialize()

	return windows.ShellExecute(0, verb, file, nil, nil, windows.SW_SHOWNORMAL)
}
