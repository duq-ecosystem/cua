//go:build !linux && !windows

package desktop

func openPlatformBackend(stateDir string, env func(string) (string, bool)) (platformBackend, error) {
	return nil, ErrNoDisplay
}
