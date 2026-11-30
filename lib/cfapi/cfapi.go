// Package cfapi provides bindings for the Windows Cloud Files API.
//
// The bindings are generated from the Win32 metadata Microsoft publishes
// for cfapi.h, see https://github.com/microsoft/win32metadata
package cfapi

//go:generate go run github.com/microsoft/go-winmd/cmd/getwin32md@v0.0.0-20261124082631-e9531a806c2e -version 71.0.37-preview -output Windows.Win32.winmd
//go:generate go run ./internal/gen Windows.Win32.winmd zcfapi_windows.go
