package fsop

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"
)

// Kind classifies a failed operation. Command reports it as the exit code.
type Kind int

const (
	// KindFailed is an error with no finer class.
	KindFailed Kind = iota
	// KindInvalid is a malformed request or one that cannot apply to the
	// path given (checksum of a directory, a bad mode string).
	KindInvalid
	// KindNotSupported is an operation or option this server does not
	// provide (chown, compression other than gzip).
	KindNotSupported
	// KindNotFound is a missing path.
	KindNotFound
	// KindPermission is a refusal by the kernel.
	KindPermission
	// KindTooLarge is data beyond a configured size limit.
	KindTooLarge
	// KindOutsideRoot is a path, link or archive member that leads out of
	// the root or the target directory.
	KindOutsideRoot
	// KindExists is a path that already exists.
	KindExists
)

// Exit codes of Command, one per Kind.
const (
	ExitOK           = 0
	ExitFailed       = 1
	ExitInvalid      = 2
	ExitNotSupported = 3
	ExitNotFound     = 4
	ExitPermission   = 5
	ExitTooLarge     = 6
	ExitOutsideRoot  = 7
	ExitExists       = 8
)

func (k Kind) String() string {
	switch k {
	case KindInvalid:
		return "invalid"
	case KindNotSupported:
		return "not supported"
	case KindNotFound:
		return "not found"
	case KindPermission:
		return "permission denied"
	case KindTooLarge:
		return "too large"
	case KindOutsideRoot:
		return "outside root"
	case KindExists:
		return "exists"
	default:
		return "failed"
	}
}

// ExitCode is the Command exit code for k.
func (k Kind) ExitCode() int {
	switch k {
	case KindInvalid:
		return ExitInvalid
	case KindNotSupported:
		return ExitNotSupported
	case KindNotFound:
		return ExitNotFound
	case KindPermission:
		return ExitPermission
	case KindTooLarge:
		return ExitTooLarge
	case KindOutsideRoot:
		return ExitOutsideRoot
	case KindExists:
		return ExitExists
	default:
		return ExitFailed
	}
}

// ErrNotSupported is matched by errors.Is for every KindNotSupported error.
var ErrNotSupported = errors.New("operation not supported")

// Error is the error Run returns.
type Error struct {
	Kind Kind
	Op   Op
	// Path is the facility path involved, when there is one.
	Path string
	Err  error
}

func (e *Error) Error() string {
	var b strings.Builder
	if e.Op != "" {
		b.WriteString(string(e.Op))
		b.WriteString(": ")
	}
	if e.Path != "" {
		b.WriteString(e.Path)
		b.WriteString(": ")
	}
	if e.Err != nil {
		b.WriteString(e.Err.Error())
	} else {
		b.WriteString(e.Kind.String())
	}
	return b.String()
}

func (e *Error) Unwrap() error { return e.Err }

// Is makes errors.Is(err, ErrNotSupported) true for KindNotSupported.
func (e *Error) Is(target error) bool {
	return target == ErrNotSupported && e.Kind == KindNotSupported
}

func newError(k Kind, op Op, path string, err error) *Error {
	return &Error{Kind: k, Op: op, Path: path, Err: err}
}

func errorf(k Kind, op Op, path string, format string, args ...any) *Error {
	return newError(k, op, path, fmt.Errorf(format, args...))
}

// KindOf classifies err.
func KindOf(err error) Kind {
	if err == nil {
		return KindFailed
	}
	var fe *Error
	if errors.As(err, &fe) {
		return fe.Kind
	}
	return classify(err)
}

// ExitCode is the Command exit code for err: ExitOK for nil.
func ExitCode(err error) int {
	if err == nil {
		return ExitOK
	}
	return KindOf(err).ExitCode()
}

// classify maps a filesystem error to a Kind.
func classify(err error) Kind {
	switch {
	case isEscape(err):
		return KindOutsideRoot
	case errors.Is(err, fs.ErrNotExist):
		return KindNotFound
	case errors.Is(err, fs.ErrPermission):
		return KindPermission
	case errors.Is(err, fs.ErrExist), errors.Is(err, syscall.ENOTEMPTY):
		return KindExists
	case errors.Is(err, syscall.ELOOP), errors.Is(err, syscall.ENOTDIR),
		errors.Is(err, syscall.EISDIR), errors.Is(err, syscall.EINVAL),
		errors.Is(err, syscall.ENAMETOOLONG):
		return KindInvalid
	}
	return KindFailed
}

// isEscape reports whether err is os.Root refusing a path that leaves the
// root. os does not export that error, so it is matched by its text.
func isEscape(err error) bool {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if e.Error() == "path escapes from parent" {
			return true
		}
	}
	return false
}

// wrap turns a filesystem error into an *Error naming the facility path.
func wrap(op Op, path string, err error) error {
	if err == nil {
		return nil
	}
	var fe *Error
	if errors.As(err, &fe) {
		return err
	}
	return newError(classify(err), op, path, stripPathError(err))
}

// stripPathError drops the root-relative path from a *fs.PathError, which
// would otherwise appear beside the facility path in the message.
func stripPathError(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s: %w", pe.Op, pe.Err)
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return fmt.Errorf("%s: %w", le.Op, le.Err)
	}
	return err
}
