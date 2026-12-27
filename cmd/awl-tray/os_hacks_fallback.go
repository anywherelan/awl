//go:build !linux && !darwin && !windows

package main

func initOSSpecificHacks() {
	embedTrayIcon()
}
