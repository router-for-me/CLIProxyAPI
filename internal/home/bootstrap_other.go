//go:build !windows

package home

func transientWinsockError(error) bool { return false }
