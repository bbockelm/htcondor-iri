//go:build !unix

package atomicfile

import (
	"errors"
	"os"
)

// lockFile is not implemented off Unix, where the server does not run.
func lockFile(string) (func(), error) {
	return nil, errors.New("file locking is supported only on Unix")
}

func keepOwner(*os.File, string) error { return nil }
