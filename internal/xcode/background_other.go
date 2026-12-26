//go:build !darwin

package xcode

func background(int, bool) error { return nil }
