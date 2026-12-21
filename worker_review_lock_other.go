//go:build !(darwin || linux || freebsd || openbsd || netbsd || dragonfly)

package main

import "os"

func lockReviewDirectory(*os.File) bool { return false }
