//go:build !unix

package nat

// openFileLimit returns 0: there is no soft limit on open files to heed
// (Windows bounds sockets by memory).
func openFileLimit() int { return 0 }
