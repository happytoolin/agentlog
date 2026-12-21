//go:build windows

package state

// processAlive cannot be checked cheaply without extra APIs; rely on the lock's age.
func processAlive(pid int) bool { return true }
