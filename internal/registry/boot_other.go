//go:build !darwin && !linux

package registry

func currentBootID() string { return "" }

func processStartID(int) string { return "" }
