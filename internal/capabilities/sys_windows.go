//go:build windows

package capabilities

func diskFree(path string) int64 { return 0 }

func linuxMemTotal() int64 { return 0 }
