//go:build !windows

// Package cloudfiles shows sync status in Windows Explorer. Other platforms
// have no equivalent, so everything here is a no-op.
package cloudfiles

import "errors"

// Supported reports whether this platform has Explorer status integration.
const Supported = false

var errUnsupported = errors.New("sync status in the file manager is only supported on Windows")

func Registered(account, root string) bool                       { return false }
func Register(account, displayName, root, iconPath string) error { return nil }
func Unregister(account string) error                            { return nil }

type Provider struct{}

func Connect(root string) (*Provider, error)            { return nil, errUnsupported }
func (p *Provider) Close()                              {}
func (p *Provider) Mark(path string, inSync bool) error { return errUnsupported }
