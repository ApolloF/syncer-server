//go:build !linux

package library

// diskFree is unknown off Linux (the server ships for Linux; other systems
// are for development), so the disk floor is not applied there.
func diskFree(string) (int64, bool, error) { return 0, false, nil }
