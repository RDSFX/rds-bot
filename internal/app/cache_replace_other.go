//go:build !windows

package app

import "os"

func replaceCacheFile(source, target string) error { return os.Rename(source, target) }
