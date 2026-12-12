//go:build !unix

package fsop

import "os"

const readFlags = os.O_RDONLY
