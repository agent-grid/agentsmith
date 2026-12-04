//go:build !windows

package config

import "errors"

var errOwnerUnavailable = errors.New("file owner unavailable")
