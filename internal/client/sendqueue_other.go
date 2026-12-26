//go:build !linux && !darwin

package client

func sendQueue(uintptr) int { return -1 }
