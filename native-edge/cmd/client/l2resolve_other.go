//go:build !windows

package main

import "errors"

// listAdapters is Windows-only: on Linux the bridge binds by interface_name, which is stable across replacements.
func listAdapters() ([]adapterInfo, error) {
	return nil, errors.New("adapter resolution by description is only supported on Windows; use interface_name")
}
