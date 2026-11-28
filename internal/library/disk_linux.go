package library

import "syscall"

// diskFree is the space an unprivileged process may still use on dir's
// filesystem.
func diskFree(dir string) (int64, bool, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, false, err
	}
	return int64(st.Bavail) * st.Bsize, true, nil
}
