//go:build !unix

package main

import "os"

// FileMode does not describe the owner's ACL on Windows. Do not ingest a
// registry whose owner and access permissions we cannot verify.
func privateProjectFile(os.FileInfo) bool { return false }
