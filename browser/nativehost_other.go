//go:build !windows

package browser

func registerWindowsNativeMessagingHost(_, _ string) error {
	return nil
}
