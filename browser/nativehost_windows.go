//go:build windows

package browser

import (
	"errors"
	"fmt"

	"golang.org/x/sys/windows/registry"
)

var windowsBrowserRegistryPrefixes = []string{
	`Software\Google\Chrome\NativeMessagingHosts\`,
	`Software\Chromium\NativeMessagingHosts\`,
	`Software\BraveSoftware\Brave-Browser\NativeMessagingHosts\`,
	`Software\Microsoft\Edge\NativeMessagingHosts\`,
}

func registerWindowsNativeMessagingHost(hostName, manifestPath string) error {
	var errs []error
	for _, prefix := range windowsBrowserRegistryPrefixes {
		key, _, err := registry.CreateKey(registry.CURRENT_USER, prefix+hostName, registry.SET_VALUE)
		if err != nil {
			errs = append(errs, fmt.Errorf("browser: register HKCU\\%s%s: %w", prefix, hostName, err))
			continue
		}
		setErr := key.SetStringValue("", manifestPath)
		closeErr := key.Close()
		if setErr != nil {
			errs = append(errs, fmt.Errorf("browser: set HKCU\\%s%s: %w", prefix, hostName, setErr))
		} else if closeErr != nil {
			errs = append(errs, closeErr)
		}
	}
	return errors.Join(errs...)
}
