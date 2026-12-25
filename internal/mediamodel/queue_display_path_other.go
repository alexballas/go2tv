//go:build !linux || android

package mediamodel

func queueHostPath(path string) string { return path }
