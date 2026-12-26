//go:build unix && !linux && !darwin

package run

const fionread = 0x4004667f // FIONREAD on the BSDs

func allIgnoreSIGINT(int) bool { return false } // unknown
