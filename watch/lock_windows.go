//go:build windows

package watch

// lock is a no-op on Windows, where the fork is not used; cs relies on tmux.
func lock(string) (func(), error) { return func() {}, nil }
