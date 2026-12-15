//go:build !unix || aix || solaris

package fetch

import "os"

func lockFile(*os.File) error { return nil }
func unlockFile(*os.File)     {}
