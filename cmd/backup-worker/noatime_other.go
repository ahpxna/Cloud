//go:build !linux || (!amd64 && !arm64)

package main

func protectBackupReads() error { return nil }
