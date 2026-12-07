package fastzip

// isSymlinkLoop always reports false: Plan 9 has no symbolic links, and its
// syscall package has no ELOOP.
func isSymlinkLoop(error) bool {
	return false
}
