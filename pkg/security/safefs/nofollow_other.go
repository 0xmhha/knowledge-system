//go:build !unix

package safefs

import "os"

func openFileNoFollow(path string) (*os.File, error) {
	return os.Open(path)
}

func isSymlinkOpenError(_ error) bool {
	return false
}
