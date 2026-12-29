package main

import cuamcp "github.com/duq-ecosystem/cua/mcp"

// browserOptions configures a browser automation backend constructed for cua-mcp.
type browserOptions struct {
	Mode        string
	Headless    bool
	CDPEndpoint string
	UserDataDir string
}

// newBrowserBackend constructs a browser backend and an optional cleanup hook.
// It remains nil until a concrete browser driver is linked into this binary.
var newBrowserBackend func(browserOptions) (cuamcp.BrowserBackend, func() error, error)
